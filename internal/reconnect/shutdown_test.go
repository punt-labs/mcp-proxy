package reconnect

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/punt-labs/mcp-proxy/internal/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestLogReaderAtShutdown checks that a stdout failure at shutdown is reported
// as the client leaving, and a daemon failure as the daemon failing.
func TestLogReaderAtShutdown(t *testing.T) {
	tests := []struct {
		name    string
		err     error
		want    string
		notWant string
	}{
		{"stdout", &stdoutError{err: errStdoutClosed}, "stdout closed at shutdown", "Daemon reader failed"},
		{"stdout joined", errors.Join(&stdoutError{err: errStdoutClosed}), "stdout closed at shutdown", "Daemon reader failed"},
		{"daemon", fmt.Errorf("reading from daemon: %w", errReadLost), "Daemon reader failed before stdin closed", "stdout closed"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			logs := &testutil.SafeBuffer{}

			logReaderAtShutdown(slog.New(slog.NewTextHandler(logs, nil)), tt.err)

			assert.Contains(t, logs.String(), tt.want)
			assert.NotContains(t, logs.String(), tt.notWant)
		})
	}
}

// closeConn is a connection that records CloseNow.
type closeConn struct{ closed atomic.Bool }

func (c *closeConn) Write(context.Context, websocket.MessageType, []byte) error { return nil }
func (c *closeConn) Read(ctx context.Context) (websocket.MessageType, []byte, error) {
	<-ctx.Done()
	return 0, nil, ctx.Err()
}
func (c *closeConn) Ping(context.Context) error { return nil }
func (c *closeConn) CloseNow() error            { c.closed.Store(true); return nil }

// TestDialHolding_StdinClosedWinsOverDial checks that a dial that succeeds as
// stdin closes is not used: the client is gone, so the connection is closed
// and the caller shuts down. The two events are ready together, so the race
// is repeated; before the fix it picked the connection about half the time.
func TestDialHolding_StdinClosedWinsOverDial(t *testing.T) {
	for range 200 {
		conn := &closeConn{}
		dial := func(context.Context) (Conn, error) { return conn, nil }
		stdinClosed := make(chan struct{})
		close(stdinClosed)
		lines := make(chan stamped)
		close(lines)

		c, err := dialHolding(context.Background(), dial, lines, stdinClosed, newHeld(nil))

		require.ErrorIs(t, err, errStdinClosed)
		assert.Nil(t, c)
		// The hold path closes the connection from a goroutine.
		require.Eventually(t, conn.closed.Load, time.Second, time.Millisecond, "connection must be closed")
	}
}
