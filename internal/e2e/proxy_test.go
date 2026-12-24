//go:build e2e

package e2e_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/punt-labs/mcp-proxy/internal/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func binaryPath(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	binPath := dir + "/mcp-proxy"
	cmd := exec.Command("go", "build", "-o", binPath, "./cmd/mcp-proxy")
	cmd.Dir = findModuleRoot(t)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "go build failed: %s", out)
	warmUp(t, binPath)
	return binPath
}

// warmUp runs bin once so the operating system's first-launch check of a
// freshly built binary (about a second on macOS) is not charged to the timing
// of the test that happens to run it first.
func warmUp(t *testing.T, bin string) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), bin, "--help")
	cmd.Env = runtimeEnv(t.TempDir())
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "warming up %s: %s", bin, out)
}

func runtimeCommand(t *testing.T, ctx context.Context, bin string, args ...string) *exec.Cmd {
	t.Helper()
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Env = runtimeEnv(t.TempDir())
	return cmd
}

func runtimeEnv(home string) []string {
	return append(os.Environ(), "HOME="+home, "PUNT_TELEMETRY=off")
}

func findModuleRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	require.NoError(t, err)
	for {
		if _, err := os.Stat(dir + "/go.mod"); err == nil {
			return dir
		}
		parent := dir[:strings.LastIndex(dir, "/")]
		if parent == dir {
			t.Fatal("could not find module root")
		}
		dir = parent
	}
}

// waitForLines polls a SafeBuffer until it contains at least n newlines.
func waitForLines(buf *testutil.SafeBuffer, n int, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if strings.Count(buf.String(), "\n") >= n {
			return true
		}
		time.Sleep(10 * time.Millisecond)
	}
	return false
}

func TestProxy_E2E_RequestResponse(t *testing.T) {
	bin := binaryPath(t)
	d := testutil.NewMockDaemon()
	defer d.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	cmd := runtimeCommand(t, ctx, bin, d.URL())
	stdinPipe, err := cmd.StdinPipe()
	require.NoError(t, err)

	stdout := &testutil.SafeBuffer{}
	stderr := &testutil.SafeBuffer{}
	cmd.Stdout = stdout
	cmd.Stderr = stderr

	require.NoError(t, cmd.Start())

	fmt.Fprintln(stdinPipe, `{"jsonrpc":"2.0","method":"ping","id":1}`)
	require.True(t, waitForLines(stdout, 1, 5*time.Second), "timed out waiting for response")

	stdinPipe.Close()
	err = cmd.Wait()
	assert.NoError(t, err, "stderr: %s", stderr.String())
	// stdout may have "connected" on stderr plus the echoed JSON on stdout.
	// Split stdout lines and find the JSON one.
	lines := strings.Split(strings.TrimSpace(stdout.String()), "\n")
	require.Len(t, lines, 1)
	assert.JSONEq(t, `{"jsonrpc":"2.0","method":"ping","id":1}`, lines[0])
}

func TestProxy_E2E_NoArgs(t *testing.T) {
	bin := binaryPath(t)

	cmd := runtimeCommand(t, t.Context(), bin)
	stderr := &testutil.SafeBuffer{}
	cmd.Stderr = stderr

	err := cmd.Run()
	assert.Error(t, err)
	assert.Contains(t, stderr.String(), "Usage:")
}

func TestProxy_E2E_DroppedUpgradesBackOff(t *testing.T) {
	bin := binaryPath(t)
	attempts := make(chan time.Time, 6)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if assert.NoError(t, err) {
			select {
			case attempts <- time.Now():
			default:
			}
			_ = c.CloseNow()
		}
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cmd := runtimeCommand(t, ctx, bin, "ws"+strings.TrimPrefix(server.URL, "http"))
	input, err := cmd.StdinPipe()
	require.NoError(t, err)
	require.NoError(t, cmd.Start())
	var prev time.Time
	for _, minimum := range []time.Duration{0, 250 * time.Millisecond, 500 * time.Millisecond, time.Second} {
		select {
		case now := <-attempts:
			assert.GreaterOrEqual(t, now.Sub(prev), minimum)
			prev = now
		case <-ctx.Done():
			_ = cmd.Wait()
			require.FailNow(t, "timed out waiting for reconnect")
		}
	}
	require.NoError(t, input.Close())
	require.NoError(t, cmd.Wait())
	assert.Empty(t, attempts)
}

