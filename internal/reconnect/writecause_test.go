package reconnect

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/punt-labs/mcp-proxy/internal/transport"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// blockedWriteConn blocks every Write until its context ends, then fails it
// with the context error, as a real connection does when it is cancelled.
type blockedWriteConn struct{ pingErr error }

func (c *blockedWriteConn) Write(ctx context.Context, _ websocket.MessageType, _ []byte) error {
	<-ctx.Done()
	return fmt.Errorf("failed to write: %w", ctx.Err())
}

func (c *blockedWriteConn) Read(ctx context.Context) (websocket.MessageType, []byte, error) {
	<-ctx.Done()
	return 0, nil, ctx.Err()
}
func (c *blockedWriteConn) Ping(context.Context) error { return c.pingErr }
func (c *blockedWriteConn) CloseNow() error            { return nil }

// TestRunConnection_WriteCancelledByKeepaliveKeepsCause checks that a write
// that fails because the keepalive cancelled the connection names the
// keepalive failure, on every path that writes to the daemon.
func TestRunConnection_WriteCancelledByKeepaliveKeepsCause(t *testing.T) {
	pingErr := fmt.Errorf("failed to wait for pong: %w", context.DeadlineExceeded)
	cfg := Config{PingInterval: 5 * time.Millisecond, PongTimeout: 5 * time.Millisecond}
	req := stamped{data: []byte(`{"jsonrpc":"2.0","id":2,"method":"m"}`), at: time.Now()}
	init := []byte(`{"jsonrpc":"2.0","id":1,"method":"initialize"}`)

	tests := []struct {
		name string
		run  func(conn Conn) error
	}{
		{"live line", func(conn Conn) error {
			lines := make(chan stamped, 1)
			lines <- req
			return runWith(conn, lines, newHeld(nil), &handshake{}, false, cfg)
		}},
		{"held message", func(conn Conn) error {
			h := newHeld(nil)
			h.add(req)
			return runWith(conn, make(chan stamped), h, &handshake{}, false, cfg)
		}},
		{"replayed initialize", func(conn Conn) error {
			hs := &handshake{}
			hs.sniff(init)
			return runWith(conn, make(chan stamped), newHeld(nil), hs, true, cfg)
		}},
		{"replayed initialized", func(conn Conn) error {
			hs := &handshake{}
			hs.sniff(init)
			hs.sniff([]byte(`{"jsonrpc":"2.0","method":"notifications/initialized"}`))
			return runWith(&secondWriteBlocks{blockedWriteConn: conn.(*blockedWriteConn)}, make(chan stamped), newHeld(nil), hs, true, cfg)
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.run(&blockedWriteConn{pingErr: pingErr})

			require.Error(t, err)
			assert.ErrorContains(t, err, "keepalive ping")
			assert.Equal(t, "timeout", transport.FailureReason(err))
		})
	}
}

// secondWriteBlocks accepts the first Write and blocks the rest.
type secondWriteBlocks struct {
	*blockedWriteConn
	n int
}

func (c *secondWriteBlocks) Write(ctx context.Context, typ websocket.MessageType, p []byte) error {
	c.n++
	if c.n == 1 {
		return nil
	}
	return c.blockedWriteConn.Write(ctx, typ, p)
}

// runWith runs one connection against the given state.
func runWith(conn Conn, lines <-chan stamped, h *held, hs *handshake, isReconnect bool, cfg Config) error {
	return runConnection(
		context.Background(), conn, lines, make(chan error, 1), make(chan struct{}),
		discardWriter{}, h, cfg, discardLogger(), hs, isReconnect,
	)
}

type discardWriter struct{}

func (discardWriter) Write(p []byte) (int, error) { return len(p), nil }
