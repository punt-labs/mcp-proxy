package reconnect

import (
	"context"
	"io"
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