func TestProxy_E2E_OrdinaryDropAnswersOutstandingWithoutReplay(t *testing.T) {
	bin := binaryPath(t)
	const (
		answered  = `{"jsonrpc":"2.0","id":1,"method":"ping"}`
		reply     = `{"jsonrpc":"2.0","id":1,"result":{}}`
		call      = `{"jsonrpc":"2.0","id":"call","method":"tools/call"}`
		other     = `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`
		notice    = `{"jsonrpc":"2.0","method":"notifications/test"}`
		after     = `{"jsonrpc":"2.0","id":3,"method":"ping"}`
		recovered = `{"jsonrpc":"2.0","id":3,"result":{}}`
	)
	initial := []string{answered, call, notice, other}
	d := testutil.NewMockDaemon()
	defer d.Close()
	d.Handler = func([]byte) []byte { return []byte(recovered) }
	var attempts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if attempts.Add(1) > 1 {
			d.Server.Config.Handler.ServeHTTP(w, r)
			return
		}
		c, err := websocket.Accept(w, r, nil)
		if !assert.NoError(t, err) {
			return
		}
		// Drop the socket without a close frame only after the daemon has
		// received every write. One call has a reply; two do not.
		defer c.CloseNow()
		for _, want := range initial {
			_, msg, err := c.Read(r.Context())
			if !assert.NoError(t, err) {
				return
			}
			assert.Equal(t, want, string(msg))
		}
		assert.NoError(t, c.Write(r.Context(), websocket.MessageText, []byte(reply)))
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cmd := runtimeCommand(t, ctx, bin, "ws"+strings.TrimPrefix(server.URL, "http")+"/mcp")
	cmd.Env = append(cmd.Env, "MCP_PROXY_TOKEN=")
	out := &testutil.SafeBuffer{}
	cmd.Stdout = out
	input, err := cmd.StdinPipe()
	require.NoError(t, err)
	require.NoError(t, cmd.Start())
	defer func() { _ = input.Close(); _ = cmd.Wait() }()
	for _, line := range initial {
		_, err = fmt.Fprintln(input, line)
		require.NoError(t, err)
	}
	require.Eventually(t, func() bool { return d.ConnCount() == 1 }, 4*time.Second, 10*time.Millisecond)
	_, err = fmt.Fprintln(input, after)
	require.NoError(t, err)
	require.Eventually(t, func() bool { return strings.Contains(out.String(), recovered) }, 2*time.Second, 10*time.Millisecond)
	assert.Equal(t, [][]byte{[]byte(after)}, d.Received())
	assert.ElementsMatch(t, []string{
		reply, recovered,
		`{"jsonrpc":"2.0","id":"call","error":{"code":-32000,"message":"mcp-proxy: delivery uncertain; request not retried"}}`,
		`{"jsonrpc":"2.0","id":2,"error":{"code":-32000,"message":"mcp-proxy: delivery uncertain; request not retried"}}`,
	}, strings.Split(strings.TrimSpace(out.String()), "\n"))
}

func TestProxy_E2E_PolicyCloseAnswersOutstandingRequests(t *testing.T) {
	bin := binaryPath(t)
	var attempts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		c, err := websocket.Accept(w, r, nil)
		if !assert.NoError(t, err) {
			return
		}
		defer c.CloseNow()
		for range 3 {
			_, _, err := c.Read(r.Context())
			if !assert.NoError(t, err) {
				return
			}
		}
		assert.NoError(t, c.Write(r.Context(), websocket.MessageText, []byte(`{"id":1.0,"result":{}}`)))
		_ = c.Close(websocket.StatusPolicyViolation, "private-marker")
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
	defer cancel()
	cmd := runtimeCommand(t, ctx, bin, "ws"+strings.TrimPrefix(server.URL, "http"))
	cmd.Env = append(cmd.Env, "MCP_PROXY_TOKEN=")
	out, diagnostics := &testutil.SafeBuffer{}, &testutil.SafeBuffer{}
	cmd.Stdout, cmd.Stderr = out, diagnostics
	input, err := cmd.StdinPipe()
	require.NoError(t, err)
	require.NoError(t, cmd.Start())
	defer func() { _ = input.Close(); _ = cmd.Wait() }()
	for _, line := range []string{`{"id":1,"method":"ping"}`, `{"method":"notifications/test"}`, `{"id":"call","method":"tools/call"}`} {
		_, err := fmt.Fprintln(input, line)
		require.NoError(t, err)
	}
	require.True(t, waitForLines(out, 2, 2*time.Second), "got %q", out.String())
	require.True(t, waitForLines(diagnostics, 1, time.Second))
	assert.Equal(t, 1, strings.Count(out.String(), `"id":1`))
	assert.Equal(t, 1, strings.Count(out.String(), `"id":"call","error"`))
	assert.Contains(t, out.String(), "delivery uncertain")
	assert.NotContains(t, out.String()+diagnostics.String(), "private-marker")
	assert.EqualValues(t, 1, attempts.Load())
}

