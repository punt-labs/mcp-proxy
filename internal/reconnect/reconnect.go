// Package reconnect implements a reconnecting stdio-to-daemon bridge.
//
// Unlike bridge.Run which ties stdin reading to a single connection lifetime,
// reconnect decouples them: a single stdin goroutine feeds a channel for the
// process lifetime, while per-connection goroutines consume from it. When a
// connection drops, a new connection picks up from the channel without losing
// messages.
package reconnect

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"time"

	"github.com/coder/websocket"
	"github.com/punt-labs/mcp-proxy/internal/transport"
)

// Conn is the subset of *websocket.Conn used by the reconnect loop.
type Conn interface {
	Read(ctx context.Context) (websocket.MessageType, []byte, error)
	Write(ctx context.Context, typ websocket.MessageType, p []byte) error
	Ping(ctx context.Context) error
	CloseNow() error
}

// DialFunc connects to the daemon. Called on each reconnect attempt.
type DialFunc func(ctx context.Context) (Conn, error)

// Config holds tunable parameters for the reconnecting bridge.
type Config struct {
	// PingInterval is how often to send WebSocket pings to the daemon.
	// Zero disables pinging.
	PingInterval time.Duration

	// PongTimeout is how long to wait for a pong response before
	// declaring the daemon unresponsive and forcing a reconnect.
	PongTimeout time.Duration
}

// backoff schedule: 250ms, 500ms, 1s, 2s, 4s, 5s (cap).
var backoffSteps = []time.Duration{
	250 * time.Millisecond,
	500 * time.Millisecond,
	1 * time.Second,
	2 * time.Second,
	4 * time.Second,
	5 * time.Second,
}

func nextBackoff(attempt int) time.Duration {
	if attempt >= len(backoffSteps) {
		return backoffSteps[len(backoffSteps)-1]
	}
	return backoffSteps[attempt]
}

// stdinClosedError reports that stdin reached EOF, the shutdown signal. It
// carries the stdin scan error and any reader error seen before shutdown.
type stdinClosedError struct {
	scan   error
	reader error
}

func (e *stdinClosedError) Error() string {
	if err := errors.Join(e.scan, e.reader); err != nil {
		return "stdin closed: " + err.Error()
	}
	return "stdin closed"
}

func (e *stdinClosedError) Unwrap() []error { return []error{e.scan, e.reader} }

// stdoutError reports that a daemon reply could not be written to stdout. It
// is fatal: a new connection cannot deliver replies to a client that is gone.
type stdoutError struct{ err error }

func (e *stdoutError) Error() string { return "writing to stdout: " + e.err.Error() }

func (e *stdoutError) Unwrap() error { return e.err }

// FailureReason lets transport.FailureReason classify the error.
func (e *stdoutError) FailureReason() string { return "stdout_closed" }

// scanResult returns the stdin scan error, if any. Call it only once stdin
// has closed: on clean EOF nothing was sent to stdinDone, and on a scanner
// error the send happens-before close(lines) and close(stdinClosed), so the
// buffered value is visible.
func scanResult(stdinDone <-chan error) error {
	select {
	case err := <-stdinDone:
		return err
	default:
		return nil
	}
}

// stdinEnd is the result of a run that ended because stdin closed. The stdin
// goroutine also closes stdinClosed when cancellation interrupts it, so a
// cancelled context takes precedence: a cancel must never look like a clean EOF.
func stdinEnd(ctx context.Context, scan error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return scan
}

// Run bridges stdin/stdout to a daemon via the provided dial function, reconnecting
// on daemon disconnect with exponential backoff. It returns nil on stdin EOF, even
// while the daemon is unreachable, or an error if the context is cancelled.
func Run(ctx context.Context, stdin io.Reader, stdout io.Writer, dial DialFunc, logger *slog.Logger) error {
	return RunWithConfig(ctx, stdin, stdout, dial, Config{}, logger)
}

