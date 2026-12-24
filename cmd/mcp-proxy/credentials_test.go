package main

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/punt-labs/mcp-proxy/internal/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCredentialsRejectRollback(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	dir := filepath.Join(home, ".punt-labs", "mcp-proxy")
	require.NoError(t, os.MkdirAll(dir, 0o700))
	const url = "ws://127.0.0.1:18000/mcp"
	profile := func(value string) {
		t.Helper()
		text := fmt.Sprintf("[daemon]\nurl=%q\n[daemon.headers]\nAuthorization=%q\n", url, value)
		require.NoError(t, os.WriteFile(filepath.Join(dir, "daemon.toml"), []byte(text), 0o600))
	}
	profile("Bearer first")
	initial, err := config.Load("daemon")
	require.NoError(t, err)
	p := proxyCredentials{name: "daemon", url: url, profile: initial, headers: initial.Headers}
	require.True(t, p.suspend())
	profile("Bearer second")
	_, _, err = p.prepare(t.Context())
	require.NoError(t, err)
	require.True(t, p.suspend())
	for _, value := range []string{"Bearer first", "Bearer second", "bearer  first", ""} {
		profile(value)
		_, _, err := p.prepare(t.Context())
		assert.ErrorIs(t, err, errUnchanged)
	}
}
