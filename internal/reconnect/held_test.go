package reconnect

import (
	"context"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/punt-labs/mcp-proxy/internal/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// recConn records every message written to it and has nothing to read.
type recConn struct {
	mu   sync.Mutex
	sent []string
}

func (c *recConn) Write(_ context.Context, _ websocket.MessageType, p []byte) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sent = append(c.sent, string(p))
	return nil
}

func (c *recConn) messages() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.sent...)
}

func (c *recConn) Read(ctx context.Context) (websocket.MessageType, []byte, error) {
	<-ctx.Done()
	return 0, nil, ctx.Err()
}
func (c *recConn) Ping(context.Context) error { return nil }
func (c *recConn) CloseNow() error            { return nil }

// outage is a proxy run against a daemon that is down, with stdin held open.
type outage struct {
	stdin  *io.PipeWriter
	stdout *testutil.SafeBuffer
	logs   *testutil.SafeBuffer
	done   chan error
}

// startOutage runs RunWithConfig against dial with the given request timeout.
// Stdin stays open until the test closes it, and the run is cancelled when the
// test ends.
func startOutage(t *testing.T, timeout time.Duration, dial DialFunc) *outage {
	t.Helper()
	pr, pw := io.Pipe()
	o := &outage{
		stdin:  pw,
		stdout: &testutil.SafeBuffer{},
		logs:   &testutil.SafeBuffer{},
		done:   make(chan error, 1),
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() {
		cancel()
		_ = pw.Close()
	})
	logger := slog.New(slog.NewTextHandler(o.logs, nil))
	go func() {
		o.done <- RunWithConfig(ctx, pr, o.stdout, dial, Config{RequestTimeout: timeout}, logger)
	}()
	return o
}

// send writes one line to the proxy's stdin.
func (o *outage) send(t *testing.T, line string) {
	t.Helper()
	_, err := o.stdin.Write([]byte(line + "\n"))
	require.NoError(t, err)
}

// running reports whether RunWithConfig is still running.
func (o *outage) running() bool {
	select {
	case <-o.done:
		return false
	default:
		return true
	}
}

func daemonDown(context.Context) (Conn, error) { return nil, errDialDown }

// TestRun_RequestAnsweredWhenDaemonStaysDown checks that a request held past
// the timeout gets a JSON-RPC error carrying its id exactly as received, and
// that the proxy keeps running.
func TestRun_RequestAnsweredWhenDaemonStaysDown(t *testing.T) {
	tests := []struct {
		name string
		id   string
	}{
		{"number", `7`},
		{"string", `"abc"`},
		{"number as written", `1.50`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			o := startOutage(t, 200*time.Millisecond, daemonDown)

			o.send(t, `{"jsonrpc":"2.0","id":`+tt.id+`,"method":"tools/call"}`)

			want := `{"jsonrpc":"2.0","id":` + tt.id +
				`,"error":{"code":-32000,"message":"mcp-proxy: daemon unreachable for 200ms"}}` + "\n"
			require.Eventually(t, func() bool { return o.stdout.String() == want },
				3*time.Second, 10*time.Millisecond, "stdout: %q", o.stdout.String())
			assert.True(t, o.running(), "proxy must keep running")
		})
	}
}

// TestRun_NotificationAgesOut checks that a held message that is not a
// request is dropped silently on stdout, and logged by count, not content.
func TestRun_NotificationAgesOut(t *testing.T) {
	tests := []struct {
		name  string
		line  string
		count string
	}{
		{"notification", `{"jsonrpc":"2.0","method":"notifications/x","params":{"k":"s3cret"}}`, "notifications=1"},
		{"client response", `{"jsonrpc":"2.0","id":3,"result":{"k":"s3cret"}}`, "responses=1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			o := startOutage(t, 100*time.Millisecond, daemonDown)

			o.send(t, tt.line)

			require.Eventually(t, func() bool {
				return strings.Contains(o.logs.String(), "Dropped held messages")
			}, 3*time.Second, 10*time.Millisecond, "logs: %q", o.logs.String())
			assert.Contains(t, o.logs.String(), tt.count)
			assert.NotContains(t, o.logs.String(), "s3cret")
			assert.Empty(t, o.stdout.String())
			assert.True(t, o.running(), "proxy must keep running")
		})
	}
}

// TestRun_HeldMessagesDeliveredWhenDaemonReturns checks that messages held
// during an outage reach the daemon in order, with no error response, when it
// comes back before the deadline.
func TestRun_HeldMessagesDeliveredWhenDaemonReturns(t *testing.T) {
	up := make(chan struct{})
	conn := &recConn{}
	dial := func(context.Context) (Conn, error) {
		select {
		case <-up:
			return conn, nil
		default:
			return nil, errDialDown
		}
	}
	o := startOutage(t, time.Minute, dial)
	want := []string{
		`{"jsonrpc":"2.0","id":1,"method":"a"}`,
		`{"jsonrpc":"2.0","method":"b"}`,
		`{"jsonrpc":"2.0","id":2,"method":"c"}`,
	}
	for _, line := range want {
		o.send(t, line)
	}

	close(up)

	require.Eventually(t, func() bool { return len(conn.messages()) == len(want) },
		5*time.Second, 10*time.Millisecond, "delivered: %v", conn.messages())
	assert.Equal(t, want, conn.messages())
	assert.Empty(t, o.stdout.String())
}

// TestRun_StdinEOFAfterManyLinesDuringOutage checks that a client that writes
// more lines than the channel holds, then closes stdin, does not leave the
// proxy retrying: the scanner must always be able to reach EOF.
func TestRun_StdinEOFAfterManyLinesDuringOutage(t *testing.T) {
	var sb strings.Builder
	for range 200 {
		sb.WriteString(`{"jsonrpc":"2.0","method":"n"}` + "\n")
	}

	err := runBounded(t, strings.NewReader(sb.String()), io.Discard, daemonDown)

	assert.NoError(t, err)
}