// RunWithConfig is like Run but accepts explicit configuration.
func RunWithConfig(ctx context.Context, stdin io.Reader, stdout io.Writer, dial DialFunc, cfg Config, logger *slog.Logger) error {
	lines := make(chan []byte, 64)

	// Stdin goroutine: lives for the process lifetime.
	// Reads lines, copies bytes, sends to channel. Closes channel on EOF.
	stdinDone := make(chan error, 1)
	// stdinClosed is closed after lines, so the dial/backoff loop, which does
	// not read lines, can see that stdin has ended.
	stdinClosed := make(chan struct{})
	go func() {
		defer close(stdinClosed)
		defer close(lines)
		scanner := bufio.NewScanner(stdin)
		scanner.Buffer(make([]byte, 0, 1024*1024), 1024*1024) // 1MB max line
		for scanner.Scan() {
			raw := scanner.Bytes()
			if len(raw) == 0 {
				continue
			}
			// Copy — scanner reuses the buffer.
			line := make([]byte, len(raw))
			copy(line, raw)

			select {
			case lines <- line:
			case <-ctx.Done():
				return
			}
		}
		if err := scanner.Err(); err != nil {
			stdinDone <- fmt.Errorf("reading stdin: %w", err)
		}
	}()

	var pending []byte
	var hs handshake
	attempt := 0
	connNum := 0

	// stdinGone ends the run because stdin closed while no connection was up.
	// The client is gone, so unsent messages are dropped; the log counts them,
	// and never shows their content.
	stdinGone := func() error {
		n := len(lines)
		if pending != nil {
			n++
		}
		if n > 0 && ctx.Err() == nil {
			logger.Warn(fmt.Sprintf("stdin closed with %d messages undelivered; daemon unreachable", n))
		}
		return stdinEnd(ctx, scanResult(stdinDone))
	}

	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// stdin EOF is the shutdown signal; lines still buffered are dropped
		// because no client is left to receive replies.
		select {
		case <-stdinClosed:
			return stdinGone()
		default:
		}

		conn, err := dialUntilStdinCloses(ctx, dial, stdinClosed)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if errors.Is(err, errStdinClosed) {
				return stdinGone()
			}
			wait := nextBackoff(attempt)
			if attempt == 0 {
				logger.Warn("Daemon connection failed; retrying", "reason", transport.FailureReason(err), "backoff", wait)
			} else {
				logger.Debug("Daemon connection retry failed", "reason", transport.FailureReason(err), "backoff", wait)
			}
			select {
			case <-time.After(wait):
			case <-ctx.Done():
				return ctx.Err()
			case <-stdinClosed:
				return stdinGone()
			}
			attempt++
			continue
		}

		// Connected — reset backoff and announce.
		attempt = 0
		connNum++
		isReconnect := connNum > 1
		logger.Info("Connected to daemon", "reconnected", isReconnect)
		pending, err = runConnection(ctx, conn, lines, stdinDone, stdinClosed, stdout, pending, cfg, logger, &hs, isReconnect)
		if closeErr := conn.CloseNow(); closeErr != nil {
			logger.Debug("Daemon connection could not be closed cleanly")
		}

		var sc *stdinClosedError
		if errors.As(err, &sc) {
			// stdin EOF is the shutdown signal. The client is gone, so a
			// reader failure goes to the log only.
			if sc.reader != nil {
				logger.Warn("Daemon reader failed before stdin closed", "reason", transport.FailureReason(sc.reader))
			}
			return stdinEnd(ctx, sc.scan)
		}

		// Check if context was cancelled during the connection.
		if ctx.Err() != nil {
			return ctx.Err()
		}

		// A broken stdout is not a daemon failure: redialing would only
		// lose more replies.
		var se *stdoutError
		if errors.As(err, &se) {
			return err
		}

		logger.Warn("Daemon connection interrupted; reconnecting", "reason", transport.FailureReason(err))
	}
}

