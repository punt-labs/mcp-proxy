package config_test

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/punt-labs/mcp-proxy/internal/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// writeConfig creates a temp TOML file at the expected profile path inside a
// temporary home directory and returns the home dir path.
func writeConfig(t *testing.T, profile, content string, mode os.FileMode) string {
	t.Helper()
	home := t.TempDir()
	dir := filepath.Join(home, ".punt-labs", "mcp-proxy")
	require.NoError(t, os.MkdirAll(dir, 0o700))
	path := filepath.Join(dir, profile+".toml")
	// Write with a safe default; umask cannot make it more permissive.
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	// Explicitly chmod so the requested mode is set regardless of umask.
	require.NoError(t, os.Chmod(path, mode))
	return home
}

// setHome overrides os.UserHomeDir by setting HOME (Unix) for the duration of
// the test. t.Setenv correctly restores or unsets HOME on cleanup even if it
// was originally unset.
func setHome(t *testing.T, home string) {
	t.Helper()
	t.Setenv("HOME", home)
}

func TestLoadTelemetry_Retention(t *testing.T) {
	for _, tc := range []struct {
		name, setting string
		want          int
		invalid       bool
	}{
		{name: "omitted"},
		{name: "zero", setting: "retention_days = 0", invalid: true},
		{name: "uppercase zero", setting: "RETENTION_DAYS = 0", invalid: true},
		{name: "mixed case above max", setting: "Retention_Days = 3651", invalid: true},
		{name: "uppercase minimum", setting: "RETENTION_DAYS = 1", want: 1},
		{name: "maximum", setting: "retention_days = 3650", want: 3650},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			dir := filepath.Join(home, ".punt-labs", "mcp-proxy")
			require.NoError(t, os.MkdirAll(dir, 0o700))
			require.NoError(t, os.WriteFile(filepath.Join(dir, "telemetry.conf"), []byte(tc.setting), 0o600))
			setHome(t, home)

			settings, err := config.LoadTelemetry()
			if tc.invalid {
				require.ErrorContains(t, err, "retention must be between")
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, settings.RetentionDays)
		})
	}
}

func TestLoad_FileNotFound_Fallback(t *testing.T) {
	// Point HOME at a fresh dir with no config file.
	setHome(t, t.TempDir())

	p, err := config.Load("quarry")
	require.NoError(t, err)
	assert.Empty(t, p.URL)
	assert.Nil(t, p.Headers)
}

func TestLoad_InsecurePermissions_Error(t *testing.T) {
	home := writeConfig(t, "quarry", `[quarry]
url = "ws://example.com/mcp"
`, 0o644)
	setHome(t, home)

	_, err := config.Load("quarry")
	require.Error(t, err)

	var permErr *config.InsecurePermissionsError
	require.ErrorAs(t, err, &permErr)
	assert.Contains(t, permErr.Error(), "insecure permissions")
	assert.Contains(t, permErr.Error(), "quarry.toml")
	assert.Contains(t, permErr.Error(), "permissions must be 0600 or more restrictive")
}

func TestLoad_MissingSection_Fallback(t *testing.T) {
	home := writeConfig(t, "quarry", `[other]
url = "ws://other.example.com/mcp"
`, 0o600)
	setHome(t, home)

	p, err := config.Load("quarry")
	require.NoError(t, err)
	assert.Empty(t, p.URL)
	assert.Nil(t, p.Headers)
}

func TestLoad_ValidFile_URLAndHeaders(t *testing.T) {
	home := writeConfig(t, "quarry", `[quarry]
url = "ws://okinos.user.home.lab:8420/mcp"

[quarry.headers]
Authorization = "Bearer test-token-123"
X-Custom = "hello"
`, 0o600)
	setHome(t, home)

	p, err := config.Load("quarry")
	require.NoError(t, err)
	assert.Equal(t, "ws://okinos.user.home.lab:8420/mcp", p.URL)
	require.NotNil(t, p.Headers)
	assert.Equal(t, "Bearer test-token-123", p.Headers["Authorization"])
	assert.Equal(t, "hello", p.Headers["X-Custom"])
}

