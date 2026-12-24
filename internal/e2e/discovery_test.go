//go:build e2e

package e2e_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/punt-labs/mcp-proxy/internal/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const localProfile = `discovery="run-directory"
run_directory=".sample/state"
token_file="secret"
port_file="listener"
auth="challenge-response"
proof_namespace="orchard"
challenge_path="/start"
bind_path="/finish"
health_path="/ready"
hooks="disabled"
`

func TestDiscoveryAuthorizationDeniedStopsReconnect(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	defer srv.Close()
	cmd := profileCmd(t, "/mcp", localProfile+mapped)
	dir := filepath.Join(cmd.Dir, ".sample/state")
	require.NoError(t, os.MkdirAll(dir, 0o700))
	u, err := url.Parse(srv.URL)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "listener"), []byte(u.Port()), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "secret"), []byte(fixtureToken), 0o600))
	input, err := cmd.StdinPipe()
	require.NoError(t, err)
	defer input.Close()
	timer := time.AfterFunc(2*time.Second, func() { _ = input.Close() })
	defer timer.Stop()
	out, err := cmd.CombinedOutput()
	require.Error(t, err)
	assert.Contains(t, string(out), "403")
}

func TestProfileDiscovery(t *testing.T) {
	d := testutil.NewMockDaemon()
	defer d.Close()
	var mu sync.Mutex
	var client, daemon, ticket string
	var count int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		var fields map[string]string
		switch r.URL.Path {
		case "/start":
			assert.NoError(t, json.NewDecoder(r.Body).Decode(&fields))
			client = fields["client_nonce"]
			count++
			daemon = fmt.Sprintf("%032x", count)
			_, _ = fmt.Fprintf(w, `{"daemon_nonce":%q,"mac":%q}`, daemon, testMAC("orchard-daemon-v1"+r.Host+":"+client+daemon))
		case "/finish":
			assert.NoError(t, json.NewDecoder(r.Body).Decode(&fields))
			assert.Equal(t, testMAC("orchard-client-v1"+daemon+client), fields["mac"])
			ticket = fmt.Sprintf("single_%d", count)
			_, _ = fmt.Fprintf(w, `{"binding":%q}`, ticket)
		case "/ready":
			assert.Empty(t, r.Header.Get("Authorization"))
			w.WriteHeader(200)
		case "/mcp":
			assert.NotEmpty(t, ticket)
			assert.Equal(t, "Bearer "+ticket, r.Header.Get("Authorization"))
			ticket = ""
			mu.Unlock()
			defer mu.Lock()
			d.Server.Config.Handler.ServeHTTP(w, r)
		default:
			assert.Fail(t, "unexpected discovery route", "%s", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()
	for _, tc := range []string{"health", "missing", "malformed", "permissions", "wrong-peer", "redirected-file", "reconnect"} {
		t.Run(tc, func(t *testing.T) {
			var args []string
			if tc != "reconnect" {
				args = []string{"--health"}
			}
			cmd := profileCmd(t, "/mcp", localProfile+mapped, args...)
			dir := filepath.Join(cmd.Dir, ".sample/state")
			require.NoError(t, os.MkdirAll(dir, 0o700))
			u, err := url.Parse(srv.URL)
			require.NoError(t, err)
			port := u.Port()
			if tc == "malformed" {
				port = "65536"
			}
			if tc != "missing" {
				require.NoError(t, os.WriteFile(filepath.Join(dir, "listener"), []byte(port), 0o600))
			}
			key := filepath.Join(dir, "secret")
			if tc == "redirected-file" {
				require.NoError(t, os.Symlink("other", key))
				key = filepath.Join(dir, "other")
			}
			secret := fixtureToken
			if tc == "wrong-peer" {
				secret = strings.Repeat("z", 43)
			}
			require.NoError(t, os.WriteFile(key, []byte(secret), 0o600))
			if tc == "permissions" {
				require.NoError(t, os.Chmod(key, 0o644))
			}
			if tc != "reconnect" {
				out, err := cmd.CombinedOutput()
				assert.NotContains(t, string(out), fixtureToken)
				assert.NotContains(t, string(out), secret)
				if tc == "wrong-peer" {
					assert.Contains(t, string(out), "invalid daemon proof")
				}
				if tc == "health" {
					require.NoError(t, err, string(out))
					assert.Contains(t, string(out), "ok")
				} else {
					require.Error(t, err)
					assert.NotContains(t, string(out), "unknown profile field")
				}
				return
			}
			input, err := cmd.StdinPipe()
			require.NoError(t, err)
			out := &testutil.SafeBuffer{}
			cmd.Stdout = out
			require.NoError(t, cmd.Start())
			_, err = fmt.Fprintln(input, `{"jsonrpc":"2.0","id":1,"method":"ping"}`)
			require.NoError(t, err)
			require.True(t, waitForLines(out, 1, 4*time.Second))
			first := d.AuthHeader()
			d.CloseConn()
			require.Eventually(t, func() bool { return d.ConnCount() >= 2 }, 4*time.Second, 20*time.Millisecond)
			assert.NotEqual(t, first, d.AuthHeader())
			assert.True(t, strings.HasPrefix(d.AuthHeader(), "Bearer single_"))
			assert.Equal(t, "alpha", d.Header("X-Example-Session"))
			assert.Empty(t, d.Header("X-Example-Run"))
			require.NoError(t, input.Close())
			require.NoError(t, cmd.Wait())
		})
	}
}
