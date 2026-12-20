package config

import (
	"net/netip"
	"net/url"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/punt-labs/mcp-proxy/internal/session"
)

// ProfileError describes a configuration refusal without quoting input values.
type ProfileError struct{ Problem string }

func (e *ProfileError) Error() string { return e.Problem }

type manifest struct {
	HookPath string `toml:"hook_path"`
	HookMode string `toml:"hook_mode"`
	RunDirectory
	Version   int    `toml:"version"`
	Discovery string `toml:"discovery"`
	Transport string `toml:"transport"`
	session.Adapter
	Hooks          string  `toml:"hooks"`
	Auth           string  `toml:"auth"`
	URL            string  `toml:"url"`
	CACert         string  `toml:"ca_cert"`
	RequestTimeout *string `toml:"request_timeout"`
}

// Only the original schema can enter the permissive decoder. A malformed
// version or misplaced capability must never disable endpoint validation.
func legacyShape(meta toml.MetaData) bool {
	for _, key := range meta.Keys() {
		if len(key) == 1 {
			if meta.Type(key...) != "Hash" {
				return false
			}
			continue
		}
		switch strings.ToLower(key[1]) {
		case "url", "headers", "ca_cert", "request_timeout":
		default:
			return false
		}
	}
	return true
}

func decodeVersioned(profile string, raw map[string]toml.Primitive, meta toml.MetaData) (Profile, error) {
	section, ok := raw[profile]
	if !ok || len(raw) != 1 {
		return Profile{}, &ProfileError{Problem: "exactly one matching profile is required"}
	}
	var m manifest
	if err := meta.PrimitiveDecode(section, &m); err != nil {
		return Profile{}, &ProfileError{Problem: "invalid profile field type"}
	}
	for _, key := range meta.Keys() {
		if len(key) > 2 || (len(key) == 2 && key[1] != strings.ToLower(key[1])) {
			return Profile{}, &ProfileError{Problem: "unknown profile field"}
		}
	}
	if len(meta.Undecoded()) != 0 {
		return Profile{}, &ProfileError{Problem: "unknown profile field"}
	}
	return m.resolve()
}

func (m manifest) resolve() (Profile, error) {
	switch {
	case m.Version != 1:
		return Profile{}, &ProfileError{Problem: "unsupported profile version"}
	case m.Discovery != "static" && m.Discovery != "run-directory":
		return Profile{}, &ProfileError{Problem: "unsupported discovery strategy"}
	case m.Transport != "websocket" && m.Transport != "streamable-http":
		return Profile{}, &ProfileError{Problem: "unsupported MCP transport"}
	case m.Transport == "streamable-http" && (m.Discovery != "static" || m.Hooks != "disabled"):
		return Profile{}, &ProfileError{Problem: "Streamable HTTP requires static discovery and disabled hooks"}
	case m.Hooks != "websocket" && m.Hooks != "disabled" && m.Hooks != "http":
		return Profile{}, &ProfileError{Problem: "unsupported hook transport"}
	case m.Discovery == "static" && m.Auth != "bearer" && m.Auth != "none":
		return Profile{}, &ProfileError{Problem: "unsupported authentication scheme"}
	}
	if err := m.Validate(); err != nil {
		return Profile{}, &ProfileError{Problem: err.Error()}
	}
	if err := m.validateHooks(); err != nil {
		return Profile{}, err
	}
	if err := m.validateEndpoint(); err != nil {
		return Profile{}, err
	}
	p := Profile{RunDirectory: m.RunDirectory, Adapter: m.Adapter, Version: m.Version, Auth: m.Auth, Hooks: m.Hooks, URL: m.URL, CACert: m.CACert}
	p.HookPath = m.HookPath
	p.HookMode = m.HookMode
	if m.RequestTimeout != nil {
		d, err := time.ParseDuration(*m.RequestTimeout)
		if err != nil || d <= 0 {
			return Profile{}, &ProfileError{Problem: "request_timeout must be a positive duration"}
		}
		p.RequestTimeout = d
	}
	return p, nil
}

