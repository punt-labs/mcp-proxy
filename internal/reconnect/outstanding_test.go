package reconnect

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type secondWriteError struct {
	*feedConn
	reply bool
}

func (c *secondWriteError) Write(ctx context.Context, typ websocket.MessageType, data []byte) error {
	if err := c.feedConn.Write(ctx, typ, data); err != nil {
		return err
	}
	if len(c.messages()) == 1 {
		return nil
	}
	if c.reply {
		c.in <- []byte(`{"id":2,"result":{}}`)
		synctest.Wait() // The reader forwarded a reply before Write failed.
	}
	return errors.New("socket write failed")
}

func TestRunConnection_WriteErrorAnswersEachOutstandingOnce(t *testing.T) {
	for _, tc := range []struct {
		name       string
		reply      bool
		wantErrors int
	}{
		{"both uncertain", false, 2},
		{"reply raced write failure", true, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c := &secondWriteError{feedConn: newFeedConn(), reply: tc.reply}
				var out bytes.Buffer
				lines := make(chan stamped, 2)
				lines <- stamped{data: []byte(`{"id":1,"method":"tools/call"}`)}
				lines <- stamped{data: []byte(`{"id":2,"method":"tools/call"}`)}
				err := runOne(c, lines, make(chan struct{}), &out, Config{})
				require.ErrorContains(t, err, "socket write failed")
				assert.Equal(t, 1, strings.Count(out.String(), `"id":1,"error"`))
				assert.Equal(t, 1, strings.Count(out.String(), `"id":2`))
				assert.Equal(t, tc.wantErrors, strings.Count(out.String(), "delivery uncertain"))
				assert.Equal(t, tc.reply, strings.Contains(out.String(), `"id":2,"result"`))
			})
		})
	}
}

func TestRunConnection_ShutdownDoesNotAnswerOutstanding(t *testing.T) {
	for _, shutdown := range []string{"cancel", "stdin EOF"} {
		t.Run(shutdown, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				c := newFeedConn()
				var out bytes.Buffer
				lines := make(chan stamped, 1)
				lines <- stamped{data: []byte(`{"id":1,"method":"tools/call"}`)}
				done := make(chan error, 1)
				go func() {
					done <- runConnection(ctx, c, lines, make(chan error), make(chan struct{}), &out, newHeld(&out), Config{}, discardLogger(), &handshake{}, false)
				}()
				synctest.Wait()
				require.Len(t, c.messages(), 1)
				if shutdown == "cancel" {
					cancel()
					assert.ErrorIs(t, <-done, context.Canceled)
				} else {
					close(lines)
					var closed *stdinClosedError
					assert.ErrorAs(t, <-done, &closed)
				}
				assert.Empty(t, out.String())
			})
		})
	}
}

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
