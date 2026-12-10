package reconnect

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"time"
)

// DefaultRequestTimeout is how long a message waits for an unreachable daemon
// when Config.RequestTimeout is zero.
const DefaultRequestTimeout = 30 * time.Second

// errStdinClosed reports that stdin closed while the daemon was unreachable.
var errStdinClosed = errors.New("stdin closed during outage")

// stamped is a line read from stdin with the time it arrived.
type stamped struct {
	data []byte
	at   time.Time
}

// held is the FIFO of messages that no connection has taken yet. A message
// is held for at most timeout after its arrival; then a request is answered
// with a JSON-RPC error and a notification is dropped. The list is bounded by
// timeout times the input rate, and while it drains the stdin goroutine is
// never blocked.
type held struct {
	items   []stamped
	timeout time.Duration
	stdout  io.Writer
	logger  *slog.Logger
}

func (h *held) len() int { return len(h.items) }

func (h *held) add(m stamped) { h.items = append(h.items, m) }

func (h *held) front() stamped { return h.items[0] }

func (h *held) pop() {
	h.items[0] = stamped{}
	h.items = h.items[1:]
}

// requeue puts back at the front a message whose write failed. It keeps its
// arrival time, so it ages with the rest.
func (h *held) requeue(m stamped) {
	h.items = append([]stamped{m}, h.items...)
}

// timer returns a channel that fires when the oldest held message expires,
// and a function that stops it. With nothing held the channel is nil, which
// never fires.
func (h *held) timer() (<-chan time.Time, func()) {
	if len(h.items) == 0 {
		return nil, func() {}
	}
	t := time.NewTimer(time.Until(h.items[0].at.Add(h.timeout)))
	return t.C, func() { t.Stop() }
}

// expire removes every message held past its deadline. It answers each
// request with a JSON-RPC error on stdout and logs the count of dropped
// notifications, never their content. Only call it while no connection is
// up: the connection's reader goroutine is the other writer of stdout.
func (h *held) expire(now time.Time) error {
	dropped := 0
	for len(h.items) > 0 && !now.Before(h.items[0].at.Add(h.timeout)) {
		m := h.items[0]
		h.pop()
		resp := unreachableResponse(m.data, h.timeout)
		if resp == nil {
			dropped++
			continue
		}
		if _, err := h.stdout.Write(append(resp, '\n')); err != nil {
			return &stdoutError{err: err}
		}
	}
	if dropped > 0 {
		h.logger.Warn("Dropped notifications held past the request timeout", "count", dropped, "timeout", h.timeout)
	}
	return nil
}

// unreachableResponse returns the JSON-RPC error answering the request msg,
// or nil when msg is not a request (a notification, or a client's response to
// a server request, which has an id but no method and has nobody to be told).
// The id is copied exactly as received.
func unreachableResponse(msg []byte, timeout time.Duration) []byte {
	var env struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
	}
	if json.Unmarshal(msg, &env) != nil || env.Method == "" ||
		len(env.ID) == 0 || bytes.Equal(env.ID, []byte("null")) {
		return nil
	}
	return fmt.Appendf(nil,
		`{"jsonrpc":"2.0","id":%s,"error":{"code":-32000,"message":"mcp-proxy: daemon unreachable for %s"}}`,
		env.ID, timeout)
}

type dialResult struct {
	conn Conn
	err  error
}

// dialHolding dials in the background while hold keeps the outage's lines.
// The dial's context is cancelled when stdin closes, so shutdown does not wait
// for a dial with nobody left to serve. It returns errStdinClosed in that
// case, ctx.Err() if ctx ends first, or a *stdoutError.
func dialHolding(ctx context.Context, dial DialFunc, lines <-chan stamped, stdinClosed <-chan struct{}, h *held) (Conn, error) {
	dialCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	res := make(chan dialResult, 1)
	done := make(chan struct{})
	go func() {
		c, err := dial(dialCtx)
		res <- dialResult{c, err}
		close(done)
	}()

	if err := hold(ctx, h, lines, stdinClosed, done); err != nil {
		go func() {
			<-done
			if r := <-res; r.conn != nil {
				_ = r.conn.CloseNow()
			}
		}()
		return nil, err
	}
	r := <-res
	return r.conn, r.err
}

// waitHolding sleeps for d while hold keeps the outage's lines. It returns nil
// when d has passed, else as dialHolding.
func waitHolding(ctx context.Context, d time.Duration, lines <-chan stamped, stdinClosed <-chan struct{}, h *held) error {
	done := make(chan struct{})
	t := time.AfterFunc(d, func() { close(done) })
	defer t.Stop()
	return hold(ctx, h, lines, stdinClosed, done)
}

// hold moves lines into h and expires held messages until done closes. It
// returns nil then, errStdinClosed if stdin closes first, ctx.Err() if ctx
// ends first, or a *stdoutError if an expiry response could not be written.
func hold(ctx context.Context, h *held, lines <-chan stamped, stdinClosed <-chan struct{}, done <-chan struct{}) error {
	in := lines
	for {
		expired, stop := h.timer()
		select {
		case <-done:
			stop()
			return nil
		case m, ok := <-in:
			stop()
			if !ok {
				in = nil // closed: wait for stdinClosed instead of spinning
				continue
			}
			h.add(m)
		case <-expired:
			if err := h.expire(time.Now()); err != nil {
				return err
			}
		case <-stdinClosed:
			stop()
			return errStdinClosed
		case <-ctx.Done():
			stop()
			return ctx.Err()
		}
	}
}
