//go:build e2e

// Black-box tests for the CLI surface added in the cobra migration
// (docs/cli-cobra.md §9). These invoke the compiled binary and assert
// on stdout, stderr, and exit codes — not on internal flag state.
package e2e_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/punt-labs/mcp-proxy/internal/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestCLI_E2E_Help pins the fix for the pre-migration bug where --help
// was treated as a URL positional and the reconnect loop entered.
func TestCLI_E2E_Help(t *testing.T) {
	bin := binaryPath(t)
	for _, argv := range [][]string{{"--help"}, {"-h"}} {
		t.Run(strings.Join(argv, " "), func(t *testing.T) {
			cmd := runtimeCommand(t, t.Context(), bin, argv...)
			var stdout, stderr testutil.SafeBuffer
			cmd.Stdout = &stdout
			cmd.Stderr = &stderr

			err := cmd.Run()
			assert.NoError(t, err, "stderr: %s", stderr.String())
			assert.Contains(t, stdout.String(), "Usage:")
		})
	}
}

// TestCLI_E2E_VersionFlag exercises `mcp-proxy --version`.
func TestCLI_E2E_VersionFlag(t *testing.T) {
	bin := binaryPath(t)
	cmd := runtimeCommand(t, t.Context(), bin, "--version")
	var stdout, stderr testutil.SafeBuffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	err := cmd.Run()
	require.NoError(t, err, "stderr: %s", stderr.String())

	matched, matchErr := regexp.MatchString(`^mcp-proxy \S+\n$`, stdout.String())
	require.NoError(t, matchErr)
	assert.True(t, matched, "unexpected --version output: %q", stdout.String())
}

// TestCLI_E2E_VersionSubcommand exercises `mcp-proxy version`.
func TestCLI_E2E_VersionSubcommand(t *testing.T) {
	bin := binaryPath(t)
	cmd := runtimeCommand(t, t.Context(), bin, "version")
	var stdout, stderr testutil.SafeBuffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	err := cmd.Run()
	require.NoError(t, err, "stderr: %s", stderr.String())

	matched, matchErr := regexp.MatchString(`^mcp-proxy \S+\n$`, stdout.String())
	require.NoError(t, matchErr)
	assert.True(t, matched, "unexpected `version` output: %q", stdout.String())
}

// TestCLI_E2E_UnknownFlag is the regression guard for the exit-code
// split. pflag errors are wrapped in *usageError via SetFlagErrorFunc,
// so the split rides on a single type assertion rather than a prefix
// list.
func TestCLI_E2E_UnknownFlag(t *testing.T) {
	bin := binaryPath(t)
	cmd := runtimeCommand(t, t.Context(), bin, "--nonsense")
	var stdout, stderr testutil.SafeBuffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	err := cmd.Run()
	require.Error(t, err)
	exitErr, ok := err.(*exec.ExitError)
	require.True(t, ok, "expected ExitError, got %T", err)
	assert.Equal(t, 2, exitErr.ExitCode())
	assert.Contains(t, stderr.String(), "unknown flag")
}

// TestCLI_E2E_CobraArgsErrors pins cobra's Args-predicate errors to
// exit 2. Without wrapping cobra.MaximumNArgs / cobra.NoArgs in
// *usageError at the source, each of these argv shapes wrongly exits 1.
func TestCLI_E2E_CobraArgsErrors(t *testing.T) {
	bin := binaryPath(t)
	tests := []struct {
		name    string
		argv    []string
		wantSub string
	}{
		{"root too many args", []string{"foo", "bar", "baz"}, "accepts at most"},
		{"version flag with extras", []string{"--version", "foo", "bar"}, "accepts at most"},
		{"version subcommand extra token", []string{"version", "extra-token"}, "unknown command"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cmd := runtimeCommand(t, t.Context(), bin, tc.argv...)
			var stdout, stderr testutil.SafeBuffer
			cmd.Stdout = &stdout
			cmd.Stderr = &stderr

			err := cmd.Run()
			require.Error(t, err)
			exitErr, ok := err.(*exec.ExitError)
			require.True(t, ok, "expected ExitError, got %T", err)
			assert.Equal(t, 2, exitErr.ExitCode(), "stderr: %s", stderr.String())
			assert.Contains(t, stderr.String(), tc.wantSub)
		})
	}
}

