package reconnect

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var errStdoutClosed = errors.New("stdout closed")

// failWriter is a stdout whose every write fails. It calls onFail, if set,
// before failing, so a test can end stdin while the reader is failing.
type failWriter struct{ onFail func() }

func (w failWriter) Write([]byte) (int, error) {
	if w.onFail != nil {
		w.onFail()
	}
	return 0, errStdoutClosed
}

// stallConn blocks its failOn-th Write until the connection context is
// cancelled, then fails it. Read returns one message once that Write has
// started, so the reader's stdout failure always cancels the stalled Write.
// With failOn == 0 no Write is stalled and Read returns its message at once.
type stallConn struct {
	failOn  int32
	calls   atomic.Int32
	started chan struct{}
	once    sync.Once
	read    atomic.Bool
}

func newStallConn(failOn int32) *stallConn {
	c := &stallConn{failOn: failOn, started: make(chan struct{})}
	if failOn == 0 {
		close(c.started)
	}
	return c
}

func (c *stallConn) Read(ctx context.Context) (websocket.MessageType, []byte, error) {
	select {
	case <-c.started:
	case <-ctx.Done():
		return 0, nil, ctx.Err()
	}
	if c.read.CompareAndSwap(false, true) {
		return websocket.MessageText, []byte(`{"jsonrpc":"2.0","id":99,"result":{}}`), nil
	}
	<-ctx.Done()
	return 0, nil, ctx.Err()
}

func (c *stallConn) Write(ctx context.Context, _ websocket.MessageType, _ []byte) error {
	if c.calls.Add(1) < c.failOn {
		return nil
	}
	c.once.Do(func() { close(c.started) })
	<-ctx.Done()
	return ctx.Err()
}

func (c *stallConn) Ping(context.Context) error { return nil }
func (c *stallConn) CloseNow() error            { return nil }

// TestRunConnection_ReaderErrorSurfaces checks that a reader failure racing
// with the end of a connection reaches the caller instead of being dropped.
func TestRunConnection_ReaderErrorSurfaces(t *testing.T) {
	handshakeCached := func() *handshake {
		return &handshake{
			initRequest: []byte(`{"jsonrpc":"2.0","id":1,"method":"initialize"}`),
			initID:      []byte("1"),
			initialized: []byte(`{"jsonrpc":"2.0","method":"notifications/initialized"}`),
		}
	}

	tests := []struct {
		name        string
		failOn      int32
		hs          func() *handshake
		pending     []byte
		line        []byte
		eof         bool
		isReconnect bool
		wantWrite   string
	}{
		{
			name: "replayed initialize", failOn: 1, hs: handshakeCached,
			isReconnect: true, wantWrite: "writing replayed initialize",
		},
		{
			name: "replayed initialized", failOn: 2, hs: handshakeCached,
			isReconnect: true, wantWrite: "writing replayed initialized",
		},
		{
			name: "pending message", failOn: 1, hs: func() *handshake { return &handshake{} },
			pending: []byte(`{"id":5}`), wantWrite: "writing held message to daemon",
		},
		{
			name: "stdin line", failOn: 1, hs: func() *handshake { return &handshake{} },
			line: []byte(`{"id":6}`), wantWrite: "writing to daemon",
		},
		{
			name: "stdin EOF", failOn: 0, hs: func() *handshake { return &handshake{} },
			eof: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			lines := make(chan stamped, 1)
			if tt.line != nil {
				lines <- stamped{data: tt.line, at: time.Now()}
			}
			stdout := failWriter{}
			if tt.eof {
				// Stdin ends while the reader is failing, before the reader
				// reports and cancels the connection: the writer sees EOF
				// with a reader error already on its way.
				stdout.onFail = func() { close(lines) }
			}
			stdinDone := make(chan error, 1)
			logger := slog.New(slog.NewTextHandler(io.Discard, nil))

			h := newHeld(stdout)
			if tt.pending != nil {
				h.add(stamped{data: tt.pending, at: time.Now()})
			}
			err := runConnection(
				context.Background(), newStallConn(tt.failOn), lines, stdinDone, make(chan struct{}),
				stdout, h, Config{}, logger, tt.hs(), tt.isReconnect,
			)

			require.Error(t, err)
			assert.ErrorIs(t, err, errStdoutClosed)
			assert.ErrorContains(t, err, "writing to stdout")
			if tt.wantWrite != "" {
				assert.ErrorContains(t, err, tt.wantWrite)
			}
		})
	}
}