func TestProxy_E2E_ServerRestoresAuthorization(t *testing.T) {
	bin := binaryPath(t)
	d := testutil.NewMockDaemon()
	defer d.Close()
	var restored atomic.Bool
	var attempts atomic.Int32
	times := make(chan time.Time, 3)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/mcp", r.URL.Path)
		assert.Equal(t, "Bearer fixed-marker", r.Header.Get("Authorization"))
		if attempts.Add(1) <= 3 {
			times <- time.Now()
		}
		if !restored.Load() {
			w.Header().Set("Retry-After", "6")
			w.WriteHeader(http.StatusForbidden)
			return
		}
		d.Server.Config.Handler.ServeHTTP(w, r)
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	cmd := runtimeCommand(t, ctx, bin, "--request-timeout", "500ms", "ws"+strings.TrimPrefix(server.URL, "http")+"/mcp")
	cmd.Env = append(cmd.Env, "MCP_PROXY_TOKEN=fixed-marker")
	out, diagnostics := &testutil.SafeBuffer{}, &testutil.SafeBuffer{}
	cmd.Stdout, cmd.Stderr = out, diagnostics
	input, err := cmd.StdinPipe()
	require.NoError(t, err)
	require.NoError(t, cmd.Start())
	defer func() { _ = input.Close(); _ = cmd.Wait() }()
	require.True(t, waitForLines(diagnostics, 1, 2*time.Second))
	_, err = fmt.Fprintln(input, `{"id":1,"method":"tools/call"}`)
	require.NoError(t, err)
	require.True(t, waitForLines(out, 1, 2*time.Second))
	assert.Contains(t, out.String(), "authorization")
	restored.Store(true)
	require.Eventually(t, func() bool { return d.ConnCount() == 1 }, 9*time.Second, 10*time.Millisecond)
	require.Len(t, times, 2)
	first, second := <-times, <-times
	assert.GreaterOrEqual(t, second.Sub(first), 6*time.Second)
	assert.Empty(t, d.Received())
	_, err = fmt.Fprintln(input, `{"id":2,"method":"ping"}`)
	require.NoError(t, err)
	require.True(t, waitForLines(out, 2, time.Second))
	assert.Contains(t, out.String(), `"id":2`)
	assert.Len(t, d.Received(), 1)
	assert.EqualValues(t, 2, attempts.Load())
	assert.Equal(t, 1, strings.Count(diagnostics.String(), "action required"))
	assert.Contains(t, diagnostics.String(), "restart the proxy to use a changed MCP_PROXY_TOKEN")
	assert.NotContains(t, diagnostics.String(), "fixed-marker")
}

func TestProxy_E2E_AuthorizationDeniedSuspendsReconnect(t *testing.T) {
	bin := binaryPath(t)
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusSwitchingProtocols} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			var attempts atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				attempts.Add(1)
				if status != http.StatusSwitchingProtocols {
					w.WriteHeader(status)
					return
				}
				c, err := websocket.Accept(w, r, nil)
				if assert.NoError(t, err) {
					_ = c.Close(websocket.StatusPolicyViolation, "private-marker")
				}
			}))
			defer server.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			endpoint := "ws" + strings.TrimPrefix(server.URL, "http")
			cmd := runtimeCommand(t, ctx, bin, "--request-timeout", "900ms", endpoint)
			if status == http.StatusForbidden {
				cmd = profileCmd(t, endpoint, strings.Replace(staticWS, `auth="none"`, `auth="bearer"`, 1)+`harness="none"`, "--request-timeout", "900ms")
			}
			cmd.Env = append(cmd.Env, "MCP_PROXY_TOKEN=private-marker")
			out, diagnostics := &testutil.SafeBuffer{}, &testutil.SafeBuffer{}
			cmd.Stdout, cmd.Stderr = out, diagnostics
			input, err := cmd.StdinPipe()
			require.NoError(t, err)
			defer input.Close()
			require.NoError(t, cmd.Start())
			assert.True(t, waitForLines(diagnostics, 1, time.Second))
			_, err = fmt.Fprintln(input, `{"id":1,"method":"tools/list"}`)
			require.NoError(t, err)
			assert.True(t, waitForLines(out, 1, 2*time.Second))
			require.NoError(t, input.Close())
			assert.NoError(t, cmd.Wait())
			assert.NoError(t, ctx.Err())
			assert.EqualValues(t, 1, attempts.Load())
			assert.NotContains(t, diagnostics.String()+out.String(), "private-marker")
			assert.Equal(t, 1, strings.Count(diagnostics.String(), "action required"))
			assert.Contains(t, diagnostics.String(), "automatically")
			assert.Contains(t, diagnostics.String(), "restart the proxy to use a changed MCP_PROXY_TOKEN")
			assert.Contains(t, out.String(), `"id":1,"error"`)
			assert.Contains(t, out.String(), "authorization")
		})
	}
}

