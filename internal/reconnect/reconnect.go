// Package reconnect implements a reconnecting stdio-to-daemon bridge.
//
// Unlike bridge.Run which ties stdin reading to a single connection lifetime,
// reconnect decouples them: a single stdin goroutine feeds a channel for the
// process lifetime, while per-connection goroutines consume from it. When a
// connection drops, a new connection picks up unsent messages. A failed write
// may have reached the daemon and is never retried as an application message.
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
	"sync"
	"sync/atomic"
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
	// OnDenied returns an optional fast dialer that may contact the server
	// only after local rotation. The normal dialer probes on a slower schedule.
	OnDenied func() DialFunc
	// RecheckPeer is a guarded slow probe for private listeners. It must
	// require changed local identity evidence before contacting a mismatched
	// peer. Never fall back to the ordinary dialer after a failed proof.
	RecheckPeer DialFunc
	// OnRestored clears rotation history after the connection is usable.
	OnRestored func()
	// InheritedToken means the effective bearer comes from the environment.
	InheritedToken bool
	Stderr         io.Writer

	// PingInterval is how often to send WebSocket pings to the daemon.
	// Zero disables pinging.
	PingInterval time.Duration

	// PongTimeout is how long to wait for a pong response before
	// declaring the daemon unresponsive and forcing a reconnect.
	PongTimeout time.Duration

	// RequestTimeout is how long a message from stdin is held while the
	// daemon is unreachable. A request that outlives it is answered with a
	// JSON-RPC error; a notification is dropped. Zero means
	// DefaultRequestTimeout.
	RequestTimeout time.Duration
}

