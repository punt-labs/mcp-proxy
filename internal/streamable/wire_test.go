package streamable

import (
	"bytes"
	"encoding/json"
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWriteLinePreservesWhitespace(t *testing.T) {
	var out bytes.Buffer
	const data = "  {\r\n\t\"jsonrpc\":  \"2.0\",\r \"id\":1,\n  \"result\":\"a\\r\\nb\" }  \n"
	require.NoError(t, writeLine(&out, []byte(data)))
	assert.Equal(t, "  {\t\"jsonrpc\":  \"2.0\", \"id\":1,  \"result\":\"a\\r\\nb\" }  \n", out.String())
}

func TestPostStream(t *testing.T) {
	const progress = `{"jsonrpc":"2.0", "method":"notifications/progress"}`
	const request = `{"jsonrpc":"2.0","method":"ping","id":7}`
	const reply = `{"jsonrpc":"2.0", "id":"7", "result":{"n":9007199254740993}}`
	stream := ": comment\n\nid: 1\ndata: \n\ndata: " + progress + "\n\ndata: " + request + "\n\ndata: " + reply + "\n\n"
	var stdout bytes.Buffer
	got, err := readEvents(strings.NewReader(stream), json.RawMessage(`"\u0037"`), func(data []byte) error {
		return writeLine(&stdout, data)
	})
	require.NoError(t, err)
	assert.Equal(t, progress+"\n"+request+"\n", stdout.String())
	assert.Equal(t, reply, string(got))
}

func TestInvalidEvent(t *testing.T) {
	for _, tc := range []struct {
		name, stream string
		want         error
	}{
		{"wrong ID type", "data: {\"jsonrpc\":\"2.0\",\"id\":7,\"result\":{}}\n\n", errFrame},
		{"partial", "data: {\n", io.ErrUnexpectedEOF},
		{"malformed", "data: {\n\n", errFrame},
		{"oversize line", "data: " + strings.Repeat("x", maxMessage+10), errFrame},
		{"oversize event", strings.Repeat("data: "+strings.Repeat("x", maxMessage/2)+"\n", 2) + "\n", errFrame},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := readEvents(strings.NewReader(tc.stream), json.RawMessage(`"7"`), func([]byte) error {
				assert.Fail(t, "unexpected event")
				return nil
			})
			require.ErrorIs(t, err, tc.want)
		})
	}
}
