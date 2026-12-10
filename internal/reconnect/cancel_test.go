package reconnect

import (
	"context"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// gatedStdin yields one line at once, then, after gate is closed, a second
// line and EOF.
type gatedStdin struct {
	gate <-chan struct{}
	step int
}

func (s *gatedStdin) Read(p []byte) (int, error) {
	switch s.step {
	case 0:
		s.step++
		return copy(p, `{"id":0}`+"\n"), nil
	case 1:
		<-s.gate
		s.step++
		return copy(p, `{"id":1}`+"\n"), nil
	}
	return 0, io.EOF
}

// slowWriteConn holds its first Write, ignoring cancellation, until release
// is closed, so a test can cancel while the writer is busy.
type slowWriteConn struct {
	entered chan struct{}
	release <-chan struct{}
	once    sync.Once
}

func (c *slowWriteConn) Write(context.Context, websocket.MessageType, []byte) error {
	c.once.Do(func() {
		close(c.entered)
		<-c.release
	})
	return nil
}

func (c *slowWriteConn) Read(ctx context.Context) (websocket.MessageType, []byte, error) {
	<-ctx.Done()
	return 0, nil, ctx.Err()
}
func (c *slowWriteConn) Ping(context.Context) error { return nil }
func (c *slowWriteConn) CloseNow() error            { return nil }

// TestRun_CancelIsNotACleanExit checks that SIGINT/SIGTERM never reads as a
// clean stdin EOF. Cancelling interrupts the stdin goroutine's enqueue, which
// closes lines and stdinClosed, so the run sees "cancelled" and "stdin closed"
// together and must report the cancel.
//
// The outcome depends on which of two ready channels a select picks, so one
// iteration passes or fails by chance; the loop makes a failure certain.
func TestRun_CancelIsNotACleanExit(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	clean := 0
	const n = 200
	for range n {
		ctx, cancel := context.WithCancel(context.Background())
		gate := make(chan struct{})
		release := make(chan struct{})
		stdin := &gatedStdin{gate: gate}
		conn := &slowWriteConn{entered: make(chan struct{}), release: release}
		dial := func(context.Context) (Conn, error) { return conn, nil }

		done := make(chan error, 1)
		go func() { done <- RunWithConfig(ctx, stdin, io.Discard, dial, Config{}, logger) }()

		<-conn.entered
		cancel()
		close(gate)
		time.Sleep(5 * time.Millisecond) // let the stdin goroutine finish
		close(release)

		select {
		case err := <-done:
			if err == nil {
				clean++
			}
		case <-time.After(5 * time.Second):
			cancel()
			require.FailNow(t, "RunWithConfig did not return after cancel")
		}
	}
	assert.Zero(t, clean, "runs of %d that returned nil after cancel", n)
}
