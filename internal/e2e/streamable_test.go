//go:build e2e

package e2e_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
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
	p := beginStream(t, cmd)
	require.Equal(t, negotiated, p.read(t))
	p.send(t, initialized)
	return p
}

func beginStream(t *testing.T, cmd *exec.Cmd) *streamProcess {
	t.Helper()
	in, err := cmd.StdinPipe()
	require.NoError(t, err)
	out, err := cmd.StdoutPipe()
	require.NoError(t, err)
	p := &streamProcess{cmd: cmd, in: in, out: bufio.NewScanner(out)}
	cmd.Stderr = &p.stderr
	require.NoError(t, cmd.Start())
	p.send(t, initialize)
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
	forwarded := make(chan struct{})
	deleted := make(chan string, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/mcp", r.URL.Path)
		assert.Empty(t, r.Header.Get("Authorization"))
		sid := r.Header.Get("Mcp-Session-Id")
		data, _ := io.ReadAll(r.Body)
		if string(data) == initialize {
			assert.Empty(t, sid)
			assert.Contains(t, r.Header.Get("Accept"), "application/json")
			assert.Contains(t, r.Header.Get("Accept"), "text/event-stream")
			sid = fmt.Sprint(sessions.Add(1))
			assert.Equal(t, "session_key=caller-"+sid, r.URL.RawQuery)
			w.Header().Set("Mcp-Session-Id", sid)
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, negotiated)
			return
		}
		assert.Equal(t, "2025-06-18", r.Header.Get("Mcp-Protocol-Version"))
		assert.NotEmpty(t, sid)
		assert.Equal(t, "session_key=caller-"+sid, r.URL.RawQuery)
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
				close(forwarded)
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
		u := fmt.Sprintf("%s/mcp?session_key=caller-%d", server.URL, i)
		p := startStream(t, streamCommand(t, bin, fmt.Sprintf(streamProfile, u), ""))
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
	select {
	case <-forwarded:
	case <-time.After(3 * time.Second):
		require.FailNow(t, "cancellation not forwarded")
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

func TestStreamableSaturatedControls(t *testing.T) {
	bin := binaryPath(t)
	for _, tc := range []struct {
		name, control string
	}{
		{"cancel", `{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":1}}`},
		{"reply", `{"jsonrpc":"2.0","id":1,"result":{}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var started atomic.Int32
			full := make(chan struct{})
			release := make(chan struct{})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				data, _ := io.ReadAll(r.Body)
				switch {
				case string(data) == initialize:
					w.Header().Set("Mcp-Session-Id", "busy")
					w.Header().Set("Content-Type", "application/json")
					fmt.Fprint(w, negotiated)
				case string(data) == initialized:
					w.WriteHeader(202)
				case r.Method == "GET":
					w.Header().Set("Content-Type", "text/event-stream")
					select {
					case <-full:
						fmt.Fprint(w, "data: {\"jsonrpc\":\"2.0\",\"method\":\"ping\",\"id\":1}\n\n")
						w.(http.Flusher).Flush()
						<-r.Context().Done()
					case <-r.Context().Done():
					}
				case r.Method == "DELETE":
					w.WriteHeader(204)
				case string(data) == tc.control:
					assert.Equal(t, "busy", r.Header.Get("Mcp-Session-Id"))
					close(release)
					w.WriteHeader(202)
				default:
					var msg struct{ ID int }
					assert.NoError(t, json.Unmarshal(data, &msg))
					if started.Add(1) == 64 {
						close(full)
					}
					select {
					case <-release:
						w.Header().Set("Content-Type", "application/json")
						fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%d,"result":{}}`, msg.ID)
					case <-r.Context().Done():
					}
				}
			}))
			t.Cleanup(server.Close)
			p := startStream(t, streamCommand(t, bin, fmt.Sprintf(streamProfile, server.URL+"/mcp"), ""))
			for id := 1; id <= 64; id++ {
				p.send(t, fmt.Sprintf(`{"jsonrpc":"2.0","method":"tools/call","id":%d}`, id))
			}
			require.JSONEq(t, `{"jsonrpc":"2.0","method":"ping","id":1}`, p.read(t))
			p.send(t, `{"jsonrpc":"2.0","method":"ping","id":65}`)
			require.Contains(t, p.read(t), `"error"`)
			p.send(t, tc.control)
			// The hub releases blocked calls only after receiving the control.
			require.Contains(t, p.read(t), `"result"`)
			p.send(t, `{"jsonrpc":"2.0","method":"ping","id":66}`)
			for {
				var reply struct {
					ID     int
					Result json.RawMessage
				}
				require.NoError(t, json.Unmarshal([]byte(p.read(t)), &reply))
				require.NotEmpty(t, reply.Result)
				if reply.ID == 66 {
					break
				}
			}
			require.NoError(t, p.in.Close())
			require.NoError(t, p.cmd.Wait())
		})
	}
}

