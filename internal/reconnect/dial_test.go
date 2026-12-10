package reconnect

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
)

// gateReader blocks its first Read until gate is closed, then reports EOF.
type gateReader struct{ gate <-chan struct{} }

func (r *gateReader) Read([]byte) (int, error) {
	<-r.gate
	return 0, io.EOF
}

// TestRun_StdinEOFCancelsDial checks that a dial in flight when stdin closes
// is cancelled, instead of holding shutdown until its own timeout.
func TestRun_StdinEOFCancelsDial(t *testing.T) {
	dialing := make(chan struct{})
	var once sync.Once
	gate := make(chan struct{})
	go func() {
		<-dialing
		close(gate) // stdin ends only once the dial is under way
	}()
	dial := func(ctx context.Context) (Conn, error) {
		once.Do(func() { close(dialing) })
		<-ctx.Done() // a DialFunc that waits only on its context
		return nil, ctx.Err()
	}
	stdin := io.MultiReader(&gateReader{gate: gate}, strings.NewReader(""))

	err := runBounded(t, stdin, io.Discard, dial)

	assert.NoError(t, err)
}

// TestRun_StdinEOFLogsUndeliveredMessages checks that lines dropped because
// stdin closed during an outage are counted in the log, never quoted.
func TestRun_StdinEOFLogsUndeliveredMessages(t *testing.T) {
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	stdin := strings.NewReader(`{"id":1,"secret":"s3"}` + "\n" + `{"id":2}` + "\n" + `{"id":3}` + "\n")
	dial := func(context.Context) (Conn, error) { return nil, errDialDown }

	err := RunWithConfig(context.Background(), stdin, io.Discard, dial, Config{}, logger)

	assert.NoError(t, err)
	assert.Contains(t, logs.String(), "stdin closed with 3 messages undelivered; daemon unreachable")
	assert.NotContains(t, logs.String(), "s3")
}
