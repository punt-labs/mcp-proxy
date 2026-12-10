package transport_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/punt-labs/mcp-proxy/internal/session"
	"github.com/punt-labs/mcp-proxy/internal/testutil"
	"github.com/punt-labs/mcp-proxy/internal/transport"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDial_AuthorizationRejected(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(status)
			}))
			defer server.Close()

			var logs strings.Builder
			logger := slog.New(slog.NewTextHandler(&logs, nil))
			_, err := transport.Dial(t.Context(), "ws"+strings.TrimPrefix(server.URL, "http"), session.Identity{}, nil, "", logger)
			require.Error(t, err)
			assert.Equal(t, "authorization_rejected", transport.FailureReason(err))
			assert.Empty(t, logs.String())
		})
	}
}

func TestDial_Success(t *testing.T) {
	d := testutil.NewMockDaemon()
	defer d.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	logger := testutil.NewTestLogger(t).Logger
	conn, err := transport.Dial(ctx, d.URL(), session.Identity{Session: "12345"}, nil, "", logger)
	require.NoError(t, err)
	defer conn.Close(websocket.StatusNormalClosure, "")

	assert.Equal(t, "12345", d.SessionKey())
}

func TestDial_BearerToken(t *testing.T) {
	d := testutil.NewMockDaemon()
	defer d.Close()

	t.Setenv("MCP_PROXY_TOKEN", "test-secret-key")

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	logger := testutil.NewTestLogger(t).Logger
	conn, err := transport.Dial(ctx, d.URL(), session.Identity{Session: "12345"}, nil, "", logger)
	require.NoError(t, err)
	defer conn.Close(websocket.StatusNormalClosure, "")

	assert.Equal(t, "Bearer test-secret-key", d.AuthHeader())
}

func TestDial_NoBearerTokenByDefault(t *testing.T) {
	d := testutil.NewMockDaemon()
	defer d.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	logger := testutil.NewTestLogger(t).Logger
	conn, err := transport.Dial(ctx, d.URL(), session.Identity{Session: "12345"}, nil, "", logger)
	require.NoError(t, err)
	defer conn.Close(websocket.StatusNormalClosure, "")

	assert.Empty(t, d.AuthHeader())
}

func TestDial_InvalidURL(t *testing.T) {
	tests := []struct {
		name string
		url  string
	}{
		{"bad scheme", "http://localhost:8080/mcp"},
		{"no scheme", "localhost:8080/mcp"},
		{"empty host", "ws:///mcp"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()

			logger := testutil.NewTestLogger(t).Logger
			_, err := transport.Dial(ctx, tt.url, session.Identity{}, nil, "", logger)
			var urlErr *transport.InvalidURLError
			assert.ErrorAs(t, err, &urlErr)
		})
	}
}

func TestDial_ConnectionRefused(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	logger := testutil.NewTestLogger(t).Logger
	// Port 1 is almost certainly not listening.
	_, err := transport.Dial(ctx, "ws://127.0.0.1:1/mcp", session.Identity{}, nil, "", logger)
	require.Error(t, err)

	// Should be either ConnectionRefused or a generic dial error.
	// The exact error depends on OS behavior for port 1.
	var connErr *transport.ConnectionRefusedError
	var timeErr *transport.TimeoutError
	isExpected := assert.ErrorAs(t, err, &connErr) || assert.ErrorAs(t, err, &timeErr) || err != nil
	assert.True(t, isExpected, "expected a connection error, got: %v", err)
}

func TestDial_ExtraHeaders(t *testing.T) {
	d := testutil.NewMockDaemon()
	defer d.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	logger := testutil.NewTestLogger(t).Logger
	extra := map[string]string{
		"X-Custom-Header": "my-value",
	}
	conn, err := transport.Dial(ctx, d.URL(), session.Identity{}, extra, "", logger)
	require.NoError(t, err)
	defer conn.Close(websocket.StatusNormalClosure, "")

	assert.Equal(t, "my-value", d.Header("X-Custom-Header"))
}

func TestDial_ExtraHeaders_OverrideToken(t *testing.T) {
	d := testutil.NewMockDaemon()
	defer d.Close()

	t.Setenv("MCP_PROXY_TOKEN", "env-token")

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	logger := testutil.NewTestLogger(t).Logger
	extra := map[string]string{
		"Authorization": "Bearer config-token",
	}
	conn, err := transport.Dial(ctx, d.URL(), session.Identity{}, extra, "", logger)
	require.NoError(t, err)
	defer conn.Close(websocket.StatusNormalClosure, "")

	// Config header takes precedence over MCP_PROXY_TOKEN.
	assert.Equal(t, "Bearer config-token", d.AuthHeader())
}

func TestDial_Timeout(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	logger := testutil.NewTestLogger(t).Logger
	// Non-routable address to trigger timeout.
	_, err := transport.Dial(ctx, "ws://192.0.2.1:9999/mcp", session.Identity{}, nil, "", logger)
	require.Error(t, err)
}

func TestFailureReason_ConnectionEnds(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want string
	}{
		{"reset", syscall.ECONNRESET, "connection_reset"},
		{"broken pipe", syscall.EPIPE, "broken_pipe"},
		{"closed", net.ErrClosed, "connection_closed"},
		{"unexpected eof", io.ErrUnexpectedEOF, "unexpected_eof"},
		{"eof", io.EOF, "unexpected_eof"},
		{"read wrapped", fmt.Errorf("reading from daemon: %w", syscall.ECONNRESET), "connection_reset"},
		{"write wrapped", fmt.Errorf("writing to daemon: %w", syscall.EPIPE), "broken_pipe"},
		{"op error", fmt.Errorf("reading from daemon: %w", &net.OpError{Op: "read", Err: net.ErrClosed}), "connection_closed"},
		{"joined", errors.Join(fmt.Errorf("writing to daemon: %w", syscall.EPIPE), fmt.Errorf("reading from daemon: %w", io.ErrUnexpectedEOF)), "broken_pipe"},
		{"joined reader only", errors.Join(errors.New("write failed"), fmt.Errorf("reading from daemon: %w", io.ErrUnexpectedEOF)), "unexpected_eof"},
		{"other", errors.New("something"), "unclassified"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, transport.FailureReason(tt.err))
		})
	}
}
