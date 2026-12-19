//go:build e2e

package e2e_test

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/punt-labs/mcp-proxy/internal/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestVersionedProfile(t *testing.T) {
	bin := binaryPath(t)
	for _, tc := range []struct {
		name, change, token, want string
	}{
		{"offline", "", "", "profile v1: ok"},
		{"missing", "", "", "profile is required"},
		{"unknown", "typo = 1", "", "unknown"},
		{"secret", `token = "private-canary"`, "", "unknown"},
		{"wrong-version", "", "", "unsupported profile version"},
		{"mixed-case", "", "private-canary", "unknown profile field"},
		{"missing-version", "", "private-canary", "unknown profile field"},
		{"wrong-section", "", "private-canary", "matching profile is required"},
		{"no-token", "", "", "MCP_PROXY_TOKEN"},
		{"unsupported", "", "", "auth"},
		{"override", "", "private-canary", "URL override"},
		{"bearer", "", "private-canary", "mcp-proxy: ok"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := testutil.NewMockDaemon()
			defer d.Close()
			home := t.TempDir()
			dir := filepath.Join(home, ".punt-labs", "mcp-proxy")
			require.NoError(t, os.MkdirAll(dir, 0o700))
			body := fmt.Sprintf(`[unfamiliar]
version = 1
discovery = "static"
transport = "websocket"
auth = "bearer"
harness = "claude"
hooks = "websocket"
url = %q
%s`, d.URL(), tc.change)
			args := []string{"--config", "unfamiliar", "--profile-version", "1", "--health"}
			switch tc.name {
			case "offline":
				args = []string{"--config", "unfamiliar", "--check-config"}
			case "wrong-version":
				body = strings.Replace(body, "version = 1", "version = 9", 1)
			case "mixed-case", "missing-version", "wrong-section":
				args = []string{"--config", "unfamiliar", "--health"}
				switch tc.name {
				case "mixed-case":
					body = strings.Replace(body, "version", "Version", 1)
				case "missing-version":
					body = strings.Replace(body, "version = 1", "versoin = 1", 1)
				case "wrong-section":
					body = strings.Replace(body, "[unfamiliar]", "[another]", 1)
				}
			case "unsupported":
				body = strings.Replace(body, "bearer", "invalid", 1)
			case "override":
				args = append(args, d.URL())
			}
			if tc.name != "missing" {
				require.NoError(t, os.WriteFile(filepath.Join(dir, "unfamiliar.toml"), []byte(body), 0o600))
			}
			cmd := exec.CommandContext(t.Context(), bin, args...)
			cmd.Env = append(runtimeEnv(home), "MCP_PROXY_TOKEN="+tc.token)
			out, err := cmd.CombinedOutput()
			assert.NotContains(t, string(out), "private-canary")
			assert.Contains(t, string(out), tc.want)
			if tc.name == "bearer" {
				require.NoError(t, err)
				assert.Equal(t, "Bearer private-canary", d.AuthHeader())
				return
			}
			assert.Empty(t, d.Queries())
			if tc.name == "offline" {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
		})
	}
}
