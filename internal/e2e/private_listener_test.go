//go:build e2e

package e2e_test

import (
	"bytes"

	"crypto/hmac"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/punt-labs/mcp-proxy/internal/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const fixtureToken = "0123456789012345678901234567890123456789_-A"

func testMAC(message string) string {
	h := hmac.New(sha256.New, []byte(fixtureToken))
	_, _ = io.WriteString(h, message)
	return fmt.Sprintf("%x", h.Sum(nil))
}

// Require a new mutual proof and single-use binding on every request.
func proofServer(t *testing.T, next http.Handler) *httptest.Server {
	t.Helper()
	var mu sync.Mutex
	var client, daemon, binding string
	var count int
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		dump, err := httputil.DumpRequest(r, true)
		assert.NoError(t, err)
		assert.NotContains(t, string(dump), fixtureToken)
		mu.Lock()
		if r.URL.Path != "/start" && r.URL.Path != "/finish" {
			assert.NotEmpty(t, binding)
			assert.Equal(t, "Bearer "+binding, r.Header.Get("Authorization"))
			binding = ""
			mu.Unlock()
			next.ServeHTTP(w, r)
			return
		}
		defer mu.Unlock()
		assert.Equal(t, "POST", r.Method)
		assert.Equal(t, "application/json", r.Header.Get("Content-Type"))
		assert.Empty(t, r.Header.Get("Authorization"))
		var fields map[string]string
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&fields))
		switch r.RequestURI {
		case "/start":
			assert.Len(t, fields, 1)
			assert.NotEqual(t, client, fields["client_nonce"])
			client = fields["client_nonce"]
			assert.Regexp(t, `^[a-f0-9]{32}$`, client)
			count++
			daemon = fmt.Sprintf("%032x", count)
			_, _ = fmt.Fprintf(w, `{"daemon_nonce":%q,"mac":%q}`, daemon, testMAC("orchard-daemon-v1"+r.Host+":"+client+daemon))
		case "/finish":
			assert.NotEmpty(t, daemon)
			assert.Equal(t, map[string]string{"daemon_nonce": daemon, "mac": testMAC("orchard-client-v1" + daemon + client)}, fields)
			daemon = ""
			binding = fmt.Sprintf("binding_%d", count)
			_, _ = fmt.Fprintf(w, `{"binding":%q}`, binding)
		default:
			assert.Fail(t, "unexpected auth request")
		}
	}))
}

func localCommand(t *testing.T, endpoint, session string, args ...string) *exec.Cmd {
	t.Helper()
	spec := strings.Replace(localProfile, `hooks="disabled"`, `hooks="http"
hook_path="/events/{event}"`, 1)
	cmd := profileCmd(t, "/mcp", spec+mapped, args...)
	dir := filepath.Join(cmd.Dir, ".sample/state")
	require.NoError(t, os.MkdirAll(dir, 0o700))
	u, err := url.Parse(endpoint)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "listener"), []byte(u.Port()+"\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "secret"), []byte(fixtureToken), 0o600))
	cmd.Env = declare(cmd.Env, session, "1234")
	return cmd
}

