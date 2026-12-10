//go:build e2e

package e2e_test

import (
	"fmt"
	"net/url"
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
	assert.Equal(t, "4101", a.Get("run"))
	assert.Equal(t, "9d2e-session-b", b.Get("session_key"))
	assert.Equal(t, "4102", b.Get("run"))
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