func (m manifest) validateHooks() error {
	if m.Hooks != "http" {
		if m.HookPath != "" || m.HookMode != "" {
			return &ProfileError{Problem: "HTTP hook settings require hooks=http"}
		}
		return nil
	}
	if m.HookMode != "" && m.HookMode != "wait" && m.HookMode != "async" {
		return &ProfileError{Problem: "invalid hook_mode"}
	}
	prefix, ok := strings.CutSuffix(m.HookPath, "/{event}")
	if !ok || !endpointPath.MatchString(prefix) {
		return &ProfileError{Problem: "hook_path must be an absolute path ending in /{event}"}
	}
	if m.Harness == "claude" && m.Session == "" {
		return &ProfileError{Problem: "Claude HTTP hooks require session_header"}
	}
	return nil
}

// The configured routing key is public and must have a single source. Do
// not permit arbitrary URL credentials or ambiguous percent-encoded aliases.
var staticRoute = regexp.MustCompile(`^session_key=[A-Za-z0-9._~-]{1,256}$`)

func (m manifest) validateEndpoint() error {
	if m.Discovery == "run-directory" {
		return m.validateLocal()
	}
	if m.RunDirectory != (RunDirectory{}) {
		return &ProfileError{Problem: "static profile cannot supply local discovery settings"}
	}
	plain, secure := "ws", "wss"
	if m.Transport == "streamable-http" {
		plain, secure = "http", "https"
	}
	u, err := url.Parse(m.URL)
	if err != nil || u.Hostname() == "" || (u.Scheme != plain && u.Scheme != secure) || u.User != nil || strings.Contains(m.URL, "#") || strings.HasSuffix(u.Host, ":") {
		return &ProfileError{Problem: "invalid " + m.Transport + " URL"}
	}
	if strings.Contains(m.URL, "?") && (m.Transport != "streamable-http" || m.Harness != "none" || !staticRoute.MatchString(u.RawQuery)) {
		return &ProfileError{Problem: "invalid or conflicting endpoint query"}
	}
	if port := u.Port(); port != "" {
		n, err := strconv.ParseUint(port, 10, 16)
		if err != nil || n == 0 {
			return &ProfileError{Problem: "invalid endpoint port"}
		}
	}
	ip, err := netip.ParseAddr(u.Hostname())
	if (err != nil || !ip.IsLoopback()) && (u.Scheme != secure || m.Auth == "none") {
		return &ProfileError{Problem: "remote endpoints require " + secure + " and authentication"}
	}
	if m.CACert != "" && (u.Scheme != secure || !filepath.IsAbs(m.CACert)) {
		return &ProfileError{Problem: "ca_cert requires " + secure + " and an absolute path"}
	}
	return nil
}

// StreamableHTTP identifies the disjoint schemes accepted only for this v1 transport.
func (p Profile) StreamableHTTP() bool {
	u, err := url.Parse(p.URL)
	return p.Version == 1 && err == nil && (u.Scheme == "http" || u.Scheme == "https")
}

// ValidateInvocation keeps a versioned profile's credentials tied to its endpoint.
func (p Profile) ValidateInvocation(override, hook bool, lookup func(string) (string, bool)) error {
	if override {
		return &ProfileError{Problem: "URL override forbidden for versioned profiles"}
	}
	if hook && p.Hooks == "disabled" {
		return &ProfileError{Problem: "hooks disabled by profile"}
	}
	token, _ := lookup("MCP_PROXY_TOKEN")
	if p.Auth == "bearer" && (strings.TrimSpace(token) == "" || strings.ContainsAny(token, " \t\r\n")) {
		return &ProfileError{Problem: "bearer authentication requires MCP_PROXY_TOKEN"}
	}
	if p.Auth == "none" && token != "" {
		return &ProfileError{Problem: "unset MCP_PROXY_TOKEN for unauthenticated profiles"}
	}
	return nil
}
