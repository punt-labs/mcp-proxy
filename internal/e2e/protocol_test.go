//go:build e2e

package e2e_test

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/punt-labs/mcp-proxy/internal/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestProfileInitializeAndListTools(t *testing.T) {
	d := testutil.NewMockDaemon()
	defer d.Close()
	const initialize = `{"jsonrpc":"2.0","method":"initialize","id":1,"params":{"protocolVersion":"2024-11-05","capabilities":{},"clientInfo":{"name":"sample-client","version":"1"}}}`
	const initialized = `{"jsonrpc":"2.0","method":"notifications/initialized"}`
	const list = `{"jsonrpc":"2.0","method":"tools/list","id":2}`
	const server = `{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"2024-11-05","capabilities":{"tools":{}},"serverInfo":{"name":"sample-server","version":"1"}}}`
	const tools = `{"jsonrpc":"2.0","id":2,"result":{"tools":[{"name":"echo","inputSchema":{"type":"object"}},{"name":"count","inputSchema":{"type":"object"}}]}}`
	d.Handler = func(msg []byte) []byte {
		var req struct{ Method string }
		assert.NoError(t, json.Unmarshal(msg, &req))
		switch req.Method {
		case "initialize":
			return []byte(server)
		case "tools/list":
			return []byte(tools)
		default:
			return nil
		}
	}
	cmd := profileCmd(t, d.URL(), staticWS+`harness="none"`)
	in, err := cmd.StdinPipe()
	require.NoError(t, err)
	out := &testutil.SafeBuffer{}
	cmd.Stdout = out
	require.NoError(t, cmd.Start())
	defer func() { _ = in.Close(); _ = cmd.Wait() }()
	_, err = fmt.Fprintln(in, initialize)
	require.NoError(t, err)
	require.True(t, waitForLines(out, 1, 4*time.Second))
	assert.Equal(t, server, strings.TrimSpace(out.String()))
	_, err = fmt.Fprintln(in, initialized+"\n"+list)
	require.NoError(t, err)
	require.True(t, waitForLines(out, 2, 4*time.Second))
	assert.Equal(t, server+"\n"+tools+"\n", out.String())
	assert.Equal(t, [][]byte{[]byte(initialize), []byte(initialized), []byte(list)}, d.Received())
}
