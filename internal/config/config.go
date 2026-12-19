// Package config loads profile-based configuration from
// ~/.punt-labs/mcp-proxy/<profile>.toml.
package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/punt-labs/mcp-proxy/internal/session"
)

// validProfile matches safe profile names: letters, digits, hyphens, underscores.
// Dotted names and path separators are not allowed.
var validProfile = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// DefaultURL is the fallback daemon URL when no config or URL is provided.
const DefaultURL = "ws://localhost:8420/mcp"

// Profile holds the resolved configuration for a named profile.
type Profile struct {
	HookPath     string
	HookMode     string
	RunDirectory RunDirectory
	Adapter      session.Adapter
	// Version is zero for the original unversioned profile format.
	Version int
	Auth    string
	Hooks   string
	// LocalBiff selects daemon discovery only in the absence of biff.toml.
	LocalBiff bool
	// URL is the WebSocket target for the daemon. Empty means use DefaultURL.
	URL string
	// Headers are additional HTTP headers to send on the WebSocket upgrade.
	Headers map[string]string
	// CACert is the path to a PEM-encoded CA certificate used to verify
	// TLS connections. Empty means use the system certificate pool.
	CACert string
	// RequestTimeout is how long a message waits for an unreachable daemon
	// before it is answered with an error. Zero means the key was absent.
	RequestTimeout time.Duration
}

// Telemetry holds user-owned settings separate from generated daemon profiles.
type Telemetry struct {
	Disabled      bool `toml:"disabled"`
	RetentionDays int  `toml:"retention_days"`
}

// LoadTelemetry reads optional settings from ~/.punt-labs/mcp-proxy/telemetry.conf.
func LoadTelemetry() (Telemetry, error) {
	path, err := configPath("telemetry.conf")
	if err != nil {
		return Telemetry{}, fmt.Errorf("resolving telemetry settings path: %w", err)
	}
	var settings Telemetry
	meta, err := toml.DecodeFile(path, &settings)
	if errors.Is(err, os.ErrNotExist) {
		return Telemetry{}, nil
	}
	if err != nil {
		return Telemetry{}, fmt.Errorf("loading telemetry settings: %w", err)
	}
	if len(meta.Undecoded()) != 0 {
		return Telemetry{}, errors.New("unknown telemetry settings")
	}
	for _, key := range meta.Keys() {
		if len(key) == 1 && strings.EqualFold(key[0], "retention_days") &&
			(settings.RetentionDays < 1 || settings.RetentionDays > 3650) {
			return Telemetry{}, errors.New("telemetry retention must be between 1 and 3650 days")
		}
	}
	return settings, nil
}

// InsecurePermissionsError is returned when the config file has permissions
// that allow group or other access (any bit beyond owner read/write is set).
type InsecurePermissionsError struct {
	Path string
	Mode os.FileMode
}

func (e *InsecurePermissionsError) Error() string {
	return fmt.Sprintf("config file has insecure permissions (%04o, permissions must be 0600 or more restrictive): %s", e.Mode, e.Path)
}

// Load reads the profile from ~/.punt-labs/mcp-proxy/<profile>.toml.
//
// If the file does not exist, or contains no [<profile>] section, the returned
// Profile has an empty URL (caller should fall back to DefaultURL).
//
// If the file exists but has permissions wider than 0600, an
// InsecurePermissionsError is returned.
func Load(profile string) (Profile, error) {
	return load(profile, false)
}

// LoadVersioned requires a file and a versioned section. It never selects
// implicit discovery or a default endpoint, even for a known legacy name.
func LoadVersioned(profile string) (Profile, error) {
	return load(profile, true)
}

func load(profile string, required bool) (Profile, error) {
	if !validProfile.MatchString(profile) {
		return Profile{}, fmt.Errorf("invalid profile name %q: only letters, digits, hyphens, and underscores are allowed", profile)
	}

	path, err := configPath(profile + ".toml")
	if err != nil {
		return Profile{}, fmt.Errorf("resolving config path: %w", err)
	}

	// Open once; stat on the fd to eliminate TOCTOU between permission check
	// and read. filepath.Clean normalizes the path we constructed from the
	// validated profile name (see validProfile above) and the resolved home
	// directory; the input can never traverse outside ~/.punt-labs/mcp-proxy.
	f, err := os.Open(filepath.Clean(path))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			if required {
				return Profile{}, &ProfileError{Problem: "profile is required"}
			}
			return Profile{LocalBiff: profile == "biff"}, nil
		}
		return Profile{}, fmt.Errorf("open %s: %w", path, err)
	}
	defer func() { _ = f.Close() }() // read-only; close error is uninteresting

	info, err := f.Stat()
	if err != nil {
		return Profile{}, fmt.Errorf("stat %s: %w", path, err)
	}

	if !info.Mode().IsRegular() {
		return Profile{}, fmt.Errorf("config path is not a regular file: %s", path)
	}

	if perm := info.Mode().Perm(); perm&^0o600 != 0 {
		return Profile{}, &InsecurePermissionsError{Path: tilde(path), Mode: perm}
	}

	var raw map[string]toml.Primitive
	meta, err := toml.NewDecoder(f).Decode(&raw)
	if err != nil {
		// TOML diagnostics may quote a credential from the input.
		return Profile{}, &ProfileError{Problem: "parsing profile: invalid TOML"}
	}
	if required || !legacyShape(meta) {
		if !private(info, 0o600) {
			return Profile{}, &ProfileError{Problem: "profile must be owned by the current user"}
		}
		return decodeVersioned(profile, raw, meta)
	}

	prim, ok := raw[profile]
	if !ok {
		// Section absent — silent fallback.
		return Profile{}, nil
	}

	// Decode the section directly into Profile.
	type wireProfile struct {
		URL            string            `toml:"url"`
		Headers        map[string]string `toml:"headers"`
		CACert         string            `toml:"ca_cert"`
		RequestTimeout *string           `toml:"request_timeout"`
	}
	var wp wireProfile
	if err := meta.PrimitiveDecode(prim, &wp); err != nil {
		return Profile{}, fmt.Errorf("decoding [%s] section: %w", profile, err)
	}

	p := Profile{URL: wp.URL, Headers: wp.Headers, CACert: wp.CACert}
	// A pointer tells an omitted key from an explicit empty string, which is
	// invalid like any other bad value.
	if wp.RequestTimeout != nil {
		d, err := time.ParseDuration(*wp.RequestTimeout)
		if err != nil || d <= 0 {
			return Profile{}, fmt.Errorf("[%s] request_timeout must be a positive duration such as \"30s\"", profile)
		}
		p.RequestTimeout = d
	}
	return p, nil
}

func configPath(filename string) (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".punt-labs", "mcp-proxy", filename), nil
}

// tilde replaces the home directory prefix with "~" for display in error
// messages.
func tilde(path string) string {
	home, err := os.UserHomeDir()
	if err != nil {
		return path
	}
	rel, err := filepath.Rel(home, path)
	if err != nil {
		return path
	}
	return "~/" + rel
}