// runConnection runs a single connection lifecycle. It returns:
//   - a *stdinClosedError if stdin reached EOF (shutdown; never nil), carrying
//     the stdin scan error and any reader error that had already occurred
//   - an error if the daemon disconnected or the connection failed; a write
//     failure is joined with any concurrent reader failure
//   - pending: any message consumed from lines but not successfully written
func runConnection(
	ctx context.Context,
	conn Conn,
	lines <-chan []byte,
	stdinDone <-chan error,
	stdinClosed <-chan struct{},
	stdout io.Writer,
	pending []byte,
	cfg Config,
	logger *slog.Logger,
	hs *handshake,
	isReconnect bool,
) ([]byte, error) {
	connCtx, connCancel := context.WithCancelCause(ctx)
	defer connCancel(nil)

	readerDone := make(chan error, 1)
	swallowCh := make(chan json.RawMessage, 1)

	// Ping goroutine: periodic liveness check.
	// Cancels connCtx if the daemon stops responding.
	if cfg.PingInterval > 0 && cfg.PongTimeout > 0 {
		go func() {
			ticker := time.NewTicker(cfg.PingInterval)
			defer ticker.Stop()
			for {
				select {
				case <-connCtx.Done():
					return
				case <-ticker.C:
					pingCtx, pingCancel := context.WithTimeout(connCtx, cfg.PongTimeout)
					err := conn.Ping(pingCtx)
					pingCancel()
					if err != nil {
						if connCtx.Err() != nil {
							return
						}
						logger.Debug("Daemon keepalive ping failed")
						connCancel(fmt.Errorf("keepalive ping: %w", err))
						return
					}
					logger.Debug("ping ok")
				}
			}
		}()
	}

	// Reader goroutine: daemon -> stdout.
	// Only this goroutine writes to stdout — no mutex needed.
	go func() {
		defer connCancel(nil) // signal writer to stop on disconnect
		for {
			_, msg, err := conn.Read(connCtx)
			if err != nil {
				// Once the connection is cancelled, Read fails with the
				// context error: that is the cancel, not a daemon failure.
				// Any other error is real, even if it raced the cancel.
				if cerr := connCtx.Err(); cerr != nil && errors.Is(err, cerr) {
					readerDone <- nil
					return
				}
				readerDone <- fmt.Errorf("reading from daemon: %w", err)
				return
			}
			logger.Debug("daemon->stdout", "size", len(msg))

			// Check if we should swallow this response (replayed handshake).
			select {
			case swallowID := <-swallowCh:
				var env struct {
					ID json.RawMessage `json:"id"`
				}
				if json.Unmarshal(msg, &env) == nil && bytes.Equal(env.ID, swallowID) {
					logger.Debug("Suppressed replayed initialize response")
					continue
				}
				// Not the one we're looking for — put the ID back.
				// Non-blocking: if connCancel() fired between our pop and this
				// put-back, a blocking send would deadlock (writer waits on
				// readerDone, reader waits on swallowCh).
				select {
				case swallowCh <- swallowID:
				default:
				}
			default:
			}

			_, writeErr := fmt.Fprintf(stdout, "%s\n", msg)
			if writeErr != nil {
				readerDone <- &stdoutError{err: writeErr}
				return
			}
		}
	}()

	// Replay handshake on reconnect, before retrying pending messages.
	// Both frames are written without waiting for the daemon's initialize
	// response in between. This is safe because MCP daemons (Python SDK)
	// process inbound messages sequentially: initialize is fully handled
	// before notifications/initialized is read from the WebSocket buffer.
	if isReconnect && hs.cached() {
		swallowCh <- hs.initID
		if err := conn.Write(connCtx, websocket.MessageText, hs.initRequest); err != nil {
			// Drain swallowCh so reader doesn't block.
			select {
			case <-swallowCh:
			default:
			}
			connCancel(nil)
			werr := fmt.Errorf("writing replayed initialize: %w", err)
			logger.Info("Handshake replay finished", "outcome", "failure")
			return pending, errors.Join(werr, <-readerDone)
		}
		if hs.initialized != nil {
			if err := conn.Write(connCtx, websocket.MessageText, hs.initialized); err != nil {
				select {
				case <-swallowCh:
				default:
				}
				connCancel(nil)
				werr := fmt.Errorf("writing replayed initialized: %w", err)
				logger.Info("Handshake replay finished", "outcome", "failure")
				return pending, errors.Join(werr, <-readerDone)
			}
		}
		logger.Info("Handshake replay finished", "outcome", "success")
	}

	// Writer: channel -> daemon. Runs in this goroutine.
	// First, retry any pending message from a previous failed write.
	if pending != nil {
		logger.Debug("retrying pending message", "size", len(pending))
		if err := conn.Write(connCtx, websocket.MessageText, pending); err != nil {
			connCancel(nil)
			werr := fmt.Errorf("writing pending to daemon: %w", err)
			return pending, errors.Join(werr, <-readerDone)
		}
		hs.sniff(pending)
	}

	for {
		select {
		case line, ok := <-lines:
			if !ok {
				// Channel closed — stdin EOF.
				// Cancel conn context to unblock the reader goroutine,
				// then wait for it to exit.
				connCancel(nil)
				// A reader that failed before the cancel (daemon read or
				// stdout write) must not be lost, so its error travels in
				// the stdinClosedError for the caller to log. EOF is the
				// shutdown signal either way: the caller must not
				// reconnect, because no client is left to receive replies.
				rerr := <-readerDone
				return nil, &stdinClosedError{scan: scanResult(stdinDone), reader: rerr}
			}
			logger.Debug("stdin->daemon", "size", len(line))
			if err := conn.Write(connCtx, websocket.MessageText, line); err != nil {
				// Write failed — this line is pending for retry.
				connCancel(nil)
				werr := fmt.Errorf("writing to daemon: %w", err)
				return line, errors.Join(werr, <-readerDone)
			}
			// Sniff handshake frames so we can replay the latest on reconnect.
			hs.sniff(line)

		case <-connCtx.Done():
			// Reader detected disconnect or parent context cancelled.
			err := <-readerDone
			// Stdin may have closed in the same instant as the reader failed.
			// Report that as the shutdown it is, not as a daemon failure.
			select {
			case <-stdinClosed:
				return nil, &stdinClosedError{scan: scanResult(stdinDone), reader: err}
			default:
			}
			if err != nil {
				return nil, err
			}
			return nil, fmt.Errorf("connection lost: %w", context.Cause(connCtx))
		}
	}
}

