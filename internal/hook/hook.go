// Package hook implements one-shot JSON-RPC relay for Claude Code hook scripts.
//
// Hook relay reads a single payload from stdin, wraps it in a JSON-RPC envelope,
// sends it to the daemon over WebSocket, and either waits for a response (sync)
// or exits immediately (async). This is a third execution mode alongside the
// long-running MCP bridge and the health check.
package hook

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"time"

	"github.com/coder/websocket"
)

// ResponseTimeout is the safety-net timeout for waiting for a daemon response
// after the request is sent. The hook framework enforces the real budget by
// killing the process — this just prevents silent hangs.
const ResponseTimeout = 30 * time.Second

// ErrDaemonError is returned when the daemon responds with a JSON-RPC error.
// The error details have already been printed to stderr by Run.
var ErrDaemonError = errors.New("daemon returned error")

// ErrInvalidPayload indicates the hook input is not valid JSON.
var ErrInvalidPayload = errors.New("stdin is not valid JSON")

// Stdin read timeouts. Claude Code pipes hook payloads to stdin but doesn't
// always close the pipe promptly (biff DES-027). Without deadlines,
// io.ReadAll blocks forever waiting for EOF.
const (
	stdinInitialTimeout    = 100 * time.Millisecond // wait for first data
	stdinInterChunkTimeout = 50 * time.Millisecond  // wait for more data after first chunk
)

// request is a JSON-RPC 2.0 request or notification envelope.
type request struct {
	JSONRPC string          `json:"jsonrpc"`
	Method  string          `json:"method"`
	ID      *int            `json:"id,omitempty"`
	Params  json.RawMessage `json:"params"`
}

// response is the subset of a JSON-RPC 2.0 response the proxy inspects.
// Only top-level fields are examined — result/error contents are opaque.
type response struct {
	ID     json.RawMessage `json:"id"`
	Result json.RawMessage `json:"result"`
	Error  json.RawMessage `json:"error"`
}

// Run executes a one-shot hook relay. It reads available stdin data using
// deadline-based reads (may return before EOF — see DES-012), wraps the payload
// in a JSON-RPC envelope with method "hook/<event>", and sends it to the daemon.
//
// For sync hooks (async=false): sends a request (with id), reads messages until
// one with matching id, prints result to stdout or error to stderr.
//
// For async hooks (async=true): sends a notification (no id), performs a graceful
// WebSocket close to guarantee delivery, and returns.
func Run(ctx context.Context, stdin io.Reader, stdout, stderr io.Writer, conn *websocket.Conn, event string, async bool, logger *slog.Logger) error {
	payload, err := readStdin(stdin, logger)
	if err != nil {
		return fmt.Errorf("reading stdin: %w", err)
	}

	method := "hook/" + event

	// Use trimmed payload as params. Empty stdin becomes JSON null.
	var params json.RawMessage
	if trimmed := bytes.TrimSpace(payload); len(trimmed) > 0 {
		if !json.Valid(trimmed) {
			return ErrInvalidPayload
		}
		params = json.RawMessage(trimmed)
	}

	if async {
		return sendNotification(ctx, conn, method, params, logger)
	}
	return sendRequest(ctx, conn, method, params, stdout, stderr, logger)
}

// sendNotification sends a JSON-RPC notification (no id, no response expected)
// and performs a graceful WebSocket close to guarantee the frame is delivered.
func sendNotification(ctx context.Context, conn *websocket.Conn, method string, params json.RawMessage, logger *slog.Logger) error {
	req := request{
		JSONRPC: "2.0",
		Method:  method,
		Params:  params,
	}
	msg, err := json.Marshal(req)
	if err != nil {
		return fmt.Errorf("marshaling notification: %w", err)
	}

	logger.Debug("Sending async notification", "size", len(msg))

	if err := conn.Write(ctx, websocket.MessageText, msg); err != nil {
		return fmt.Errorf("sending notification: %w", err)
	}

	// Graceful close: send Close frame and wait for echo (RFC 6455 §7.1.2).
	// This adds ~1ms on localhost but guarantees the notification is delivered.
	// Do NOT use CloseNow() — a TCP RST can race the notification frame.
	return conn.Close(websocket.StatusNormalClosure, "")
}