func TestProxy_E2E_RollbackWaitsForGrantProbe(t *testing.T) {
	bin := binaryPath(t)
	d := testutil.NewMockDaemon()
	defer d.Close()
	var attempts atomic.Int32
	times := make(chan time.Time, 3)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := attempts.Add(1)
		if n <= 3 {
			times <- time.Now()
		}
		if n == 2 {
			assert.Equal(t, "Bearer marker-b", r.Header.Get("Authorization"))
		} else {
			assert.Equal(t, "Bearer marker-a", r.Header.Get("Authorization"))
		}
		if n < 3 {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		d.Server.Config.Handler.ServeHTTP(w, r)
	}))
	defer server.Close()
	home := t.TempDir()
	dir := filepath.Join(home, ".punt-labs", "mcp-proxy")
	require.NoError(t, os.MkdirAll(dir, 0o700))
	rotate := func(token string) {
		t.Helper()
		body := fmt.Sprintf("[rollback]\nurl=%q\n[rollback.headers]\nauthorization=%q\n", "ws"+strings.TrimPrefix(server.URL, "http")+"/mcp", "Bearer "+token)
		path := filepath.Join(dir, "rollback.toml")
		require.NoError(t, os.WriteFile(path+".next", []byte(body), 0o600))
		require.NoError(t, os.Rename(path+".next", path))
	}
	rotate("marker-a")
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "--config", "rollback")
	cmd.Env = append(runtimeEnv(home), "MCP_PROXY_TOKEN=overridden-marker")
	out, diagnostics := &testutil.SafeBuffer{}, &testutil.SafeBuffer{}
	cmd.Stdout, cmd.Stderr = out, diagnostics
	input, err := cmd.StdinPipe()
	require.NoError(t, err)
	require.NoError(t, cmd.Start())
	defer func() { _ = input.Close(); _ = cmd.Wait() }()
	require.True(t, waitForLines(diagnostics, 1, 2*time.Second))
	assert.NotContains(t, diagnostics.String(), "restart")
	rotate("marker-b")
	require.Eventually(t, func() bool { return len(times) == 2 }, 3*time.Second, 10*time.Millisecond)
	rotate("marker-a")
	require.Eventually(t, func() bool { return d.ConnCount() == 1 }, 8*time.Second, 10*time.Millisecond)
	require.Len(t, times, 3)
	first, second, third := <-times, <-times, <-times
	assert.Less(t, second.Sub(first), 5*time.Second)
	assert.GreaterOrEqual(t, third.Sub(second), 5*time.Second)
	assert.Empty(t, d.Received())
	_, err = fmt.Fprintln(input, `{"id":2,"method":"ping"}`)
	require.NoError(t, err)
	require.True(t, waitForLines(out, 1, 2*time.Second))
	assert.Contains(t, out.String(), `"id":2`)
	assert.EqualValues(t, 3, attempts.Load())
	assert.Equal(t, 1, strings.Count(diagnostics.String(), "action required"))
	assert.NotContains(t, diagnostics.String(), "marker")
}