// errStdinClosed reports that stdin closed while a dial was in flight.
var errStdinClosed = errors.New("stdin closed during dial")

type dialResult struct {
	conn Conn
	err  error
}

// dialUntilStdinCloses dials, and cancels the dial's context if stdin closes
// first. Shutdown then does not wait for a dial with nobody left to serve, even
// for a DialFunc that waits only on its context. It returns errStdinClosed in
// that case, or ctx.Err() if ctx ends first.
func dialUntilStdinCloses(ctx context.Context, dial DialFunc, stdinClosed <-chan struct{}) (Conn, error) {
	dialCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	res := make(chan dialResult, 1)
	go func() {
		c, err := dial(dialCtx)
		res <- dialResult{c, err}
	}()

	select {
	case r := <-res:
		return r.conn, r.err
	case <-stdinClosed:
		abandon(cancel, res)
		return nil, errStdinClosed
	case <-ctx.Done():
		abandon(cancel, res)
		return nil, ctx.Err()
	}
}

// abandon cancels a dial nobody waits for, and closes its connection if the
// dial completes anyway.
func abandon(cancel context.CancelFunc, res <-chan dialResult) {
	cancel()
	go func() {
		if r := <-res; r.conn != nil {
			_ = r.conn.CloseNow()
		}
	}()
}