func TestStreamablePolicy(t *testing.T) {
	bin := binaryPath(t)
	t.Run("private diagnostics", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, "session_key=route-canary", r.URL.RawQuery)
			http.Error(w, "route-canary", http.StatusUnauthorized)
		}))
		defer server.Close()
		cmd := streamCommand(t, bin, fmt.Sprintf(streamProfile, server.URL+"/mcp?session_key=route-canary"), "", "--health")
		cmd.Env = append(cmd.Env, "MCP_PROXY_DEBUG=1")
		out, err := cmd.CombinedOutput()
		require.Error(t, err)
		require.Contains(t, string(out), "401")
		require.NotContains(t, string(out), "route-canary")
		for _, item := range cmd.Environ() {
			if home, ok := strings.CutPrefix(item, "HOME="); ok {
				log, err := os.ReadFile(filepath.Join(home, ".punt-labs", "mcp-proxy", "logs", "mcp-proxy.log"))
				require.NoError(t, err)
				require.NotContains(t, string(log), "route-canary")
			}
		}
	})
	for _, tc := range []struct {
		name, url, auth, token, extra string
		ok                            bool
	}{
		{"IPv6", "http://[::1]:9000/mcp", "none", "", "", true},
		{"remote", "https://hub.example/mcp", "bearer", "", "", true},
		{"localhost", "http://localhost/mcp", "none", "", "", false},
		{"remote cleartext", "http://hub.example/mcp", "bearer", "", "", false},
		{"remote anonymous", "https://hub.example/mcp", "none", "", "", false},
		{"credentials", "https://user:secret@hub.example/mcp", "bearer", "", "", false},
		{"query", "http://127.0.0.1/mcp?token=secret", "none", "", "", false},
		{"ambiguous", "http://127.0.0.1/mcp?session_key=secret&session_key=other", "none", "", "", false},
		{"identity conflict", "http://127.0.0.1/mcp?session_key=secret", "none", "", "", false},
		{"fragment", "http://127.0.0.1/mcp#secret", "none", "", "", false},
		{"port", "http://127.0.0.1:65536/mcp", "none", "", "", false},
		{"ca", "http://127.0.0.1/mcp", "none", "", `ca_cert = "/tmp/ca"`, false},
		{"relative ca", "https://127.0.0.1/mcp", "none", "", `ca_cert = "ca"`, false},
		{"unexpected token", "http://127.0.0.1/mcp", "none", "secret", "", false},
		{"invalid token", "http://127.0.0.1/mcp", "bearer", "secret:bad", "", false},
		{"missing token", "http://127.0.0.1/mcp", "bearer", "", "", false},
		{"hooks", "http://127.0.0.1/mcp", "none", "", "", false},
		{"hook invocation", "http://127.0.0.1/mcp", "none", "", "", false},
		{"discovery", "http://127.0.0.1/mcp", "none", "", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			profile := strings.Replace(fmt.Sprintf(streamProfile, tc.url), `auth = "none"`, `auth = "`+tc.auth+`"`, 1) + tc.extra
			flags := []string{"--check-config"}
			switch tc.name {
			case "identity conflict":
				profile = strings.Replace(profile, `harness = "none"`, `harness = "claude"`, 1)
			case "hooks":
				profile = strings.Replace(profile, "disabled", "websocket", 1)
			case "discovery":
				profile = strings.Replace(profile, "static", "run-directory", 1)
			case "hook invocation":
				flags = []string{"--hook", "event"}
			case "unexpected token", "invalid token", "missing token":
				flags = nil
			}
			out, err := streamCommand(t, bin, profile, tc.token, flags...).CombinedOutput()
			require.NotContains(t, string(out), "secret")
			if tc.ok {
				require.NoError(t, err, string(out))
			} else {
				require.Error(t, err, string(out))
			}
		})
	}
}

