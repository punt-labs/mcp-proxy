//go:build e2e

package e2e_test

import (
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/punt-labs/mcp-proxy/internal/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// declare returns env with CLAUDE_CODE_SESSION_ID and CLAUDE_PID set to the
// given values, replacing any the test process inherited. An empty value
// leaves the variable unset.
func declare(env []string, session, pid string) []string {
	out := make([]string, 0, len(env)+2)
	for _, kv := range env {
		if strings.HasPrefix(kv, "CLAUDE_CODE_SESSION_ID=") || strings.HasPrefix(kv, "CLAUDE_PID=") {
			continue
		}
		out = append(out, kv)
	}
	if session != "" {
		out = append(out, "CLAUDE_CODE_SESSION_ID="+session)
	}
	if pid != "" {
		out = append(out, "CLAUDE_PID="+pid)
	}
	return out
}

// proxyQuery runs one proxy against a fresh mock daemon with the declared
// variables and returns the query of its upgrade request.
func proxyQuery(t *testing.T, bin, session, pid string) url.Values {
	t.Helper()
	d := testutil.NewMockDaemon()
	defer d.Close()

	cmd := runtimeCommand(t, t.Context(), bin, d.URL())
	cmd.Env = declare(cmd.Env, session, pid)
	stdin, err := cmd.StdinPipe()
	require.NoError(t, err)
	stdout := &testutil.SafeBuffer{}
	stderr := &testutil.SafeBuffer{}
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	require.NoError(t, cmd.Start())

	fmt.Fprintln(stdin, `{"jsonrpc":"2.0","method":"ping","id":1}`)
	require.True(t, waitForLines(stdout, 1, 5*time.Second), "timed out waiting for response; stderr: %s", stderr.String())
	require.NoError(t, stdin.Close())
	require.NoError(t, cmd.Wait(), "stderr: %s", stderr.String())

	qs := d.Queries()
	require.Len(t, qs, 1)
	return qs[0]
}

func TestProxy_E2E_DeclaredSessionsAreDistinct(t *testing.T) {
	bin := binaryPath(t)

	a := proxyQuery(t, bin, "6f1c-session-a", "4101")
	b := proxyQuery(t, bin, "9d2e-session-b", "4102")

	assert.Equal(t, "6f1c-session-a", a.Get("session_key"))
	assert.False(t, a.Has("run"), "query: %v", a)
	assert.Equal(t, "9d2e-session-b", b.Get("session_key"))
	assert.False(t, b.Has("run"), "query: %v", b)
}

func TestProxy_E2E_UndeclaredSessionIsOmitted(t *testing.T) {
	bin := binaryPath(t)

	q := proxyQuery(t, bin, "", "")

	assert.False(t, q.Has("session_key"), "query: %v", q)
	assert.False(t, q.Has("run"), "query: %v", q)
}

func TestHook_E2E_DeclaredSession(t *testing.T) {
	bin := binaryPath(t)
	d := testutil.NewMockDaemon()
	defer d.Close()

	cmd := runtimeCommand(t, t.Context(), bin, d.BaseURL(), "--hook", "PreToolUse")
	cmd.Env = declare(cmd.Env, "6f1c-session-a", "4101")
	cmd.Stdin = strings.NewReader(`{"tool":"bash"}`)
	stderr := &testutil.SafeBuffer{}
	cmd.Stderr = stderr
	require.NoError(t, cmd.Run(), "stderr: %s", stderr.String())

	qs := d.Queries()
	require.Len(t, qs, 1)
	assert.Equal(t, "6f1c-session-a", qs[0].Get("session_key"))
	assert.Equal(t, "4101", qs[0].Get("run"))
}

func TestProxy_E2E_UnusableDeclarationIsOmitted(t *testing.T) {
	bin := binaryPath(t)

	q := proxyQuery(t, bin, strings.Repeat("s", 129), "41\t01")

	assert.False(t, q.Has("session_key"), "query: %v", q)
	assert.False(t, q.Has("run"), "query: %v", q)
}

// hookQuery runs one hook relay against a fresh mock daemon and returns the
// query of its upgrade request.
func hookQuery(t *testing.T, bin, session, pid string) url.Values {
	t.Helper()
	d := testutil.NewMockDaemon()
	defer d.Close()

	cmd := runtimeCommand(t, t.Context(), bin, d.BaseURL(), "--hook", "PreToolUse")
	cmd.Env = declare(cmd.Env, session, pid)
	cmd.Stdin = strings.NewReader(`{"tool":"bash"}`)
	stderr := &testutil.SafeBuffer{}
	cmd.Stderr = stderr
	require.NoError(t, cmd.Run(), "stderr: %s", stderr.String())

	qs := d.Queries()
	require.Len(t, qs, 1)
	return qs[0]
}

func TestHook_E2E_UndeclaredOrUnusableSessionIsOmitted(t *testing.T) {
	bin := binaryPath(t)
	tests := []struct {
		name, session, pid string
	}{
		{"nothing declared", "", ""},
		{"unusable values", "a\nb", strings.Repeat("9", 129)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			q := hookQuery(t, bin, tt.session, tt.pid)
			assert.False(t, q.Has("session_key"), "query: %v", q)
			assert.False(t, q.Has("run"), "query: %v", q)
		})
	}
}