// TestCLI_E2E_EmptyHook is the regression guard for the empty-hook
// silent-bridge fallback: without the guard in dispatch, `--hook ""`
// parses cleanly, hookEvent is empty, none of the mode guards fire,
// and runProxy enters the reconnect loop against the daemon URL —
// the caller gets a long-running bridge instead of the exit-2 usage
// error they asked for.
func TestCLI_E2E_EmptyHook(t *testing.T) {
	bin := binaryPath(t)
	cmd := runtimeCommand(t, t.Context(), bin, "--hook", "", "ws://127.0.0.1:1")
	var stdout, stderr testutil.SafeBuffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	err := cmd.Run()
	require.Error(t, err)
	exitErr, ok := err.(*exec.ExitError)
	require.True(t, ok, "expected ExitError, got %T", err)
	assert.Equal(t, 2, exitErr.ExitCode(), "stderr: %s", stderr.String())
	assert.Contains(t, stderr.String(), "hook requires")
}

// TestCLI_E2E_FlagShapedValues is the regression guard for pflag's
// StringVar swallowing the following argv token — even when that token
// starts with '-'. Treat it as a usage error before loading the profile.
func TestCLI_E2E_FlagShapedValues(t *testing.T) {
	bin := binaryPath(t)
	tests := []struct {
		name    string
		argv    []string
		wantSub string
	}{
		{"config swallows help", []string{"--config", "--help"}, "--config requires"},
		{"config swallows health", []string{"--config", "--health"}, "--config requires"},
		{"hook swallows help", []string{"--hook", "--help", "ws://x"}, "--hook requires"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cmd := runtimeCommand(t, t.Context(), bin, tc.argv...)
			var stdout, stderr testutil.SafeBuffer
			cmd.Stdout = &stdout
			cmd.Stderr = &stderr

			err := cmd.Run()
			require.Error(t, err)
			exitErr, ok := err.(*exec.ExitError)
			require.True(t, ok, "expected ExitError, got %T", err)
			assert.Equal(t, 2, exitErr.ExitCode(), "stderr: %s", stderr.String())
			assert.Contains(t, stderr.String(), tc.wantSub)
		})
	}
}

func TestCLI_E2E_NamedProfile(t *testing.T) {
	bin := binaryPath(t)
	for _, tc := range []struct {
		name, body, want string
		positional       bool
	}{
		{"missing", "", "profile is required", false},
		{"missing with URL", "", "profile is required", true},
		{"wrong section", "[other]", "missing profile section", true},
		{"missing endpoint", "[sample]", "daemon URL required", false},
		{"legacy override", `[sample]
url="ws://invalid.invalid/mcp"`, "", true},
		{"legacy headers only", `[sample.headers]
X-Sample="present"`, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := testutil.NewMockDaemon()
			defer d.Close()
			home := t.TempDir()
			if tc.body != "" {
				dir := filepath.Join(home, ".punt-labs", "mcp-proxy")
				require.NoError(t, os.MkdirAll(dir, 0o700))
				require.NoError(t, os.WriteFile(filepath.Join(dir, "sample.toml"), []byte(tc.body), 0o600))
			}
			args := []string{"--config", "sample", "--health"}
			if tc.positional {
				args = append(args, d.URL())
			}
			cmd := runtimeCommand(t, t.Context(), bin, args...)
			cmd.Env = append(runtimeEnv(home), "MCP_PROXY_TOKEN=")
			out, err := cmd.CombinedOutput()
			if tc.want != "" {
				require.Error(t, err, string(out))
				assert.Equal(t, 1, cmd.ProcessState.ExitCode())
				assert.Contains(t, string(out), tc.want)
				assert.Zero(t, d.ConnCount())
				return
			}
			require.NoError(t, err, string(out))
			assert.Empty(t, d.AuthHeader())
			if strings.Contains(tc.body, "X-Sample") {
				assert.Equal(t, "present", d.Header("X-Sample"))
			}
		})
	}
}
