//go:build e2e

package e2e_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const streamProfile = `[bridge]
version = 1
discovery = "static"
transport = "streamable-http"
hooks = "disabled"
auth = "none"
harness = "none"
url = %q
`

const (
	initialize  = `{"jsonrpc":"2.0","id":"hi","method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"test","version":"1"}}}`
	negotiated  = `{"jsonrpc":"2.0","id":"hi","result":{"protocolVersion":"2025-06-18","capabilities":{},"serverInfo":{"name":"hub","version":"1"}}}`
	initialized = `{"jsonrpc":"2.0","method":"notifications/initialized"}`
)

func streamCommand(t *testing.T, bin, profile, token string, flags ...string) *exec.Cmd {
	t.Helper()
	home := t.TempDir()
	dir := filepath.Join(home, ".punt-labs", "mcp-proxy")
	require.NoError(t, os.MkdirAll(dir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "bridge.toml"), []byte(profile), 0o600))
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, bin, append([]string{"--config", "bridge", "--profile-version", "1"}, flags...)...)
	cmd.Env = append(runtimeEnv(home), "MCP_PROXY_TOKEN="+token, "CLAUDE_CODE_SESSION_ID=harness-id")
	return cmd
}

type streamProcess struct {
	cmd    *exec.Cmd
	in     io.WriteCloser
	out    *bufio.Scanner
	stderr bytes.Buffer
}

func startStream(t *testing.T, cmd *exec.Cmd) *streamProcess {
	t.Helper()
	in, err := cmd.StdinPipe()
	require.NoError(t, err)
	out, err := cmd.StdoutPipe()
	require.NoError(t, err)
	p := &streamProcess{cmd: cmd, in: in, out: bufio.NewScanner(out)}
	cmd.Stderr = &p.stderr
	require.NoError(t, cmd.Start())
	p.send(t, initialize)
	require.Equal(t, negotiated, p.read(t))
	p.send(t, initialized)
	return p
}

func (p *streamProcess) send(t *testing.T, line string) {
	t.Helper()
	_, err := fmt.Fprintln(p.in, line)
	require.NoError(t, err)
}

func (p *streamProcess) read(t *testing.T) string {
	t.Helper()
	if !p.out.Scan() {
		err := p.cmd.Wait()
		require.FailNow(t, "unexpected EOF", "%v: %s", err, p.stderr.String())
	}
	return p.out.Text()
}

func TestStreamableSessions(t *testing.T) {
	bin := binaryPath(t)
	var sessions atomic.Int32
	blocked := make(chan struct{})
	canceled := make(chan struct{})
	deleted := make(chan string, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/mcp", r.URL.RequestURI())
		assert.Empty(t, r.Header.Get("Authorization"))
		sid := r.Header.Get("Mcp-Session-Id")
		data, _ := io.ReadAll(r.Body)
		if string(data) == initialize {
			assert.Empty(t, sid)
			assert.Contains(t, r.Header.Get("Accept"), "application/json")
			assert.Contains(t, r.Header.Get("Accept"), "text/event-stream")
			w.Header().Set("Mcp-Session-Id", fmt.Sprint(sessions.Add(1)))
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, negotiated)
			return
		}
		assert.Equal(t, "2025-06-18", r.Header.Get("Mcp-Protocol-Version"))
		assert.NotEmpty(t, sid)
		switch r.Method {
		case "GET":
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprintf(w, ": ready\n\ndata: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/ready/%s\"}\n\n", sid)
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		case "DELETE":
			deleted <- sid
			w.WriteHeader(204)
		case "POST":
			var msg struct {
				Method string
				ID     int
			}
			assert.NoError(t, json.Unmarshal(data, &msg))
			switch msg.Method {
			case "notifications/initialized":
				w.WriteHeader(202)
			case "notifications/cancelled":
				assert.Equal(t, "1", sid)
				w.WriteHeader(202)
			case "tools/call":
				assert.Equal(t, "1", sid)
				close(blocked)
				<-r.Context().Done()
				close(canceled)
			case "ping":
				w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
				fmt.Fprintf(w, "event: message\r\ndata: {\"jsonrpc\":\"2.0\",\r\ndata: \"id\":%d,\"result\":{\"session\":%q}}\r\n\r\n", msg.ID, sid)
				w.(http.Flusher).Flush()
				<-r.Context().Done()
			default:
				assert.Fail(t, "unexpected POST")
			}
		}
	}))
	t.Cleanup(server.Close)
	var clients []*streamProcess
	for i := 1; i <= 2; i++ {
		p := startStream(t, streamCommand(t, bin, fmt.Sprintf(streamProfile, server.URL+"/mcp"), ""))
		require.JSONEq(t, fmt.Sprintf(`{"jsonrpc":"2.0","method":"notifications/ready/%d"}`, i), p.read(t))
		clients = append(clients, p)
	}
	clients[0].send(t, `{"jsonrpc":"2.0","id":1,"method":"tools/call"}`)
	select {
	case <-blocked:
	case <-time.After(3 * time.Second):
		require.FailNow(t, "call never arrived")
	}
	for i, p := range clients {
		p.send(t, `{"jsonrpc":"2.0","id":2,"method":"ping"}`)
		require.JSONEq(t, fmt.Sprintf(`{"jsonrpc":"2.0","id":2,"result":{"session":"%d"}}`, i+1), p.read(t))
	}
	clients[0].send(t, `{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":1}}`)
	select {
	case <-canceled:
	case <-time.After(3 * time.Second):
		require.FailNow(t, "call not canceled")
	}
	for i, p := range clients {
		require.NoError(t, p.in.Close())
		require.NoError(t, p.cmd.Wait(), p.stderr.String())
		select {
		case id := <-deleted:
			require.Equal(t, fmt.Sprint(i+1), id)
		default:
			require.FailNow(t, "missing DELETE")
		}
	}
}