func TestStreamableFailures(t *testing.T) {
	bin := binaryPath(t)
	for _, name := range []string{"expired", "changed session", "truncated", "wrong ID", "redirect", "oversize", "deadline"} {
		t.Run(name, func(t *testing.T) {
			var writes, gets, redirects atomic.Int32
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/mcp" {
					redirects.Add(1)
					return
				}
				assert.Equal(t, "Bearer private-canary", r.Header.Get("Authorization"))
				assert.Equal(t, "harness-id", r.Header.Get("X-Caller"))
				assert.Empty(t, r.URL.RawQuery)
				data, _ := io.ReadAll(r.Body)
				if string(data) == initialize {
					w.Header().Set("Content-Type", "text/event-stream")
					w.Header().Set("Mcp-Session-Id", "opaque")
					fmt.Fprintf(w, "data: %s\n\n", negotiated)
					return
				}
				assert.Equal(t, "opaque", r.Header.Get("Mcp-Session-Id"))
				switch r.Method {
				case "GET":
					w.Header().Set("Content-Type", "text/event-stream")
					if gets.Add(1) == 1 {
						return
					}
					fmt.Fprint(w, "data: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/reconnected\"}\n\n")
					w.(http.Flusher).Flush()
					<-r.Context().Done()
				case "DELETE":
					w.WriteHeader(204)
				case "POST":
					if string(data) == initialized {
						w.WriteHeader(202)
						return
					}
					writes.Add(1)
					w.Header().Set("Content-Type", "application/json")
					switch name {
					case "expired":
						w.WriteHeader(404)
					case "changed session":
						w.Header().Set("Mcp-Session-Id", "foreign")
						fmt.Fprint(w, `{"jsonrpc":"2.0","id":3,"result":{}}`)
					case "truncated":
						w.Header().Set("Content-Length", "100")
						fmt.Fprint(w, `{"jsonrpc":"2.0"`)
					case "wrong ID":
						fmt.Fprint(w, `{"jsonrpc":"2.0","id":4,"result":{}}`)
					case "redirect":
						http.Redirect(w, r, "/other", 307)
					case "oversize":
						fmt.Fprintf(w, `{"jsonrpc":"2.0","id":3,"result":%q}`, strings.Repeat("x", 1<<20))
					case "deadline":
						<-r.Context().Done()
					}
				}
			}))
			t.Cleanup(server.Close)
			ca := filepath.Join(t.TempDir(), "ca.pem")
			require.NoError(t, os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0o600))
			profile := strings.NewReplacer(`auth = "none"`, `auth = "bearer"`, `harness = "none"`, `harness = "claude"`).Replace(fmt.Sprintf(streamProfile, server.URL+"/mcp"))
			profile += fmt.Sprintf("session_header = \"X-Caller\"\nca_cert = %q\nrequest_timeout = \"1s\"\n", ca)
			p := startStream(t, streamCommand(t, bin, profile, "private-canary"))
			require.JSONEq(t, `{"jsonrpc":"2.0","method":"notifications/reconnected"}`, p.read(t))
			p.send(t, `{"jsonrpc":"2.0","id":3,"method":"tools/call"}`)
			var reply struct {
				ID    int
				Error json.RawMessage
			}
			require.NoError(t, json.Unmarshal([]byte(p.read(t)), &reply))
			require.Equal(t, 3, reply.ID)
			require.NotEmpty(t, reply.Error)
			if name == "expired" || name == "changed session" {
				require.Error(t, p.cmd.Wait())
				require.Contains(t, p.stderr.String(), "session expired")
			} else {
				require.NoError(t, p.in.Close())
				require.NoError(t, p.cmd.Wait())
			}
			assert.NotContains(t, p.stderr.String(), "private-canary")
			assert.EqualValues(t, 1, writes.Load())
			assert.Zero(t, redirects.Load())
		})
	}
}
