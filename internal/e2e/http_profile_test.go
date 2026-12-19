//go:build e2e

package e2e_test

import (
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestHookWithCustomCAUsesHTTPSProxy(t *testing.T) {
	var connected atomic.Bool
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodConnect, r.Method)
		assert.Equal(t, "endpoint.invalid:443", r.Host)
		assert.Empty(t, r.Header.Get("Authorization"))
		connected.Store(true)
		w.WriteHeader(http.StatusForbidden)
	}))
	defer proxy.Close()
	ca := httptest.NewTLSServer(http.NotFoundHandler())
	defer ca.Close()
	path := filepath.Join(t.TempDir(), "authority.pem")
	require.NoError(t, os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ca.Certificate().Raw}), 0o600))
	cmd := profileCmd(t, "wss://endpoint.invalid/mcp", fmt.Sprintf(`discovery="static"
auth="bearer"
harness="none"
hooks="http"
hook_path="/events/{event}"
ca_cert=%q`, path), "--hook", "Guard")
	cmd.Env = append(cmd.Env, "MCP_PROXY_TOKEN=fixture", "HTTPS_PROXY="+proxy.URL, "NO_PROXY=", "no_proxy=")
	cmd.Stdin = strings.NewReader(`{}`)
	out, err := cmd.Output()
	require.Error(t, err)
	assert.Empty(t, out)
	assert.True(t, connected.Load(), "expected a CONNECT through the configured proxy")
}

func TestLegacyLongHook(t *testing.T) {
	name := strings.Repeat("a", 129)
	srv := biffServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/hooks/"+name, r.URL.Path)
		_, _ = io.WriteString(w, "delivered")
	}))
	defer srv.Close()
	cmd := biffCommand(t, binaryPath(t), srv.URL, "sample", "--hook", name)
	cmd.Stdin = strings.NewReader(`{}`)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, string(out))
	assert.Equal(t, "delivered", string(out))
}

func TestHTTPProfile(t *testing.T) {
	for _, tc := range []struct {
		name        string
		code        int
		async, fail bool
	}{
		{"sync", 200, false, false}, {"async", 202, true, false}, {"wrong sync status", 202, false, true}, {"wrong async status", 200, true, true}, {"denied", 403, false, true}, {"redirect", 307, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const body = " { \"session_id\": \"alpha\", \"agent_id\": \"child\" }\n"
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "POST", r.Method)
				assert.Equal(t, "/events/PreToolUse", r.RequestURI)
				assert.Equal(t, "alpha", r.Header.Get("X-Example-Session"))
				assert.Equal(t, "321", r.Header.Get("X-Example-Run"))
				assert.Equal(t, "Bearer fixture", r.Header.Get("Authorization"))
				assert.NotEmpty(t, r.Header.Get("X-Request-ID"))
				b, err := io.ReadAll(r.Body)
				assert.NoError(t, err)
				assert.Equal(t, body, string(b))
				w.Header().Set("Location", "/unexpected")
				w.WriteHeader(tc.code)
				_, _ = io.WriteString(w, "reply\n")
			}))
			defer srv.Close()
			args := []string{"--hook", "PreToolUse"}
			if tc.async {
				args = append(args, "--async")
			}
			cmd := profileCmd(t, "ws"+strings.TrimPrefix(srv.URL, "http")+"/mcp", `discovery="static"
auth="bearer"
hooks="http"
hook_path="/events/{event}"
`+mapped, args...)
			cmd.Env = append(cmd.Env, "MCP_PROXY_TOKEN=fixture")
			cmd.Stdin = strings.NewReader(body)
			out, err := cmd.Output()
			if tc.fail {
				require.Error(t, err)
				assert.Empty(t, out)
				return
			}
			require.NoError(t, err)
			if tc.async {
				assert.Empty(t, out)
			} else {
				assert.Equal(t, "reply\n", string(out))
			}
		})
	}
}

func TestHTTPHookPolicy(t *testing.T) {
	for _, tc := range []struct {
		mode, event string
		async, ok   bool
	}{
		{"wait", "Guard", true, false}, {"async", "Notify", false, true}, {"wait", "../escape", false, false}, {"invalid", "Guard", false, false},
	} {
		t.Run(tc.mode+tc.event, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.True(t, tc.ok)
				assert.Equal(t, "/events/Notify", r.RequestURI)
				assert.Empty(t, r.Header.Get("Authorization"))
				w.WriteHeader(202)
			}))
			defer srv.Close()
			args := []string{"--hook", tc.event}
			if tc.async {
				args = append(args, "--async")
			}
			cmd := profileCmd(t, "ws"+strings.TrimPrefix(srv.URL, "http")+"/mcp", `discovery="static"
auth="none"
harness="none"
hooks="http"
hook_path="/events/{event}"
hook_mode="`+tc.mode+`"`, args...)
			cmd.Stdin = strings.NewReader(`{}`)
			out, err := cmd.Output()
			assert.Empty(t, out)
			if tc.ok {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
		})
	}
}

func TestHTTPHookUnavailable(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	srv.Close()
	cmd := profileCmd(t, "ws"+strings.TrimPrefix(srv.URL, "http")+"/mcp", `discovery="static"
auth="none"
harness="none"
hooks="http"
hook_path="/events/{event}"
hook_mode="wait"`, "--hook", "Guard")
	cmd.Stdin = strings.NewReader(`{"sensitive":"private-canary"}`)
	out, err := cmd.CombinedOutput()
	require.Error(t, err)
	assert.Contains(t, string(out), "posting hook")
	assert.NotContains(t, string(out), "private-canary")
}

func TestHTTPHookPrivateListener(t *testing.T) {
	const body = `{"session_id":"alpha","agent_id":"child"}`
	srv := biffServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/events/Guard", r.RequestURI)
		assert.Equal(t, "alpha", r.Header.Get("X-Example-Session"))
		assert.Equal(t, "321", r.Header.Get("X-Example-Run"))
		data, err := io.ReadAll(r.Body)
		assert.NoError(t, err)
		assert.Equal(t, body, string(data))
		_, _ = io.WriteString(w, "allowed")
	}))
	defer srv.Close()
	spec := strings.NewReplacer("orchard", "biffd", "/start", "/auth/challenge", "/finish", "/auth/bind", `hooks="disabled"`, `hooks="http"
hook_path="/events/{event}"`).Replace(localProfile)
	cmd := profileCmd(t, "/mcp", spec+mapped, "--hook", "Guard")
	dir := filepath.Join(cmd.Dir, ".sample/state")
	require.NoError(t, os.MkdirAll(dir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "secret"), []byte(biffToken), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "listener"), []byte(strings.TrimPrefix(srv.URL, "http://127.0.0.1:")), 0o600))
	cmd.Stdin = strings.NewReader(body)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, string(out))
	assert.Equal(t, "allowed", string(out))
}
