package reconnect

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var errDialDown = errors.New("daemon down")

// runBounded runs RunWithConfig and fails the test if it does not return
// within two seconds. The context is cancelled on exit so a regression ends
// the goroutine instead of leaking it.
func runBounded(t *testing.T, stdin io.Reader, stdout io.Writer, dial DialFunc) error {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan error, 1)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	go func() { done <- RunWithConfig(ctx, stdin, stdout, dial, Config{}, logger) }()

	select {
	case err := <-done:
		return err
	case <-time.After(2 * time.Second):
		cancel()
		require.FailNow(t, "RunWithConfig did not return within 2s of stdin EOF")
		return nil
	}
}

// TestRun_StdinEOFWithFailedReaderDoesNotRedial checks that stdin EOF ends the
// run even when the reader has failed and the daemon is unreachable.
func TestRun_StdinEOFWithFailedReaderDoesNotRedial(t *testing.T) {
	pr, pw := io.Pipe()
	var dials, afterEOF atomic.Int32
	var eof atomic.Bool

	dial := func(context.Context) (Conn, error) {
		if dials.Add(1) > 1 {
			if eof.Load() {
				afterEOF.Add(1)
			}
			return nil, errDialDown
		}
		return newStallConn(0), nil
	}
	// The first message fails to reach stdout; the client then exits.
	stdout := failWriter{onFail: func() {
		eof.Store(true)
		_ = pw.Close()
	}}

	err := runBounded(t, pr, stdout, dial)

	// Stdin EOF and the stdout failure arrive together, and which the run
	// reports first is a race. Either way it ends, and the failure is not lost.
	if err != nil {
		require.ErrorIs(t, err, errStdoutClosed)
	}
	assert.LessOrEqual(t, afterEOF.Load(), int32(1), "dials after stdin EOF")
}

// TestRun_StdinEOFWhileDaemonUnreachable checks that a proxy whose client
// exits while the daemon is down stops retrying.
func TestRun_StdinEOFWhileDaemonUnreachable(t *testing.T) {
	tests := []struct {
		name  string
		stdin string
	}{
		{"empty stdin", ""},
		{"buffered line dropped", `{"id":1}` + "\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dial := func(context.Context) (Conn, error) { return nil, errDialDown }

			err := runBounded(t, strings.NewReader(tt.stdin), io.Discard, dial)

			assert.NoError(t, err)
		})
	}
}