func (c Config) requestTimeout() time.Duration {
	if c.RequestTimeout <= 0 {
		return DefaultRequestTimeout
	}
	return c.RequestTimeout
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

// logReaderAtShutdown logs the reader's failure when stdin closed. A stdout
// failure is the client leaving, not a daemon fault.
func logReaderAtShutdown(logger *slog.Logger, err error) {
	var se *stdoutError
	if errors.As(err, &se) {
		logger.Warn("stdout closed at shutdown", "reason", transport.FailureReason(se))
		return
	}
	logger.Warn("Daemon reader failed before stdin closed", "reason", transport.FailureReason(err))
}

// writeFailure joins into werr the reason connCtx was cancelled when something
// other than our own cancel did it, such as the keepalive. Without it the write
// fails with a bare context error and the log says "unclassified". Call it
// before cancelling connCtx ourselves: the first cancel's cause is the one kept.
func writeFailure(connCtx context.Context, werr error) error {
	if cause := context.Cause(connCtx); cause != nil && !errors.Is(cause, connCtx.Err()) {
		return errors.Join(werr, cause)
	}
	return werr
}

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

// During handshake replay, timeout replies and daemon messages can overlap.
type serialWriter struct {
	mu  sync.Mutex
	out io.Writer
}

func (w *serialWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.out.Write(p)
}

// RunWithConfig is like Run but accepts explicit configuration.
func RunWithConfig(ctx context.Context, stdin io.Reader, stdout io.Writer, dial DialFunc, cfg Config, logger *slog.Logger) error {
	stdout = &serialWriter{out: stdout}
	lines := make(chan stamped, 64)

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
			case lines <- stamped{data: line, at: time.Now()}:
			case <-ctx.Done():
				return
			}
		}
		if err := scanner.Err(); err != nil {
			stdinDone <- fmt.Errorf("reading stdin: %w", err)
		}
	}()

	h := &held{timeout: cfg.requestTimeout(), stdout: stdout, logger: logger}
	var hs handshake
	attempt := 0
	connNum := 0
	var rotated DialFunc
	var nextProbe, notBefore time.Time
	var probeDelay time.Duration
	scheduleProbe := func() {
		probeDelay = min(max(5*time.Second, 2*probeDelay), time.Minute)
		nextProbe = time.Now().Add(probeDelay)
	}
	var lastReason string
	suspend := func(mismatch, probe bool) {
		rotated = nil
		if cfg.OnDenied != nil {
			rotated = cfg.OnDenied()
		}
		// A newly rotated credential starts its own slow schedule. Local
		// rechecks and replacement attempts do not compound the delay.
		if !probe || !h.suspended {
			probeDelay = 0
		}
		if !h.suspended || h.peerMismatch != mismatch {
			attempt = 0
			if cfg.Stderr != nil {
				if mismatch {
					_, _ = fmt.Fprintln(cfg.Stderr, "mcp-proxy: daemon identity mismatch; action required: verify private listener and token")
				} else if cfg.InheritedToken {
					_, _ = fmt.Fprintln(cfg.Stderr, "mcp-proxy: authorization denied; action required: check access or restart the proxy to use a changed MCP_PROXY_TOKEN; rechecking access automatically")
				} else {
					_, _ = fmt.Fprintln(cfg.Stderr, "mcp-proxy: authorization denied; action required: check access or credentials; rechecking automatically")
				}
			}
		}
		scheduleProbe()
		if mismatch {
			logger.Warn("Daemon identity mismatch; waiting for local listener or token change")
		} else {
			logger.Warn("Daemon authorization denied; application traffic suspended", "backoff", max(probeDelay, time.Until(notBefore)))
		}
		h.peerMismatch = mismatch
		h.suspended = true
		attempt = min(attempt+1, len(backoffSteps))
	}

	// stdinGone ends the run because stdin closed while no connection was up.
	// The client is gone, so unsent messages are dropped; the log counts them,
	// and never shows their content.
	stdinGone := func() error {
		n := len(lines) + h.len()
		if n > 0 && ctx.Err() == nil {
			logger.Warn(fmt.Sprintf("stdin closed with %d messages undelivered; daemon unreachable", n))
		}
		return stdinEnd(ctx, scanResult(stdinDone))
	}

	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		canProbe := h.suspended && (!h.peerMismatch || cfg.RecheckPeer != nil)
		if attempt > 0 {
			wait := nextBackoff(attempt - 1)
			if canProbe {
				if until := time.Until(nextProbe); rotated == nil || until < wait {
					wait = until
				}
			}
			// Retry-After is a lower bound even for newly rotated credentials.
			wait = max(wait, time.Until(notBefore))
			if err := waitHolding(ctx, wait, lines, stdinClosed, h); err != nil {
				if errors.Is(err, errStdinClosed) {
					return stdinGone()
				}
				return err
			}
		}
		// A shutdown can race the retry timer. Check again before dialing.
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-stdinClosed:
			return stdinGone()
		default:
		}
		activeDial := dial
		// A failed peer proof is not an access denial. Only fresh local
		// discovery may select another candidate, which must still prove itself.
		probe := canProbe && !time.Now().Before(nextProbe)
		if probe && h.peerMismatch {
			activeDial = cfg.RecheckPeer
		} else if h.suspended && !probe {
			if rotated == nil {
				attempt = min(attempt+1, len(backoffSteps))
				continue
			}
			activeDial = rotated
		}
		conn, err := dialHolding(ctx, activeDial, lines, stdinClosed, h)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			var se *stdoutError
			if errors.As(err, &se) {
				return err
			}
			if errors.Is(err, errStdinClosed) {
				return stdinGone()
			}
			var retry *transport.RetryAfterError
			if errors.As(err, &retry) {
				notBefore = retry.NotBefore
			}
			var denied *transport.AuthorizationError
			mismatch := errors.Is(err, transport.ErrPeerMismatch)
			if mismatch || errors.As(err, &denied) {
				suspend(mismatch, probe)
				continue
			}
			if h.suspended {
				if probe {
					scheduleProbe()
				}
				reason := transport.FailureReason(err)
				if reason != lastReason {
					logger.Warn("Authorization still suspended", "reason", reason, "backoff", nextBackoff(attempt))
					lastReason = reason
				}
			} else {
				logger.Warn("Daemon connection failed; retrying", "reason", transport.FailureReason(err), "backoff", nextBackoff(attempt))
			}
			attempt = min(attempt+1, len(backoffSteps))
			continue
		}

		// A WebSocket upgrade alone does not establish an MCP session.
		lastReason = ""
		connNum++
		isReconnect := connNum > 1
		logger.Info("Connected to daemon", "reconnected", isReconnect)
		// A message can pass its deadline between the last expiry check and now.
		// No reader is running yet, so writing its error response is safe.
		if err := h.expire(time.Now()); err != nil {
			_ = conn.CloseNow()
			return err
		}
		err = runConnection(ctx, conn, lines, stdinDone, stdinClosed, stdout, h, cfg, logger, &hs, isReconnect)
		if closeErr := conn.CloseNow(); closeErr != nil {
			logger.Debug("Daemon connection could not be closed cleanly")
		}

		var sc *stdinClosedError
		if errors.As(err, &sc) {
			// stdin EOF is the shutdown signal. The client is gone, so a
			// reader failure goes to the log only.
			if sc.reader != nil {
				logReaderAtShutdown(logger, sc.reader)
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

		if websocket.CloseStatus(err) == websocket.StatusPolicyViolation {
			suspend(false, probe)
			continue
		}
		if h.suspended && probe {
			scheduleProbe()
		}
		if hs.confirmed {
			attempt = 0
		}
		logger.Warn("Daemon connection interrupted; reconnecting", "reason", transport.FailureReason(err), "backoff", nextBackoff(attempt))
		attempt = min(attempt+1, len(backoffSteps))
	}
}

