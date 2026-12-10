package reconnect

import (
	"context"
	"errors"
	"io"
	"sync/atomic"
	"testing"

	"github.com/punt-labs/mcp-proxy/internal/transport"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestRun_StdoutFailureIsFatal checks that a broken stdout ends the run
// instead of redialing: a new connection cannot deliver replies to a client
// whose stdout is closed.
func TestRun_StdoutFailureIsFatal(t *testing.T) {
	tests := []struct {
		name   string
		failOn int32
		stdin  string
	}{
		{"reader failure alone", 0, ""},
		{"joined with a write failure", 1, `{"id":1}` + "\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Stdin stays open: only the stdout failure can end the run.
			pr, pw := io.Pipe()
			t.Cleanup(func() { _ = pw.Close() })
			if tt.stdin != "" {
				go func() { _, _ = pw.Write([]byte(tt.stdin)) }()
			}
			var dials atomic.Int32
			dial := func(context.Context) (Conn, error) {
				dials.Add(1)
				return newStallConn(tt.failOn), nil
			}

			err := runBounded(t, pr, failWriter{}, dial)

			require.ErrorIs(t, err, errStdoutClosed)
			assert.Equal(t, int32(1), dials.Load(), "dials")
		})
	}
}

// TestStdoutError_FailureReason checks that logs name the failure, even when
// the error is joined with a write error.
func TestStdoutError_FailureReason(t *testing.T) {
	err := errors.Join(errors.New("writing to daemon"), &stdoutError{err: errStdoutClosed})

	assert.Equal(t, "stdout_closed", transport.FailureReason(err))
}
