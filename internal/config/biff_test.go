package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/punt-labs/mcp-proxy/internal/session"
)

func TestBiffHealthDiscoveryWithoutWorkingDirectory(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	run := filepath.Join(home, ".punt-labs", "biff", "run")
	require.NoError(t, os.MkdirAll(run, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(run, "serve.token"), []byte(strings.Repeat("a", 43)), 0o600))
	work := t.TempDir()
	t.Chdir(work)
	require.NoError(t, os.Remove(work))
	profile, err := LoadBiff()
	require.NoError(t, err)
	_, err = profile.Headers(t.Context(), session.Identity{})
	require.ErrorContains(t, err, "working directory")
}