func TestPrivateListener(t *testing.T) {

	for _, tc := range []struct {
		name, session, pid string
		status             int
		spoof              bool
		want               string
	}{
		{"outside Claude", "", "", 200, false, ""},
		{"inside Claude", "active", "1234", 200, false, ""},
		{"spoofed healthy endpoint", "", "", 200, true, "invalid daemon proof"},
		{"unhealthy", "", "", 503, false, "HTTP status 503"},
		{"redirect", "", "", 307, false, "HTTP status 307"},
	} {
		t.Run("health/"+tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var requests []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				requests = append(requests, r.Method+" "+r.RequestURI)
				dump, err := httputil.DumpRequest(r, true)
				assert.NoError(t, err)
				assert.NotContains(t, string(dump), fixtureToken)
				for _, name := range []string{"Authorization", "Upgrade", "X-Example-Session", "X-Example-Run", "X-Example-Cwd"} {
					assert.Empty(t, r.Header.Values(name), name)
				}
				switch r.RequestURI {
				case "/start":
					var fields map[string]string
					assert.NoError(t, json.NewDecoder(r.Body).Decode(&fields))
					daemon := strings.Repeat("a", 32)
					mac := testMAC("orchard-daemon-v1" + r.Host + ":" + fields["client_nonce"] + daemon)
					if tc.spoof {
						// A genuine daemon proof from a different listener must fail.
						mac = testMAC("orchard-daemon-v1127.0.0.1:1:" + fields["client_nonce"] + daemon)
					}
					_, _ = fmt.Fprintf(w, `{"daemon_nonce":%q,"mac":%q}`, daemon, mac)
				case "/ready":
					w.Header().Set("Location", "/unexpected")
					w.WriteHeader(tc.status)
					_, _ = io.WriteString(w, `{"status":"ok"}`)
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()
			cmd := localCommand(t, srv.URL, tc.session, "--health")
			cmd.Env = declare(cmd.Env, tc.session, tc.pid)
			out, err := cmd.CombinedOutput()
			mu.Lock()
			defer mu.Unlock()
			want := []string{"POST /start"}
			if !tc.spoof {
				want = append(want, "GET /ready")
			}
			assert.Equal(t, want, requests)
			assert.NotContains(t, string(out), fixtureToken)
			if tc.want == "" {
				require.NoError(t, err, string(out))
				assert.Equal(t, "mcp-proxy: ok\n", string(out))
			} else {
				require.Error(t, err)
				assert.Contains(t, string(out), tc.want)
			}
		})
	}
	t.Run("missing session", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { assert.Fail(t, "contacted daemon without a session") }))
		defer srv.Close()
		out, err := localCommand(t, srv.URL, "").CombinedOutput()
		require.Error(t, err)
		assert.Contains(t, string(out), "missing or invalid declared session")
	})
	t.Run("auth redirect", func(t *testing.T) {
		target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { assert.Fail(t, "followed auth redirect") }))
		defer target.Close()
		srv := httptest.NewServer(http.RedirectHandler(target.URL, http.StatusTemporaryRedirect))
		defer srv.Close()
		out, err := localCommand(t, srv.URL, "", "--health").CombinedOutput()
		require.Error(t, err)
		assert.Contains(t, string(out), "challenging daemon: auth request: HTTP status 307")
	})
	t.Run("auth deadline", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			<-r.Context().Done()
		}))
		defer srv.Close()
		out, err := localCommand(t, srv.URL, "", "--health").CombinedOutput()
		require.Error(t, err)
		assert.Contains(t, string(out), "context deadline exceeded")
	})
	for _, args := range [][]string{{"--health"}, {"--hook", "Stop"}} {
		t.Run("impostor"+args[0], func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				dump, err := httputil.DumpRequest(r, true)
				assert.NoError(t, err)
				assert.NotContains(t, string(dump), fixtureToken)
				assert.Empty(t, r.Header.Get("Authorization"))
				assert.Empty(t, r.Header.Get("X-Example-Session"))
				assert.Equal(t, "/start", r.RequestURI)
				_, _ = fmt.Fprintf(w, `{"daemon_nonce":%q,"mac":%q}`, strings.Repeat("a", 32), strings.Repeat("0", 64))
			}))
			defer srv.Close()
			cmd := localCommand(t, srv.URL, "private-session", args...)
			cmd.Stdin = strings.NewReader("{}")
			out, err := cmd.CombinedOutput()
			require.Error(t, err)
			assert.Contains(t, string(out), "invalid daemon proof")
			assert.NotContains(t, string(out), fixtureToken)
		})
	}
	for _, pid := range []string{"1234", ""} {
		t.Run("bridge/pid-"+pid, func(t *testing.T) {
			d := testutil.NewMockDaemon()
			defer d.Close()
			srv := proofServer(t, d.Server.Config.Handler)
			defer srv.Close()
			cmd := localCommand(t, srv.URL, "bridge-id")
			cmd.Env = declare(cmd.Env, "bridge-id", pid)
			stdin, err := cmd.StdinPipe()
			require.NoError(t, err)
			stdout := &testutil.SafeBuffer{}
			cmd.Stdout = stdout
			require.NoError(t, cmd.Start())
			_, err = fmt.Fprintln(stdin, `{"jsonrpc":"2.0","method":"ping","id":1}`)
			require.NoError(t, err)
			require.True(t, waitForLines(stdout, 1, 2*time.Second))
			assert.Equal(t, "Bearer binding_1", d.AuthHeader())
			assert.Equal(t, "bridge-id", d.Header("X-Example-Session"))
			assert.Empty(t, d.Header("X-Example-Run"))
			d.CloseConn()
			require.Eventually(t, func() bool { return d.AuthHeader() == "Bearer binding_2" }, 2*time.Second, 10*time.Millisecond)
			require.NoError(t, stdin.Close())
			require.NoError(t, cmd.Wait())
			assert.Equal(t, "bridge-id", d.Header("X-Example-Session"))
			assert.Empty(t, d.Header("X-Example-Run"))
			assert.Equal(t, cmd.Dir, d.Header("X-Example-Cwd"))
			assert.NotEmpty(t, d.Header("X-Request-ID"))
			require.Len(t, d.Queries(), 2)
			assert.Empty(t, d.Queries()[0])
		})
	}
	for _, tc := range []struct{ name, env, want, pid string }{
		{"fallback", "", "payload-id", "1234"},
		{"matching", "payload-id", "payload-id", "1234"},
		{"hook without PID", "payload-id", "payload-id", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const payload = " { \"session_id\": \"payload-id\" }\n"
			srv := proofServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "POST", r.Method)
				assert.Equal(t, "/events/SessionStart", r.RequestURI)
				assert.Equal(t, "CLAUDE_CODE_USE_VERTEX", r.Header.Get("X-Example-Flags"))
				assert.Equal(t, "/tmp/sample-dev", r.Header.Get("X-Example-Root"))
				assert.Equal(t, "application/json", r.Header.Get("Content-Type"))
				assert.Equal(t, "Bearer binding_1", r.Header.Get("Authorization"))
				assert.Equal(t, tc.want, r.Header.Get("X-Example-Session"))
				assert.Equal(t, tc.pid, r.Header.Get("X-Example-Run"))
				assert.NotEmpty(t, r.Header.Get("X-Request-ID"))
				body, err := io.ReadAll(r.Body)
				assert.NoError(t, err)
				assert.Equal(t, payload, string(body))
				_, _ = io.WriteString(w, "hello "+r.Header.Get("X-Example-Cwd"))
			}))
			defer srv.Close()
			cmd := localCommand(t, srv.URL, tc.env, "--hook", "SessionStart")
			cmd.Env = append(cmd.Env, "CLAUDE_CODE_USE_VERTEX=yes", "CLAUDE_PLUGIN_ROOT=/tmp/sample-dev")
			cmd.Env = declare(cmd.Env, tc.env, tc.pid)
			cmd.Stdin = strings.NewReader(payload)
			var stderr bytes.Buffer
			cmd.Stderr = &stderr
			out, err := cmd.Output()
			require.NoError(t, err, stderr.String())
			assert.Equal(t, "hello "+cmd.Dir, string(out))
		})
	}
	for _, body := range []string{`{"session_id":"bad\nheader"}`, `{"session_id":"other"}`} {
		t.Run("invalid hook identity", func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { assert.Fail(t, "contacted listener with invalid session") }))
			defer srv.Close()
			cmd := localCommand(t, srv.URL, "active", "--hook", "Stop")
			cmd.Stdin = strings.NewReader(body)
			out, err := cmd.CombinedOutput()
			require.Error(t, err)
			assert.Contains(t, string(out), "conflicting or invalid hook session")
		})
	}
	t.Run("async", func(t *testing.T) {
		srv := proofServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, "/events/SessionEnd", r.RequestURI)
			assert.Equal(t, "async-id", r.Header.Get("X-Example-Session"))
			w.WriteHeader(http.StatusAccepted)
			_, _ = io.WriteString(w, "discard this")
		}))
		defer srv.Close()
		cmd := localCommand(t, srv.URL, "", "--hook", "--async", "SessionEnd")
		cmd.Stdin = strings.NewReader(`{"session_id":"async-id"}`)
		out, err := cmd.Output()
		require.NoError(t, err)
		assert.Empty(t, out)
	})
	t.Run("redirect", func(t *testing.T) {
		target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { assert.Fail(t, "followed redirect") }))
		defer target.Close()
		srv := proofServer(t, http.RedirectHandler(target.URL, 307))
		defer srv.Close()
		cmd := localCommand(t, srv.URL, "active", "--hook", "Stop")
		cmd.Stdin = strings.NewReader("{}")
		out, err := cmd.CombinedOutput()
		require.Error(t, err)
		assert.Contains(t, string(out), "307")
	})
	for _, tc := range []struct {
		name, file, content, reason string
		mode                        os.FileMode
	}{
		{"port injection", "listener", "80@attacker.invalid", "invalid port", 0o600},
		{"invalid token", "secret", "too-short", "invalid token", 0o600},
		{"public token", "secret", fixtureToken, "insecure", 0o644},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := localCommand(t, "ws://127.0.0.1:9000", "", "--health")
			file := filepath.Join(cmd.Dir, ".sample/state", tc.file)
			require.NoError(t, os.WriteFile(file, []byte(tc.content), tc.mode))
			require.NoError(t, os.Chmod(file, tc.mode))
			out, err := cmd.CombinedOutput()
			require.Error(t, err)
			assert.Contains(t, string(out), tc.reason)
			assert.NotContains(t, string(out), tc.content)
		})
	}
}