// runConnection runs a single connection lifecycle. It returns:
//   - a *stdinClosedError if stdin reached EOF (shutdown; never nil), carrying
//     the stdin scan error and any reader error that had already occurred
//   - an error if the daemon disconnected or the connection failed; a write
//     failure is joined with any concurrent reader failure
//   - h keeps, at its front, any message consumed from lines but not written
func runConnection(
	ctx context.Context,
	conn Conn,
	lines <-chan stamped,
	stdinDone <-chan error,
	stdinClosed <-chan struct{},
	stdout io.Writer,
	h *held,
	cfg Config,
	logger *slog.Logger,
	hs *handshake,
	isReconnect bool,
) (result error) {
	connCtx, connCancel := context.WithCancelCause(ctx)
	defer connCancel(nil)

	readerDone := make(chan error, 1)
	replayReady := make(chan struct{})
	// Register the ID before Write: the daemon can respond before Write returns.
	// Only the reader sets confirmed; RunWithConfig checks it after readerDone.
	hs.confirmed = false
	type pendingInit struct {
		id       json.RawMessage
		replay   bool
		suppress bool
	}
	var pending atomic.Pointer[pendingInit]
	var requests outstanding
	var writing json.RawMessage
	defer func() {
		var se *stdoutError
		if ctx.Err() != nil || errors.As(result, &se) || websocket.CloseStatus(result) != websocket.StatusPolicyViolation {
			return
		}
		for key := range requests.ids {
			if err := requests.report(stdout, key); err != nil {
				result = errors.Join(result, err)
				return
			}
		}
	}()
	var lifecycle bool
	write := func(data []byte) error {
		var next handshake
		id := next.sniff(data)
		// Lifecycle frames establish a fresh session. Cache them even if the
		// old socket fails mid-write; application messages never enter hs.
		lifecycle = next.cached() || next.initialized != nil
		if next.cached() {
			pending.Store(&pendingInit{id: next.initID})
			hs.initRequest, hs.initID, hs.initialized = next.initRequest, next.initID, nil
		} else if next.initialized != nil {
			hs.initialized = next.initialized
		} else if id != nil {
			if !requests.add(id) {
				logger.Warn("Outstanding request limit reached; request not sent")
				if _, err := fmt.Fprintf(stdout, `{"jsonrpc":"2.0","id":%s,"error":{"code":-32000,"message":"mcp-proxy: outstanding request limit reached; request not sent"}}`+"\n", id); err != nil {
					return &stdoutError{err: err}
				}
				return nil
			}
			writing = id
		}
		if err := conn.Write(connCtx, websocket.MessageText, data); err != nil {
			return err
		}
		writing = nil
		return nil
	}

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

			if init := pending.Load(); init != nil {
				var env struct {
					ID     json.RawMessage `json:"id"`
					Result json.RawMessage `json:"result"`
					Error  json.RawMessage `json:"error"`
					Method string          `json:"method"`
				}
				valid := json.Unmarshal(msg, &env) == nil
				if valid && env.Method == "" && len(env.ID) != 0 {
					requests.answered(env.ID)
				}
				if valid && env.Method == "" && requestKey(env.ID) == requestKey(init.id) && pending.CompareAndSwap(init, nil) {
					hs.confirmed = len(env.Result) > 0 && env.Result[0] == '{' && env.Error == nil
					if init.replay {
						if !hs.confirmed {
							logger.Warn("Handshake replay finished", "outcome", "failure")
							readerDone <- errors.New("daemon rejected replayed initialize")
							return
						}
						close(replayReady)
						if init.suppress {
							continue
						}
					}
					hs.answeredID = init.id
				}
			} else if kind, id := classify(msg); kind == kindResponse {
				requests.answered(id)
			}

			_, writeErr := fmt.Fprintf(stdout, "%s\n", msg)
			if writeErr != nil {
				readerDone <- &stdoutError{err: writeErr}
				return
			}
		}
	}()

	// A policy close can immediately follow a successful upgrade. Require a
	// control-frame round trip before using a probe for any MCP traffic.
	if h.suspended {
		timeout := cfg.PongTimeout
		if timeout <= 0 {
			timeout = 2 * time.Second
		}
		pingCtx, stop := context.WithTimeout(connCtx, timeout)
		done := make(chan struct{})
		var pingErr error
		go func() {
			pingErr = conn.Ping(pingCtx)
			close(done)
		}()
		err := hold(pingCtx, h, lines, stdinClosed, done)
		stop()
		<-done
		if err != nil || pingErr != nil || connCtx.Err() != nil {
			cause := context.Cause(connCtx)
			connCancel(nil)
			rerr := <-readerDone
			if errors.Is(err, errStdinClosed) {
				return &stdinClosedError{scan: scanResult(stdinDone), reader: rerr}
			}
			return errors.Join(err, pingErr, cause, rerr)
		}
	}

	// Replay handshake on reconnect, before retrying pending messages.
	// Both frames are written without waiting for the daemon's initialize
	// response in between. This is safe because MCP daemons (Python SDK)
	// process inbound messages sequentially: initialize is fully handled
	// before notifications/initialized is read from the WebSocket buffer.
	if isReconnect && hs.cached() {
		// A drop before the first response leaves the client awaiting it.
		pending.Store(&pendingInit{
			id: hs.initID, replay: true,
			suppress: hs.initialized != nil || bytes.Equal(hs.answeredID, hs.initID),
		})
		if err := conn.Write(connCtx, websocket.MessageText, hs.initRequest); err != nil {
			werr := writeFailure(connCtx, fmt.Errorf("writing replayed initialize: %w", err))
			connCancel(nil)
			logger.Warn("Handshake replay finished", "outcome", "failure")
			rerr := <-readerDone
			hs.confirmed = false
			return errors.Join(werr, rerr)
		}
		if hs.initialized != nil {
			if err := conn.Write(connCtx, websocket.MessageText, hs.initialized); err != nil {
				werr := writeFailure(connCtx, fmt.Errorf("writing replayed initialized: %w", err))
				connCancel(nil)
				logger.Warn("Handshake replay finished", "outcome", "failure")
				rerr := <-readerDone
				hs.confirmed = false
				return errors.Join(werr, rerr)
			}
		}
		// Do not expose application messages to a session that may reject
		// initialization. Keep reading stdin and enforcing original deadlines.
		waitCtx, stop := context.WithTimeout(connCtx, cfg.requestTimeout())
		err := hold(waitCtx, h, lines, stdinClosed, replayReady)
		stop()
		if err != nil {
			cause := context.Cause(connCtx)
			connCancel(nil)
			rerr := <-readerDone
			if errors.Is(err, errStdinClosed) {
				return &stdinClosedError{scan: scanResult(stdinDone), reader: rerr}
			}
			return errors.Join(fmt.Errorf("waiting for replayed initialize: %w", err), cause, rerr)
		}
		logger.Info("Handshake replay finished", "outcome", "success")
	}
	if h.suspended && connCtx.Err() == nil {
		h.suspended = false
		h.peerMismatch = false
		if cfg.OnRestored != nil {
			cfg.OnRestored()
		}
		logger.Info("Daemon authorization restored")
		if cfg.Stderr != nil {
			_, _ = fmt.Fprintln(cfg.Stderr, "mcp-proxy: authorization restored; connection resumed")
		}
	}

	// Writer: channel -> daemon. Runs in this goroutine.
	failed := func(err error) error {
		werr := writeFailure(connCtx, err)
		connCancel(nil)
		rerr := <-readerDone
		var se *stdoutError
		if errors.As(err, &se) {
			return errors.Join(werr, rerr)
		}
		if lifecycle {
			hs.confirmed = false
			logger.Warn("Lifecycle write failed; restoring session on reconnect")
			return errors.Join(werr, rerr)
		}
		logger.Warn("Daemon write failed; delivery uncertain; message not retried")
		// The reader has stopped. Only answer a request if no reply raced
		// the failed write, and never write again after a stdout failure.
		if writing != nil && ctx.Err() == nil && !errors.As(rerr, &se) {
			return errors.Join(werr, rerr, requests.report(stdout, requestKey(writing)))
		}
		return errors.Join(werr, rerr)
	}
	// First, send the messages held while no connection was up, in order.
	for h.len() > 0 {
		if connCtx.Err() != nil {
			return errors.Join(context.Cause(connCtx), <-readerDone)
		}
		m := h.front()
		// Replay completion can race the expiry timer, and an earlier
		// write can take the rest of this request's waiting time.
		if now := time.Now(); !now.Before(m.at.Add(h.timeout)) {
			if err := h.expire(now); err != nil {
				connCancel(nil)
				return errors.Join(err, <-readerDone)
			}
			continue
		}
		h.pop()
		logger.Debug("sending held message", "size", len(m.data))
		if err := write(m.data); err != nil {
			return failed(fmt.Errorf("writing held message to daemon: %w", err))
		}
	}

	for {
		select {
		case m, ok := <-lines:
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
				return &stdinClosedError{scan: scanResult(stdinDone), reader: rerr}
			}
			if connCtx.Err() != nil {
				h.add(m) // No write attempted; safe to send on the next connection.
				return errors.Join(context.Cause(connCtx), <-readerDone)
			}
			logger.Debug("stdin->daemon", "size", len(m.data))
			if err := write(m.data); err != nil {
				return failed(fmt.Errorf("writing to daemon: %w", err))
			}

		case <-connCtx.Done():
			// Reader detected disconnect or parent context cancelled.
			err := <-readerDone
			// Stdin may have closed in the same instant as the reader failed.
			// Report that as the shutdown it is, not as a daemon failure.
			select {
			case <-stdinClosed:
				return &stdinClosedError{scan: scanResult(stdinDone), reader: err}
			default:
			}
			if err != nil {
				return err
			}
			return fmt.Errorf("connection lost: %w", context.Cause(connCtx))
		}
	}
}