// TestHealth_E2E_SendsNoIdentity checks that --health names no session even
// when the variables are set and the daemon URL itself carries the parameters.
func TestHealth_E2E_SendsNoIdentity(t *testing.T) {
	bin := binaryPath(t)
	d := testutil.NewMockDaemon()
	defer d.Close()

	cmd := runtimeCommand(t, t.Context(), bin, "--health", d.URL()+"?session_key=forged&run=999")
	cmd.Env = declare(cmd.Env, "6f1c-session-a", "4101")
	stderr := &testutil.SafeBuffer{}
	cmd.Stderr = stderr
	require.NoError(t, cmd.Run(), "stderr: %s", stderr.String())

	qs := d.Queries()
	require.Len(t, qs, 1)
	assert.False(t, qs[0].Has("session_key"), "query: %v", qs[0])
	assert.False(t, qs[0].Has("run"), "query: %v", qs[0])
}

// TestProxy_E2E_ReconnectKeepsDeclaredIdentity checks that every dial of one
// proxy, not only the first, carries the identity read at start.
func TestProxy_E2E_ReconnectKeepsDeclaredIdentity(t *testing.T) {
	bin := binaryPath(t)
	d := testutil.NewMockDaemon()
	defer d.Close()

	cmd := runtimeCommand(t, t.Context(), bin, d.URL())
	cmd.Env = declare(cmd.Env, "6f1c-session-a", "4101")
	stdin, err := cmd.StdinPipe()
	require.NoError(t, err)
	stdout := &testutil.SafeBuffer{}
	stderr := &testutil.SafeBuffer{}
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	require.NoError(t, cmd.Start())

	fmt.Fprintln(stdin, `{"jsonrpc":"2.0","method":"ping","id":1}`)
	require.True(t, waitForLines(stdout, 1, 5*time.Second), "timed out waiting for response; stderr: %s", stderr.String())

	d.CloseConn()
	require.Eventually(t, func() bool { return len(d.Queries()) >= 2 }, 15*time.Second, 20*time.Millisecond, "proxy did not reconnect")

	require.NoError(t, stdin.Close())
	require.NoError(t, cmd.Wait(), "stderr: %s", stderr.String())

	qs := d.Queries()
	require.GreaterOrEqual(t, len(qs), 2)
	for _, q := range qs[:2] {
		assert.Equal(t, "6f1c-session-a", q.Get("session_key"))
		assert.False(t, q.Has("run"), "query: %v", q)
	}
}

// TestSession_E2E_LogsUnderSessionComponent checks that proxy and hook modes
// log the declared identity under the same component, without the session id,
// and that only hook mode mentions the run.
func TestSession_E2E_LogsUnderSessionComponent(t *testing.T) {
	bin := binaryPath(t)
	d := testutil.NewMockDaemon()
	defer d.Close()

	modes := []struct {
		name string
		args []string
		in   string

		wantLine string
		logsRun  bool
	}{
		{"proxy", []string{d.URL()}, `{"jsonrpc":"2.0","method":"ping","id":1}` + "\n",
			"mcp-proxy.session: Declared session identity session=present", false},
		{"hook", []string{d.BaseURL(), "--hook", "PreToolUse"}, `{"tool":"bash"}`,
			"mcp-proxy.session: Declared session identity run=4101 session=present", true},
	}
	for _, m := range modes {
		t.Run(m.name, func(t *testing.T) {
			cmd := runtimeCommand(t, t.Context(), bin, m.args...)
			cmd.Env = append(declare(cmd.Env, "6f1c-secret-id", "4101"), "MCP_PROXY_DEBUG=1")
			cmd.Stdin = strings.NewReader(m.in)
			stderr := &testutil.SafeBuffer{}
			cmd.Stderr = stderr
			require.NoError(t, cmd.Run(), "stderr: %s", stderr.String())

			home := ""
			for _, kv := range cmd.Env {
				if v, ok := strings.CutPrefix(kv, "HOME="); ok {
					home = v
				}
			}
			record, err := os.ReadFile(filepath.Join(home, ".punt-labs", "mcp-proxy", "logs", "mcp-proxy.log"))
			require.NoError(t, err)
			assert.Contains(t, string(record), m.wantLine)
			if !m.logsRun {
				assert.NotContains(t, string(record), "CLAUDE_PID")
				assert.NotContains(t, string(record), "run=")
			}
			assert.NotContains(t, string(record), "6f1c-secret-id")
		})
	}
}

// TestProxy_E2E_NeverSendsRun checks that proxy mode ignores CLAUDE_PID: Claude
// Code sets it for hooks only, so an MCP server sees it only when inherited
// from an outer Claude Code, and then it names the wrong process.
func TestProxy_E2E_NeverSendsRun(t *testing.T) {
	bin := binaryPath(t)

	q := proxyQuery(t, bin, "6f1c-session-a", "4101")

	assert.Equal(t, "6f1c-session-a", q.Get("session_key"))
	assert.False(t, q.Has("run"), "query: %v", q)
}
