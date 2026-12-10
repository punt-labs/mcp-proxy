package reconnect

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/punt-labs/mcp-proxy/internal/transport"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var (
	errPingLost = errors.New("pong lost")
	errReadLost = errors.New("peer reset")
)

// scriptConn is a connection that accepts every write and has nothing to
// read. Read blocks until its context is done, then reports readErr, or the
// context error when readErr is nil. Ping reports pingErr.
type scriptConn struct {
	readErr error
	pingErr error
}

func (c *scriptConn) Read(ctx context.Context) (websocket.MessageType, []byte, error) {
	<-ctx.Done()
	if c.readErr != nil {
		return 0, nil, c.readErr
	}
	return 0, nil, ctx.Err()
}

func (c *scriptConn) Write(context.Context, websocket.MessageType, []byte) error { return nil }
func (c *scriptConn) Ping(context.Context) error                                 { return c.pingErr }
func (c *scriptConn) CloseNow() error                                            { return nil }

// runOne runs one connection with fresh state and returns its error.
func runOne(conn Conn, lines <-chan stamped, stdinClosed <-chan struct{}, stdout io.Writer, cfg Config) error {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	err := runConnection(
		context.Background(), conn, lines, make(chan error, 1), stdinClosed,
		stdout, newHeld(stdout), cfg, logger, &handshake{}, false,
	)
	return err
}

// TestRunConnection_KeepaliveFailureKeepsCause checks that a failed ping is
// the reason the connection ended, not an unclassified cancellation.
func TestRunConnection_KeepaliveFailureKeepsCause(t *testing.T) {
	tests := []struct {
		name       string
		pingErr    error
		wantReason string
	}{
		{"ping error", errPingLost, "unclassified"},
		{"pong timeout", fmt.Errorf("failed to wait for pong: %w", context.DeadlineExceeded), "timeout"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := Config{PingInterval: 5 * time.Millisecond, PongTimeout: 5 * time.Millisecond}

			err := runOne(&scriptConn{pingErr: tt.pingErr}, make(chan stamped), make(chan struct{}), io.Discard, cfg)

			require.ErrorIs(t, err, tt.pingErr)
			assert.ErrorContains(t, err, "keepalive ping")
			assert.Equal(t, tt.wantReason, transport.FailureReason(err))
		})
	}
}

// TestRunConnection_ReadErrorAtCancelSurfaces checks that a daemon read
// failure that lands as the connection is cancelled is kept, while the
// context error our own cancel causes is not reported as a failure.
func TestRunConnection_ReadErrorAtCancelSurfaces(t *testing.T) {
	tests := []struct {
		name    string
		readErr error
		want    error
	}{
		{"real read failure", errReadLost, errReadLost},
		{"own cancellation", nil, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			lines := make(chan stamped)
			close(lines) // stdin EOF: the writer cancels the connection

			err := runOne(&scriptConn{readErr: tt.readErr}, lines, make(chan struct{}), io.Discard, Config{})

			var sc *stdinClosedError
			require.ErrorAs(t, err, &sc)
			if tt.want == nil {
				assert.NoError(t, sc.reader)
			} else {
				assert.ErrorIs(t, sc.reader, tt.want)
			}
		})
	}
}

// TestRunConnection_ReaderFailureWithStdinClosed checks that when the reader
// fails as stdin closes, and the connection ends through the cancel rather
// than through the closed lines channel, the result is still the shutdown
// signal. Otherwise the caller logs "reconnecting" and skips the reader error.
func TestRunConnection_ReaderFailureWithStdinClosed(t *testing.T) {
	stdinClosed := make(chan struct{})
	stdout := failWriter{onFail: func() { close(stdinClosed) }}

	// lines stays open and empty, so only the cancel can end the writer.
	err := runOne(newStallConn(0), make(chan stamped), stdinClosed, stdout, Config{})

	var sc *stdinClosedError
	require.ErrorAs(t, err, &sc)
	assert.ErrorIs(t, sc.reader, errStdoutClosed)
}

func discardLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// newHeld returns an empty held list with the default timeout.
func newHeld(stdout io.Writer) *held {
	return &held{timeout: DefaultRequestTimeout, stdout: stdout, logger: discardLogger()}
}
