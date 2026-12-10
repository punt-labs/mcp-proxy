package reconnect

import (
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/punt-labs/mcp-proxy/internal/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// expiredHeld returns a held list whose lines are all past their deadline.
func expiredHeld(stdout io.Writer, logs *testutil.SafeBuffer, lines ...string) *held {
	h := &held{
		timeout: time.Second,
		stdout:  stdout,
		logger:  slog.New(slog.NewTextHandler(logs, nil)),
	}
	at := time.Now().Add(-time.Hour)
	for _, l := range lines {
		h.add(stamped{data: []byte(l), at: at})
	}
	return h
}

// TestExpire_CountsEachKind checks that the drop log separates notifications,
// client responses and lines that are not JSON-RPC, and never shows content.
func TestExpire_CountsEachKind(t *testing.T) {
	logs := &testutil.SafeBuffer{}
	h := expiredHeld(io.Discard, logs,
		`{"jsonrpc":"2.0","method":"n","params":{"k":"s3cret"}}`,
		`{"jsonrpc":"2.0","method":"n2"}`,
		`{"jsonrpc":"2.0","id":3,"result":{"k":"s3cret"}}`,
		`not json s3cret`,
		`{"jsonrpc":"2.0","id":4,"method":5}`,
		`{"jsonrpc":"2.0","id":5,"method":"m"}`,
	)

	require.NoError(t, h.expire(time.Now()))

	out := logs.String()
	assert.Contains(t, out, "Dropped held messages past the request timeout")
	assert.Contains(t, out, "notifications=2")
	assert.Contains(t, out, "responses=1")
	assert.Contains(t, out, "unparseable=2")
	assert.Contains(t, out, "timeout=1s")
	assert.NotContains(t, out, "s3cret")
}

// TestExpire_LogsCountsWhenStdoutFails checks that the drops made before a
// failed write are still logged.
func TestExpire_LogsCountsWhenStdoutFails(t *testing.T) {
	logs := &testutil.SafeBuffer{}
	h := expiredHeld(failWriter{}, logs,
		`{"jsonrpc":"2.0","method":"n"}`,
		`{"jsonrpc":"2.0","id":5,"method":"m"}`,
	)

	err := h.expire(time.Now())

	var se *stdoutError
	require.ErrorAs(t, err, &se)
	assert.Contains(t, logs.String(), "notifications=1")
}
