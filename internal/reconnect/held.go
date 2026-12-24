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
	suspended    bool
	peerMismatch bool
	items        []stamped
	timeout      time.Duration
	stdout       io.Writer
	logger       *slog.Logger
}

func (h *held) len() int { return len(h.items) }

func (h *held) add(m stamped) { h.items = append(h.items, m) }

func (h *held) front() stamped { return h.items[0] }

func (h *held) pop() {
	h.items[0] = stamped{}
	h.items = h.items[1:]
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
// notifications, never their content. During replay, serialWriter protects
// stdout from concurrent writes by the connection reader.
func (h *held) expire(now time.Time) error {
	var notifications, responses, unparseable int
	// Log on every path: a failed stdout write must not hide the drops that
	// came before it.
	defer func() {
		if notifications+responses+unparseable == 0 {
			return
		}
		h.logger.Warn("Dropped held messages past the request timeout",
			"notifications", notifications, "responses", responses,
			"unparseable", unparseable, "timeout", h.timeout)
	}()
	for len(h.items) > 0 && !now.Before(h.items[0].at.Add(h.timeout)) {
		m := h.items[0]
		h.pop()
		k, id := classify(m.data)
		switch k {
		case kindRequest:
			message := fmt.Sprintf("daemon unreachable for %s", h.timeout)
			if h.peerMismatch {
				message = "daemon identity mismatch; action required: verify private listener and token"
			} else if h.suspended {
				message = "authorization denied; action required: check access or credentials; rechecking automatically"
			}
			resp := fmt.Appendf(nil,
				`{"jsonrpc":"2.0","id":%s,"error":{"code":-32000,"message":"mcp-proxy: %s"}}`,
				id, message)
			if _, err := h.stdout.Write(append(resp, '\n')); err != nil {
				return &stdoutError{err: err}
			}
		case kindNotification:
			notifications++
		case kindResponse:
			responses++
		default:
			unparseable++
		}
	}
	return nil
}

// kind is what a line from stdin is, as far as an outage cares.
type kind int

const (
	kindUnparseable  kind = iota // not JSON, or a method that is not a string
	kindRequest                  // a method and an id
	kindNotification             // a method, no id
	kindResponse                 // an id, no method: a client's answer to a server request
)

// classify returns the kind of msg and, for a request or response, its id as
// received.
func classify(msg []byte) (kind, json.RawMessage) {
	var env struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
	}
	if json.Unmarshal(msg, &env) != nil {
		return kindUnparseable, nil
	}
	hasID := len(env.ID) > 0 && !bytes.Equal(env.ID, []byte("null"))
	switch {
	case env.Method != "" && hasID:
		return kindRequest, env.ID
	case env.Method != "":
		return kindNotification, nil
	case hasID:
		return kindResponse, env.ID
	}
	return kindUnparseable, nil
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
	if r.err != nil {
		return nil, r.err
	}
	// The dial and stdin's close can be ready together, and select picks one at
	// random. A connection made after the client left must not be handed on:
	// the caller would send it the held backlog.
	select {
	case <-stdinClosed:
		_ = r.conn.CloseNow()
		return nil, errStdinClosed
	default:
	}
	if err := ctx.Err(); err != nil {
		_ = r.conn.CloseNow()
		return nil, err
	}
	return r.conn, nil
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
