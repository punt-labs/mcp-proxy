package reconnect

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestOutstandingEquivalentIDs(t *testing.T) {
	for _, pair := range [][2]string{{"1", "1.0"}, {"1e3", "1000"}, {"-0", "0"}, {`"a"`, `"\u0061"`}, {"9007199254740993", "9007199254740993.0"}} {
		var requests outstanding
		requests.add(json.RawMessage(pair[0]))
		requests.answered(json.RawMessage(pair[1]))
		assert.Empty(t, requests.ids, "%v", pair)
	}
	assert.NotEqual(t, requestKey([]byte("9007199254740993")), requestKey([]byte("9007199254740992")))
	assert.NotEqual(t, requestKey([]byte(`"1"`)), requestKey([]byte("1")))
}

func TestOutstandingBounded(t *testing.T) {
	var requests outstanding
	for i := range 4097 {
		requests.add(fmt.Appendf(nil, "%d", i))
	}
	assert.LessOrEqual(t, len(requests.ids), 4096)
	requests.answered([]byte("1.0"))
	assert.True(t, requests.add([]byte("4097")))
	var large outstanding
	for i := range 6 {
		large.add(fmt.Appendf(nil, `"%d%s"`, i, bytes.Repeat([]byte("x"), 900000)))
	}
	assert.LessOrEqual(t, len(large.ids), 4)
}

func TestRunConnection_RefusesExcessCallWithoutDisconnecting(t *testing.T) {
	c := newFeedConn()
	var stdout bytes.Buffer
	lines := make(chan stamped, maxOutstanding+2)
	for i := range maxOutstanding + 1 {
		lines <- stamped{data: fmt.Appendf(nil, `{"method":"tools/call","id":%d}`, i)}
	}
	const notification = `{"method":"notifications/test"}`
	lines <- stamped{data: []byte(notification)}
	close(lines)
	err := runOne(c, lines, make(chan struct{}), &stdout, Config{})
	var closed *stdinClosedError
	require.ErrorAs(t, err, &closed)
	sent := c.messages()
	require.Len(t, sent, maxOutstanding+1)
	assert.Equal(t, notification, sent[maxOutstanding])
	assert.Equal(t, 1, strings.Count(stdout.String(), "request not sent"))
	assert.Contains(t, stdout.String(), `"id":4096,"error"`)
}
