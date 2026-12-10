package reconnect

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/punt-labs/mcp-proxy/internal/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// feedConn records every Write and returns the messages sent to in from Read.
// Closing fail makes Read fail, as a daemon dropping the connection does.
type feedConn struct {
	mu   sync.Mutex
	sent []string
	in   chan []byte
	fail chan struct{}
}

func newFeedConn() *feedConn {
	return &feedConn{in: make(chan []byte, 8), fail: make(chan struct{})}
}

func (c *feedConn) Write(_ context.Context, _ websocket.MessageType, p []byte) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sent = append(c.sent, string(p))
	return nil
}

func (c *feedConn) messages() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.sent...)
}

func (c *feedConn) Read(ctx context.Context) (websocket.MessageType, []byte, error) {
	select {
	case p := <-c.in:
		return websocket.MessageText, p, nil
	case <-c.fail:
		return 0, nil, errors.New("daemon dropped the connection")
	case <-ctx.Done():
		return 0, nil, ctx.Err()
	}
}
func (c *feedConn) Ping(context.Context) error { return nil }
func (c *feedConn) CloseNow() error            { return nil }

// TestRun_HeldMessagesFollowHandshakeReplay checks the order on a connection
// made after an outage: the replayed initialize, the replayed initialized,
// then the messages held meanwhile, in arrival order. The daemon's answer to
// the replayed initialize must not reach stdout.
func TestRun_HeldMessagesFollowHandshakeReplay(t *testing.T) {
	const (
		initialize  = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`
		initialized = `{"jsonrpc":"2.0","method":"notifications/initialized"}`
		held1       = `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`
		held2       = `{"jsonrpc":"2.0","method":"notifications/x"}`
		sentinel    = `{"jsonrpc":"2.0","method":"sentinel"}`
	)
	conn1, conn2 := newFeedConn(), newFeedConn()
	var dials atomic.Int32
	up := make(chan struct{})
	dial := func(context.Context) (Conn, error) {
		n := dials.Add(1)
		if n == 1 {
			return conn1, nil
		}
		if isOpen(up) {
			return conn2, nil
		}
		return nil, errDialDown
	}
	o := startOutage(t, time.Minute, dial)

	o.send(t, initialize)
	o.send(t, initialized)
	require.Eventually(t, func() bool { return len(conn1.messages()) == 2 },
		5*time.Second, time.Millisecond)
	close(conn1.fail)
	// A failed dial means the proxy is in the outage.
	require.Eventually(t, func() bool { return dials.Load() >= 2 },
		5*time.Second, time.Millisecond)
	o.send(t, held1)
	o.send(t, held2)
	close(up)
	// Wait until the replayed initialize is written, so the proxy has
	// registered its ID to swallow before the answer can be read.
	require.Eventually(t, func() bool { return len(conn2.messages()) >= 1 },
		5*time.Second, time.Millisecond)
	// The replayed initialize's answer, then a marker that follows it.
	conn2.in <- []byte(`{"jsonrpc":"2.0","id":1,"result":{}}`)
	conn2.in <- []byte(sentinel)

	want := []string{initialize, initialized, held1, held2}
	require.Eventually(t, func() bool { return len(conn2.messages()) == len(want) },
		5*time.Second, time.Millisecond)
	assert.Equal(t, want, conn2.messages())
	// The reader writes in order, so the sentinel alone on stdout proves the
	// replay's answer was swallowed.
	require.Eventually(t, func() bool { return o.stdout.String() != "" },
		5*time.Second, time.Millisecond)
	assert.Equal(t, sentinel+"\n", o.stdout.String())
}

func isOpen(c <-chan struct{}) bool {
	select {
	case <-c:
		return true
	default:
		return false
	}
}

// failFirstConn fails its first Write and records the rest.
type failFirstConn struct {
	*feedConn
	failed atomic.Bool
}

func (c *failFirstConn) Write(ctx context.Context, typ websocket.MessageType, p []byte) error {
	if c.failed.CompareAndSwap(false, true) {
		return errors.New("write failed")
	}
	return c.feedConn.Write(ctx, typ, p)
}

// TestRun_FailedWriteKeepsMessageAndPosition checks that a message whose write
// failed goes first, exactly once, to the next connection.
func TestRun_FailedWriteKeepsMessageAndPosition(t *testing.T) {
	first := &failFirstConn{feedConn: newFeedConn()}
	second := newFeedConn()
	var dials atomic.Int32
	dial := func(context.Context) (Conn, error) {
		if dials.Add(1) == 1 {
			return first, nil
		}
		return second, nil
	}
	o := startOutage(t, time.Minute, dial)
	lines := []string{
		`{"jsonrpc":"2.0","id":1,"method":"a"}`,
		`{"jsonrpc":"2.0","method":"b"}`,
		`{"jsonrpc":"2.0","id":2,"method":"c"}`,
	}
	for _, l := range lines {
		o.send(t, l)
	}

	require.Eventually(t, func() bool { return len(second.messages()) == len(lines) },
		5*time.Second, time.Millisecond)
	assert.Equal(t, lines, second.messages())
	assert.Empty(t, first.messages(), "the failed write must not count as sent")
}

// TestRunConnection_FailedWriteKeepsArrivalTime checks that the requeued
// message keeps the arrival time it had, so it still expires on its original
// deadline and not one measured from the failure.
func TestRunConnection_FailedWriteKeepsArrivalTime(t *testing.T) {
	const timeout = time.Minute
	arrived := time.Now().Add(-30 * time.Second)
	m := stamped{data: []byte(`{"jsonrpc":"2.0","id":9,"method":"m"}`), at: arrived}
	lines := make(chan stamped, 1)
	lines <- m
	stdout := &testutil.SafeBuffer{}
	h := &held{timeout: timeout, stdout: stdout, logger: discardLogger()}

	err := runConnection(context.Background(), &failFirstConn{feedConn: newFeedConn()}, lines,
		make(chan error, 1), make(chan struct{}), stdout, h, Config{}, discardLogger(), &handshake{}, false)

	require.Error(t, err)
	require.Equal(t, 1, h.len())
	assert.Equal(t, m.data, h.front().data)
	assert.True(t, h.front().at.Equal(arrived), "arrival time kept")

	require.NoError(t, h.expire(arrived.Add(timeout-time.Nanosecond)))
	assert.Empty(t, stdout.String(), "not yet expired")
	require.NoError(t, h.expire(arrived.Add(timeout)))
	assert.Contains(t, stdout.String(), `"id":9,"error":{"code":-32000,"message":"mcp-proxy: daemon unreachable for 1m0s"}`)
}