func TestProxy_E2E_AuthorizationRotationStaysOnOriginalEndpoint(t *testing.T) {
	bin := binaryPath(t)
	var attempts, wrongEndpoint atomic.Int32
	d := testutil.NewMockDaemon()
	defer d.Close()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		if r.Header.Get("Authorization") != "Bearer replacement" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		d.Server.Config.Handler.ServeHTTP(w, r)
	}))
	defer server.Close()
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		wrongEndpoint.Add(1)
		w.WriteHeader(http.StatusForbidden)
	}))
	defer other.Close()
	home := t.TempDir()
	dir := filepath.Join(home, ".punt-labs", "mcp-proxy")
	require.NoError(t, os.MkdirAll(dir, 0o700))
	profile := func(s *httptest.Server, token string) {
		t.Helper()
		route := "X-Routing"
		if token == "replacement" {
			route = "x-routing"
		}
		body := fmt.Sprintf("[example]\nurl=%q\n[example.headers]\nauthorization=%q\n%s='same'\n", "ws"+strings.TrimPrefix(s.URL, "http")+"/mcp", "Bearer "+token, route)
		require.NoError(t, os.WriteFile(filepath.Join(dir, "example.toml"), []byte(body), 0o600))
	}
	profile(server, "refused")
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "--config", "example", "--request-timeout", "900ms")
	cmd.Env = append(runtimeEnv(home), "MCP_PROXY_TOKEN=")
	out, diagnostics := &testutil.SafeBuffer{}, &testutil.SafeBuffer{}
	cmd.Stdout, cmd.Stderr = out, diagnostics
	input, err := cmd.StdinPipe()
	require.NoError(t, err)
	require.NoError(t, cmd.Start())
	defer func() { _ = input.Close(); _ = cmd.Wait() }()
	require.True(t, waitForLines(diagnostics, 1, 2*time.Second))
	profile(other, "wrong-target")
	_, err = fmt.Fprintln(input, `{"id":1,"method":"tools/list"}`)
	require.NoError(t, err)
	require.True(t, waitForLines(out, 1, 2*time.Second))
	assert.EqualValues(t, 1, attempts.Load())
	assert.Zero(t, wrongEndpoint.Load())
	logs, err := os.ReadFile(filepath.Join(dir, "logs", "mcp-proxy.log"))
	require.NoError(t, err)
	assert.Contains(t, string(logs), "replacement profile conflicts with original settings")
	assert.NotContains(t, string(logs), "wrong-target")
	profile(server, "replacement")
	require.Eventually(t, func() bool { return d.ConnCount() == 1 }, 4*time.Second, 10*time.Millisecond)
	_, err = fmt.Fprintln(input, `{"id":2,"method":"ping"}`)
	require.NoError(t, err)
	require.True(t, waitForLines(out, 2, time.Second))
	assert.Contains(t, out.String(), `"id":2`)
	assert.EqualValues(t, 2, attempts.Load())
	assert.Zero(t, wrongEndpoint.Load())
	assert.Len(t, d.Received(), 1)
	assert.NotContains(t, diagnostics.String(), "replacement")
}

func TestProxy_E2E_ConnectionRefused_Reconnects(t *testing.T) {
	bin := binaryPath(t)

	// Reconnect logs its retry decision immediately after the first dial failure.
	ctx, cancel := context.WithTimeout(context.Background(), 1*time.Second)
	defer cancel()

	home := t.TempDir()
	cmd := exec.CommandContext(ctx, bin, "ws://127.0.0.1:1/mcp")
	cmd.Env = runtimeEnv(home)
	// Stdin stays open until the proxy is killed: stdin EOF is the shutdown
	// signal, and a proxy that sees it first exits before its first dial.
	pr, pw, err := os.Pipe()
	require.NoError(t, err)
	defer func() { _ = pw.Close() }()
	defer func() { _ = pr.Close() }()
	cmd.Stdin = pr

	stderr := &testutil.SafeBuffer{}
	cmd.Stderr = stderr

	_ = cmd.Run()
	// With reconnect, the proxy retries until the context times out.
	// Verify the retry was written to the diagnostic file, not stderr.
	record, err := os.ReadFile(filepath.Join(home, ".punt-labs", "mcp-proxy", "logs", "mcp-proxy.log"))
	require.NoError(t, err)
	assert.Contains(t, string(record), "Daemon connection failed; retrying reason=connection_refused")
	assert.Empty(t, stderr.String())
}

