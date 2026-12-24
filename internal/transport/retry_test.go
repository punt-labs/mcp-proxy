package transport_test

import (
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/punt-labs/mcp-proxy/internal/transport"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRetryAfter(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		failure := errors.New("denied")
		for _, text := range []string{"", "-1", "10s", "+1", "bogus", "9223372037", "18446744073709551616"} {
			assert.Same(t, failure, transport.WithRetryAfter(failure, text), text)
		}
		for _, tc := range []struct {
			text string
			wait time.Duration
		}{
			{"0", 0},
			{" 120 ", 2 * time.Minute},
			{"00045", 45 * time.Second},
		} {
			err := transport.WithRetryAfter(failure, tc.text)
			var hint *transport.RetryAfterError
			require.ErrorAs(t, err, &hint)
			assert.ErrorIs(t, err, failure)
			assert.Equal(t, tc.wait, time.Until(hint.NotBefore))
		}
	})
}
