//go:build e2e

package e2e_test

import (
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestNativeInstall(t *testing.T) {
	asset := "mcp-proxy-" + runtime.GOOS + "-" + runtime.GOARCH
	binary := []byte("#!/bin/sh\necho 'mcp-proxy 0.7.0'\n")
	line := fmt.Sprintf("%x  %s", sha256.Sum256(binary), asset)
	for _, script := range []string{"install", "install.sh"} {
		for _, tc := range []struct {
			name, manifest string
			valid          bool
		}{
			{"valid", line, true},
			{"suffix", line + ".bak", false},
			{"duplicate", line + "\n" + line, false},
			{"mismatch", fmt.Sprintf("%064d  %s", 0, asset), false},
		} {
			t.Run(script+"/"+tc.name, func(t *testing.T) {
				home := t.TempDir()
				write := func(name, data string) {
					require.NoError(t, os.WriteFile(filepath.Join(home, name), []byte(data), 0o755))
				}
				write(asset, string(binary))
				write("checksums.txt", tc.manifest+"\n")
				write("curl", `#!/bin/sh
base=https://github.com/punt-labs/mcp-proxy/releases/download/v0.7.0
case "$2" in
  "$base/$ASSET"|"$base/checksums.txt") cp "$HOME/${2##*/}" "$4" ;;
  *) echo "unexpected download: $2" >&2; exit 1 ;;
esac
`)
				bin := filepath.Join(home, ".local", "bin", "mcp-proxy")
				require.NoError(t, os.MkdirAll(filepath.Dir(bin), 0o755))
				write(".local/bin/mcp-proxy", "previous")
				cmd := exec.CommandContext(t.Context(), "sh", "../../"+script)
				cmd.Env = []string{"HOME=" + home, "PATH=" + home + ":/usr/bin:/bin", "ASSET=" + asset}
				out, err := cmd.CombinedOutput()
				installed, readErr := os.ReadFile(bin)
				require.NoError(t, readErr)
				if tc.valid {
					require.NoError(t, err, "%s", out)
					require.Equal(t, binary, installed)
				} else {
					require.Error(t, err)
					require.Contains(t, string(out), "checksum")
					require.Equal(t, "previous", string(installed))
				}
			})
		}
	}
}
