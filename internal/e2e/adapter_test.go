//go:build e2e

package e2e_test

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/punt-labs/mcp-proxy/internal/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func profileCmd(t *testing.T, endpoint, settings string, args ...string) *exec.Cmd {
	t.Helper()
	home := t.TempDir()
	dir := filepath.Join(home, ".punt-labs", "mcp-proxy")
	require.NoError(t, os.MkdirAll(dir, 0o700))
	body := fmt.Sprintf("[sample]\nversion=1\ntransport=\"websocket\"\nurl=%q\n%s\n", endpoint, settings)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "sample.toml"), []byte(body), 0o600))
	// A cold Go build is not part of the hook's execution deadline.
	bin := binaryPath(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, bin, append([]string{"--config", "sample", "--profile-version", "1"}, args...)...)
	cmd.Dir = home
	cmd.Env = append(declare(runtimeEnv(home), "alpha", "321"), "MCP_PROXY_TOKEN=", "CLAUDE_PLUGIN_ROOT=/opt/my plugin", "CLAUDE_CODE_USE_VERTEX=yes", "ANTHROPIC_API_KEY=private-canary")
	return cmd
}

const staticWS = `discovery="static"
auth="none"
hooks="websocket"
`

const mapped = `harness="claude"
session_header="X-Example-Session"
run_header="X-Example-Run"
cwd_header="X-Example-Cwd"
plugin_root_header="X-Example-Root"
channel_flags_header="X-Example-Flags"`

func TestOpaqueHookInput(t *testing.T) {
	for _, body := range []string{" ", `[1]`, `"value"`, `true`} {
		t.Run(body, func(t *testing.T) {
			d := testutil.NewMockDaemon()
			defer d.Close()
			cmd := profileCmd(t, d.URL(), staticWS+mapped, "--hook", "Stop")
			cmd.Stdin = strings.NewReader(body)
			out, err := cmd.CombinedOutput()
			require.NoError(t, err, string(out))
			assert.Equal(t, "alpha", d.Header("X-Example-Session"))
		})
	}
}

func TestProfileAdapter(t *testing.T) {
	for _, tc := range []struct {
		name, settings string
		hook, refuse   bool
	}{
		{"MCP ignores inherited PID", mapped, false, false},
		{"hook context", mapped, true, false},
		{"body fallback", mapped, true, false},
		{"conflicting session", mapped, true, true},
		{"no harness", `harness="none"`, false, false},
		{"no hook identity", `harness="none"`, true, false},
		{"missing session", mapped, false, true},
		{"collision", mapped + "\n", false, true},
		{"reserved", strings.Replace(mapped, "X-Example-Session", "Authorization", 1), false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := testutil.NewMockDaemon()
			defer d.Close()
			var args []string
			if tc.hook {
				args = []string{"--hook", "SessionStart"}
			}
			settings := tc.settings
			if tc.name == "collision" {
				settings = strings.Replace(settings, "X-Example-Run", "x-example-session", 1)
			}
			cmd := profileCmd(t, d.URL(), staticWS+settings, args...)
			if tc.name == "missing session" {
				cmd.Env = declare(cmd.Env, "", "321")
			}
			if tc.name == "body fallback" {
				cmd.Env = declare(cmd.Env, "", "321")
			}
			if tc.name == "conflicting session" {
				cmd.Env = declare(cmd.Env, "other", "321")
			}
			var out []byte
			var err error
			if tc.hook {
				cmd.Stdin = strings.NewReader(`{"session_id":"alpha","agent_id":"child"}`)
				out, err = cmd.CombinedOutput()
			} else if tc.refuse {
				out, err = cmd.CombinedOutput()
			} else {
				input, pipeErr := cmd.StdinPipe()
				require.NoError(t, pipeErr)
				buf := &testutil.SafeBuffer{}
				cmd.Stdout = buf
				require.NoError(t, cmd.Start())
				_, pipeErr = fmt.Fprintln(input, `{"jsonrpc":"2.0","id":1,"method":"ping"}`)
				require.NoError(t, pipeErr)
				require.True(t, waitForLines(buf, 1, 5*time.Second))
				require.NoError(t, input.Close())
				err = cmd.Wait()
				out = []byte(buf.String())
			}
			if tc.refuse {
				require.Error(t, err)
				assert.Empty(t, d.Queries())
				return
			}
			require.NoError(t, err, string(out))
			require.Len(t, d.Queries(), 1)
			assert.Empty(t, d.Queries()[0])
			assert.NotContains(t, string(out), "private-canary")
			if settings == mapped {
				assert.Equal(t, "alpha", d.Header("X-Example-Session"))
				assert.Equal(t, cmd.Dir, d.Header("X-Example-Cwd"))
				if tc.hook {
					assert.Equal(t, "321", d.Header("X-Example-Run"))
					assert.Equal(t, "/opt/my%20plugin", d.Header("X-Example-Root"))
					assert.Contains(t, d.Header("X-Example-Flags"), "CLAUDE_CODE_USE_VERTEX")
					return
				}
			}
			assert.Empty(t, d.Header("X-Example-Run"))
			assert.Empty(t, d.Header("X-Example-Root"))
		})
	}
}