func TestProxy_E2E_HealthCheckSuccess(t *testing.T) {
	bin := binaryPath(t)
	d := testutil.NewMockDaemon()
	defer d.Close()

	cmd := runtimeCommand(t, t.Context(), bin, "--health", d.URL())
	stderr := &testutil.SafeBuffer{}
	cmd.Stderr = stderr

	err := cmd.Run()
	assert.NoError(t, err, "stderr: %s", stderr.String())
	assert.Contains(t, stderr.String(), "ok")
}

func TestProxy_E2E_HealthCheckFailure(t *testing.T) {
	bin := binaryPath(t)

	cmd := runtimeCommand(t, t.Context(), bin, "--health", "ws://127.0.0.1:1/mcp")
	stderr := &testutil.SafeBuffer{}
	cmd.Stderr = stderr

	err := cmd.Run()
	assert.Error(t, err)
	if exitErr, ok := err.(*exec.ExitError); ok {
		assert.Equal(t, 1, exitErr.ExitCode())
	}
	assert.Contains(t, stderr.String(), "health check failed")
}

func TestProxy_E2E_HealthCheckNoURL(t *testing.T) {
	bin := binaryPath(t)

	cmd := runtimeCommand(t, t.Context(), bin, "--health")
	stderr := &testutil.SafeBuffer{}
	cmd.Stderr = stderr

	err := cmd.Run()
	assert.Error(t, err)
	if exitErr, ok := err.(*exec.ExitError); ok {
		assert.Equal(t, 2, exitErr.ExitCode())
	}
	assert.Contains(t, stderr.String(), "Usage")
}

func TestProxy_E2E_MultipleMessages(t *testing.T) {
	bin := binaryPath(t)
	d := testutil.NewMockDaemon()
	defer d.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	cmd := runtimeCommand(t, ctx, bin, d.URL())
	stdinPipe, err := cmd.StdinPipe()
	require.NoError(t, err)

	stdout := &testutil.SafeBuffer{}
	stderr := &testutil.SafeBuffer{}
	cmd.Stdout = stdout
	cmd.Stderr = stderr

	require.NoError(t, cmd.Start())

	for i := range 3 {
		fmt.Fprintf(stdinPipe, `{"jsonrpc":"2.0","method":"ping","id":%d}`+"\n", i+1)
	}
	require.True(t, waitForLines(stdout, 3, 5*time.Second), "timed out waiting for 3 responses")

	stdinPipe.Close()
	err = cmd.Wait()
	assert.NoError(t, err, "stderr: %s", stderr.String())

	lines := strings.Split(strings.TrimSpace(stdout.String()), "\n")
	assert.Len(t, lines, 3)
}

func TestHook_E2E_SyncSuccess(t *testing.T) {
	bin := binaryPath(t)
	d := testutil.NewMockDaemon()
	defer d.Close()

	d.Handler = func(msg []byte) []byte {
		return []byte(`{"jsonrpc":"2.0","id":1,"result":{"decision":"allow"}}`)
	}

	cmd := runtimeCommand(t, t.Context(), bin, d.BaseURL(), "--hook", "PreToolUse")
	cmd.Stdin = strings.NewReader(`{"tool":"bash","input":"ls"}`)

	stdout := &testutil.SafeBuffer{}
	stderr := &testutil.SafeBuffer{}
	cmd.Stdout = stdout
	cmd.Stderr = stderr

	err := cmd.Run()
	assert.NoError(t, err, "stderr: %s", stderr.String())
	assert.JSONEq(t, `{"decision":"allow"}`, strings.TrimSpace(stdout.String()))
}

func TestHook_E2E_SyncExplicitHookPath(t *testing.T) {
	bin := binaryPath(t)
	d := testutil.NewMockDaemon()
	defer d.Close()

	d.Handler = func(msg []byte) []byte {
		return []byte(`{"jsonrpc":"2.0","id":1,"result":{"decision":"allow"}}`)
	}

	// Pass explicit /hook path — should NOT double to /hook/hook.
	cmd := runtimeCommand(t, t.Context(), bin, d.HookURL(), "--hook", "PreToolUse")
	cmd.Stdin = strings.NewReader(`{"tool":"bash","input":"ls"}`)

	stdout := &testutil.SafeBuffer{}
	stderr := &testutil.SafeBuffer{}
	cmd.Stdout = stdout
	cmd.Stderr = stderr

	err := cmd.Run()
	assert.NoError(t, err, "stderr: %s", stderr.String())
	assert.JSONEq(t, `{"decision":"allow"}`, strings.TrimSpace(stdout.String()))
}