func TestLoad_ValidFile_URLOnly(t *testing.T) {
	home := writeConfig(t, "myprofile", `[myprofile]
url = "ws://remote.host:9999/mcp"
`, 0o600)
	setHome(t, home)

	p, err := config.Load("myprofile")
	require.NoError(t, err)
	assert.Equal(t, "ws://remote.host:9999/mcp", p.URL)
	assert.Empty(t, p.Headers)
}

func TestLoad_MalformedTOML_Error(t *testing.T) {
	home := writeConfig(t, "quarry", `this is not valid TOML ][[[`, 0o600)
	setHome(t, home)

	_, err := config.Load("quarry")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "parsing")
}

func TestLoad_RestrictivePermissions_OK(t *testing.T) {
	// 0400 (owner read-only) is stricter than 0600 and must NOT be rejected.
	home := writeConfig(t, "quarry", `[quarry]
url = "ws://example.com/mcp"
`, 0o400)
	setHome(t, home)

	p, err := config.Load("quarry")
	require.NoError(t, err)
	assert.Equal(t, "ws://example.com/mcp", p.URL)
}

func TestLoad_InvalidProfileName_Error(t *testing.T) {
	setHome(t, t.TempDir())

	_, err := config.Load("../evil")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid profile name")
}

func TestInsecurePermissionsError_IsTyped(t *testing.T) {
	home := writeConfig(t, "q", `[q]
url = "ws://x/mcp"
`, 0o666)
	setHome(t, home)

	_, err := config.Load("q")
	require.Error(t, err)

	var permErr *config.InsecurePermissionsError
	assert.True(t, errors.As(err, &permErr))
}

func TestLoad_CACert_Present(t *testing.T) {
	home := writeConfig(t, "quarry", `[quarry]
url = "wss://example.com/mcp"
ca_cert = "/home/user/.punt-labs/mcp-proxy/quarry-ca.crt"
`, 0o600)
	setHome(t, home)

	p, err := config.Load("quarry")
	require.NoError(t, err)
	assert.Equal(t, "/home/user/.punt-labs/mcp-proxy/quarry-ca.crt", p.CACert)
}

func TestLoad_CACert_Absent(t *testing.T) {
	home := writeConfig(t, "quarry", `[quarry]
url = "ws://example.com/mcp"
`, 0o600)
	setHome(t, home)

	p, err := config.Load("quarry")
	require.NoError(t, err)
	assert.Empty(t, p.CACert)
}

func TestLoad_CACert_NonExistentPath_LoadedAsString(t *testing.T) {
	// Path validation is the transport's job; config only loads the string value.
	home := writeConfig(t, "quarry", `[quarry]
url = "wss://example.com/mcp"
ca_cert = "/does/not/exist/ca.crt"
`, 0o600)
	setHome(t, home)

	p, err := config.Load("quarry")
	require.NoError(t, err)
	assert.Equal(t, "/does/not/exist/ca.crt", p.CACert)
}

func TestLoad_RequestTimeout(t *testing.T) {
	tests := []struct {
		name    string
		body    string
		want    time.Duration
		wantErr string
	}{
		{"absent", `url = "ws://x/mcp"`, 0, ""},
		{"seconds", `request_timeout = "45s"`, 45 * time.Second, ""},
		{"minutes", `request_timeout = "2m"`, 2 * time.Minute, ""},
		{"zero", `request_timeout = "0s"`, 0, "request_timeout"},
		{"negative", `request_timeout = "-5s"`, 0, "request_timeout"},
		{"not a duration", `request_timeout = "soon"`, 0, "request_timeout"},
		{"not a string", `request_timeout = 30`, 0, "request_timeout"},
		{"empty", `request_timeout = ""`, 0, "request_timeout"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			setHome(t, writeConfig(t, "p", "[p]\n"+tt.body+"\n", 0o600))

			prof, err := config.Load("p")

			if tt.wantErr != "" {
				require.Error(t, err)
				assert.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, prof.RequestTimeout)
		})
	}
}
