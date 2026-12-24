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
	"sync/atomic"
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

func TestDiscoveryAuthorizationRecoversAfterRotation(t *testing.T) {
	for _, reason := range []string{"forbidden", "wrong-peer", "wrong-peer-pinned", "restored-grant", "rollback-after-mismatch"} {
		t.Run(reason, func(t *testing.T) { checkDiscoveryRotation(t, reason) })
	}
}

func checkDiscoveryRotation(t *testing.T, reason string) {
	t.Helper()
	d := testutil.NewMockDaemon()
	defer d.Close()
	var attempts atomic.Int32
	var first time.Time
	var mismatch time.Time
	var client string
	var mu sync.Mutex
	const nonce = "00000000000000000000000000000001"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.URL.Path {
		case "/start":
			if attempts.Add(1) == 1 {
				first = time.Now()
				if !strings.HasPrefix(reason, "wrong-peer") {
					if reason == "restored-grant" {
						w.Header().Set("Retry-After", "6")
					}
					w.WriteHeader(http.StatusForbidden)
					return
				}
			} else if reason == "restored-grant" {
				assert.GreaterOrEqual(t, time.Since(first), 6*time.Second)
			} else if reason == "rollback-after-mismatch" {
				if attempts.Load() == 2 {
					mismatch = time.Now()
				} else {
					assert.GreaterOrEqual(t, time.Since(mismatch), 5*time.Second)
				}
			}
			var fields map[string]string
			assert.NoError(t, json.NewDecoder(r.Body).Decode(&fields))
			client = fields["client_nonce"]
			_, _ = fmt.Fprintf(w, `{"daemon_nonce":%q,"mac":%q}`, nonce, testMAC("orchard-daemon-v1"+r.Host+":"+client+nonce))
		case "/finish":
			var fields map[string]string
			assert.NoError(t, json.NewDecoder(r.Body).Decode(&fields))
			assert.Equal(t, testMAC("orchard-client-v1"+nonce+client), fields["mac"])
			_, _ = fmt.Fprint(w, `{"binding":"rotated_ticket"}`)
		case "/mcp":
			assert.Equal(t, "Bearer rotated_ticket", r.Header.Get("Authorization"))
			d.Server.Config.Handler.ServeHTTP(w, r)
		default:
			t.Errorf("unexpected route %s", r.URL.Path)
		}
	}))
	defer srv.Close()
	deadline := "900ms"
	if reason == "wrong-peer-pinned" {
		deadline = "5500ms" // The first slow probe must not revisit a mismatched listener.
	}
	cmd := profileCmd(t, "/mcp", localProfile+mapped, "--request-timeout", deadline)
	dir := filepath.Join(cmd.Dir, ".sample/state")
	require.NoError(t, os.MkdirAll(dir, 0o700))
	u, err := url.Parse(srv.URL)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "listener"), []byte(u.Port()), 0o600))
	key := filepath.Join(dir, "secret")
	initial := strings.Repeat("z", 43)
	if reason == "restored-grant" || reason == "rollback-after-mismatch" {
		initial = fixtureToken
	}
	require.NoError(t, os.WriteFile(key, []byte(initial), 0o600))
	input, err := cmd.StdinPipe()
	require.NoError(t, err)
	out, diagnostics := &testutil.SafeBuffer{}, &testutil.SafeBuffer{}
	cmd.Stdout, cmd.Stderr = out, diagnostics
	require.NoError(t, cmd.Start())
	defer func() { _ = input.Close(); _ = cmd.Wait() }()
	_, err = fmt.Fprintln(input, `{"id":1,"method":"tools/list"}`)
	require.NoError(t, err)
	require.True(t, waitForLines(out, 1, 7*time.Second), "stdio ended on denial: %s", diagnostics.String())
	if strings.HasPrefix(reason, "wrong-peer") {
		assert.Contains(t, out.String(), "identity mismatch")
	} else {
		assert.Contains(t, out.String(), "authorization")
	}
	assert.EqualValues(t, 1, attempts.Load())
	assert.Zero(t, d.ConnCount())
	if reason == "wrong-peer-pinned" {
		assert.Contains(t, diagnostics.String(), "identity mismatch")
		return
	}
	wantAttempts, wantNotices := 2, 1
	if reason == "rollback-after-mismatch" {
		// The first token was denied; a replacement cannot prove the daemon.
		// Restoring the first token must permit a scheduled proof, never an
		// immediate retry or a permanent wait for another rotation.
		require.NoError(t, os.WriteFile(key, []byte(strings.Repeat("z", 43)), 0o600))
		require.True(t, waitForLines(diagnostics, 2, 3*time.Second))
		require.Contains(t, diagnostics.String(), "identity mismatch")
		wantAttempts, wantNotices = 3, 2
	}
	if reason != "restored-grant" {
		require.NoError(t, os.WriteFile(key, []byte(fixtureToken), 0o600))
	}
	require.Eventually(t, func() bool { return d.ConnCount() == 1 }, 7*time.Second, 10*time.Millisecond)
	_, err = fmt.Fprintln(input, `{"id":2,"method":"ping"}`)
	require.NoError(t, err)
	require.True(t, waitForLines(out, 2, time.Second))
	assert.Contains(t, out.String(), `"id":2`)
	assert.Len(t, d.Received(), 1)
	assert.EqualValues(t, wantAttempts, attempts.Load())
	assert.Equal(t, wantNotices, strings.Count(diagnostics.String(), "action required"))
	assert.NotContains(t, diagnostics.String(), "restart")
	assert.NotContains(t, diagnostics.String(), fixtureToken)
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