func TestHook_E2E_AsyncSuccess(t *testing.T) {
	bin := binaryPath(t)
	d := testutil.NewMockDaemon()
	defer d.Close()

	cmd := runtimeCommand(t, t.Context(), bin, d.BaseURL(), "--hook", "--async", "SessionEnd")
	cmd.Stdin = strings.NewReader(`{"session":"test123"}`)

	stderr := &testutil.SafeBuffer{}
	cmd.Stderr = stderr

	err := cmd.Run()
	assert.NoError(t, err, "stderr: %s", stderr.String())

	// Wait for daemon to process (no fixed sleep — poll for robustness).
	require.Eventually(t, func() bool {
		return len(d.Received()) > 0
	}, 2*time.Second, 10*time.Millisecond, "daemon should have received the notification")

	received := d.Received()

	var envelope struct {
		Method string          `json:"method"`
		Params json.RawMessage `json:"params"`
	}
	require.NoError(t, json.Unmarshal(received[0], &envelope))
	assert.Equal(t, "hook/SessionEnd", envelope.Method)
}

func TestHook_E2E_ConnectionRefused(t *testing.T) {
	bin := binaryPath(t)

	cmd := runtimeCommand(t, t.Context(), bin, "ws://127.0.0.1:1", "--hook", "PreToolUse")
	cmd.Stdin = strings.NewReader(`{}`)

	stderr := &testutil.SafeBuffer{}
	cmd.Stderr = stderr

	err := cmd.Run()
	assert.Error(t, err)
	if exitErr, ok := err.(*exec.ExitError); ok {
		assert.Equal(t, 1, exitErr.ExitCode())
	}
	assert.Contains(t, stderr.String(), "connection refused")
}

func TestHook_E2E_MissingEvent(t *testing.T) {
	bin := binaryPath(t)

	cmd := runtimeCommand(t, t.Context(), bin, "ws://localhost:8080", "--hook")
	stderr := &testutil.SafeBuffer{}
	cmd.Stderr = stderr

	err := cmd.Run()
	assert.Error(t, err)
	if exitErr, ok := err.(*exec.ExitError); ok {
		assert.Equal(t, 2, exitErr.ExitCode())
	}
	assert.Contains(t, stderr.String(), "Usage")
}

// TestProxy_E2E_UnreachableDaemonAnswersRequest checks that the built binary
// answers a request that waits longer than the request timeout, with stdin held
// open, whether the timeout comes from the flag or from the profile.
func TestProxy_E2E_UnreachableDaemonAnswersRequest(t *testing.T) {
	bin := binaryPath(t)
	const want = `{"jsonrpc":"2.0","id":7,"error":{"code":-32000,"message":"mcp-proxy: daemon unreachable for 200ms"}}` + "\n"

	tests := []struct {
		name    string
		args    []string
		profile string
	}{
		{"flag", []string{"--request-timeout", "200ms", "ws://127.0.0.1:1/mcp"}, ""},
		{"profile", []string{"--config", "p", "ws://127.0.0.1:1/mcp"}, "[p]\nrequest_timeout = \"200ms\"\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()

			home := t.TempDir()
			if tt.profile != "" {
				dir := filepath.Join(home, ".punt-labs", "mcp-proxy")
				require.NoError(t, os.MkdirAll(dir, 0o700))
				require.NoError(t, os.WriteFile(filepath.Join(dir, "p.toml"), []byte(tt.profile), 0o600))
			}
			cmd := exec.CommandContext(ctx, bin, tt.args...)
			cmd.Env = runtimeEnv(home)
			stdinPipe, err := cmd.StdinPipe()
			require.NoError(t, err)
			stdout := &testutil.SafeBuffer{}
			stderr := &testutil.SafeBuffer{}
			cmd.Stdout = stdout
			cmd.Stderr = stderr
			require.NoError(t, cmd.Start())

			_, err = fmt.Fprintln(stdinPipe, `{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{}}`)
			require.NoError(t, err)

			require.True(t, waitForLines(stdout, 1, 10*time.Second), "no answer; stdout %q stderr %q", stdout.String(), stderr.String())
			assert.Equal(t, want, stdout.String())

			// Stdin closing, not the outage, ends the proxy.
			require.NoError(t, stdinPipe.Close())
			assert.NoError(t, cmd.Wait(), "stderr: %s", stderr.String())
		})
	}
}
