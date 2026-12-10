package reconnect

import (
	"fmt"
	"io"
	"syscall"
	"testing"

	"github.com/punt-labs/mcp-proxy/internal/transport"
	"github.com/stretchr/testify/assert"
)

// TestFailureReason_InsideStdinClosedError checks that a reader failure that
// travels in a stdinClosedError is still named in the log.
func TestFailureReason_InsideStdinClosedError(t *testing.T) {
	tests := []struct {
		name   string
		reader error
		want   string
	}{
		{"reset", fmt.Errorf("reading from daemon: %w", syscall.ECONNRESET), "connection_reset"},
		{"unexpected eof", fmt.Errorf("reading from daemon: %w", io.ErrUnexpectedEOF), "unexpected_eof"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := &stdinClosedError{reader: tt.reader}
			assert.Equal(t, tt.want, transport.FailureReason(err))
		})
	}
}
