//go:build e2e

package e2e_test

import (
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/punt-labs/mcp-proxy/internal/config"
	"github.com/punt-labs/mcp-proxy/internal/session"
)

func TestHealthDiscoveryWithoutWorkingDirectory(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	run := filepath.Join(home, ".sample", "state")
	require.NoError(t, os.MkdirAll(run, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(run, "secret"), []byte(strings.Repeat("a", 43)), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(run, "listener"), []byte("9000"), 0o600))
	work := t.TempDir()
	t.Chdir(work)
	require.NoError(t, os.Remove(work))
	_, err := (config.RunDirectory{Directory: ".sample/state", TokenFile: "secret", PortFile: "listener"}).Discover()
	require.NoError(t, err)
	_, _, err = (session.Adapter{Harness: "claude", Session: "X-Example-Session", Cwd: "X-Example-Cwd"}).Resolve("", nil, func(key string) (string, bool) { return "active", key == session.SessionVar }, slog.Default())
	require.ErrorContains(t, err, "working directory")
}