// sendRequest sends a JSON-RPC request (with id:1), reads messages until one
// with matching id is found, and routes the result to stdout or error to stderr.
func sendRequest(ctx context.Context, conn *websocket.Conn, method string, params json.RawMessage, stdout, stderr io.Writer, logger *slog.Logger) error {
	id := 1
	req := request{
		JSONRPC: "2.0",
		Method:  method,
		ID:      &id,
		Params:  params,
	}
	msg, err := json.Marshal(req)
	if err != nil {
		return fmt.Errorf("marshaling request: %w", err)
	}

	logger.Debug("Sending sync request", "size", len(msg))

	if err := conn.Write(ctx, websocket.MessageText, msg); err != nil {
		return fmt.Errorf("sending request: %w", err)
	}

	// Read messages until we find one with matching id.
	for {
		_, data, err := conn.Read(ctx)
		if err != nil {
			return fmt.Errorf("reading response: %w", err)
		}

		var resp response
		if err := json.Unmarshal(data, &resp); err != nil {
			logger.Debug("Ignoring unparseable message")
			continue
		}

		// Handle error responses without an id (e.g., JSON-RPC parse errors).
		if !hasID(resp.ID) && hasValue(resp.Error) {
			_, _ = fmt.Fprintf(stderr, "%s\n", resp.Error)
			return ErrDaemonError
		}

		// Match on id. We sent 1 — accept any JSON representation (1, 1.0, "1").
		if !matchesID(resp.ID, id) {
			logger.Debug("Ignoring message with non-matching ID")
			continue
		}

		// Error response: print error to stderr, return sentinel for exit code 1.
		if hasValue(resp.Error) {
			_, _ = fmt.Fprintf(stderr, "%s\n", resp.Error)
			return ErrDaemonError
		}

		// Success response: print result to stdout.
		if hasValue(resp.Result) {
			_, _ = fmt.Fprintf(stdout, "%s\n", resp.Result)
		}

		logger.Debug("received response", "size", len(resp.Result))
		return nil
	}
}

// hasID returns true if the JSON id field is present and non-null.
func hasID(raw json.RawMessage) bool {
	return hasValue(raw)
}

// hasValue returns true if raw JSON is present, non-empty, and not "null".
func hasValue(raw json.RawMessage) bool {
	return len(raw) > 0 && string(raw) != "null"
}

// matchesID checks whether a JSON-RPC response id matches the sent integer id.
// JSON allows equivalent representations: 1, 1.0, "1" — we accept all of them.
func matchesID(raw json.RawMessage, sentID int) bool {
	if !hasID(raw) {
		return false
	}
	// Try numeric first (covers 1 and 1.0).
	var numID float64
	if json.Unmarshal(raw, &numID) == nil {
		return int(numID) == sentID
	}
	// Try string (covers "1").
	var strID string
	if json.Unmarshal(raw, &strID) == nil {
		return strID == fmt.Sprintf("%d", sentID)
	}
	return false
}

// deadliner is implemented by types that support read deadlines (e.g., *os.File).
type deadliner interface {
	SetReadDeadline(t time.Time) error
}

// ReadPayload reads a complete hook for identity checks before dialing.
func ReadPayload(r io.Reader, logger *slog.Logger) ([]byte, error) {
	data, err := readStdin(r, logger)
	if err != nil {
		return nil, fmt.Errorf("reading hook payload: %w", err)
	}
	if len(bytes.TrimSpace(data)) > 0 && !json.Valid(data) {
		return nil, ErrInvalidPayload
	}
	return data, nil
}

// readStdin reads the hook payload from stdin using deadline-based chunked reads.
//
// Claude Code pipes hook payloads to stdin but doesn't always close the pipe
// promptly (biff DES-027). A naive io.ReadAll blocks forever waiting for EOF.
// This function uses SetReadDeadline (available on *os.File pipes since Go 1.19)
// to return whatever data is available without waiting for EOF.
//
// For readers without deadline support (e.g., strings.Reader in tests),
// falls back to io.ReadAll — these readers don't block, so the hang isn't possible.
func readStdin(r io.Reader, logger *slog.Logger) ([]byte, error) {
	dl, ok := r.(deadliner)
	if !ok {
		// Non-deadline reader (tests, strings.Reader). ReadAll is safe.
		return io.ReadAll(r)
	}

	// Set initial deadline — if no data arrives within this window,
	// assume stdin is empty and proceed with null params.
	if err := dl.SetReadDeadline(time.Now().Add(stdinInitialTimeout)); err != nil {
		// SetReadDeadline not supported on this fd. Fall back.
		logger.Debug("Could not set stdin deadline; falling back to reading until EOF")
		return io.ReadAll(r)
	}

	var buf bytes.Buffer
	chunk := make([]byte, 65536)

	for {
		n, err := r.Read(chunk)
		if n > 0 {
			buf.Write(chunk[:n])
			// Got data — switch to shorter inter-chunk timeout.
			_ = dl.SetReadDeadline(time.Now().Add(stdinInterChunkTimeout))
		}
		if err != nil {
			if errors.Is(err, os.ErrDeadlineExceeded) {
				// Timeout — return what we have. This is the normal path
				// when Claude Code doesn't close stdin.
				break
			}
			if err == io.EOF {
				break
			}
			return nil, err
		}
	}

	// Clear deadline.
	_ = dl.SetReadDeadline(time.Time{})

	logger.Debug("read stdin", "size", buf.Len())
	return buf.Bytes(), nil
}
