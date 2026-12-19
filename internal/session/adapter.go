package session

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"regexp"
	"strings"
)

// Adapter selects the caller facts a harness may supply. Unmapped Claude
// profiles keep the original query parameters. Other hosts opt out explicitly.
type Adapter struct {
	Harness      string `toml:"harness"`
	Session      string `toml:"session_header"`
	Run          string `toml:"run_header"`
	Cwd          string `toml:"cwd_header"`
	PluginRoot   string `toml:"plugin_root_header"`
	ChannelFlags string `toml:"channel_flags_header"`
}

var fieldName = regexp.MustCompile(`^x-[a-z0-9]+(-[a-z0-9]+)*$`)

// Validate rejects control headers and case-insensitive collisions.
func (a Adapter) Validate() error {
	if a.Harness != "claude" && a.Harness != "none" {
		return errors.New("unsupported harness")
	}
	seen := map[string]bool{"x-request-id": true, "x-real-ip": true, "x-http-method-override": true}
	for _, field := range []string{a.Session, a.Run, a.Cwd, a.PluginRoot, a.ChannelFlags} {
		if field == "" {
			continue
		}
		name := strings.ToLower(field)
		if a.Harness != "claude" || a.Session == "" || len(name) > 96 || !fieldName.MatchString(name) || seen[name] || strings.HasPrefix(name, "x-forwarded-") {
			return errors.New("invalid or conflicting harness header")
		}
		seen[name] = true
	}
	return nil
}

// Resolve returns either query parameters or mapped headers, never both.
// The hook body remains untouched, including any subagent metadata.
func (a Adapter) Resolve(event string, payload []byte, lookup func(string) (string, bool), log *slog.Logger) (Identity, map[string]string, error) {
	if a.Harness == "none" {
		return Identity{}, nil, nil
	}
	var id Identity
	if event == "" {
		id = ProxyFromEnv(lookup, log)
	} else {
		id = HookFromEnv(lookup, log)
	}
	if a.Session == "" {
		return id, nil, nil
	}
	if event != "" {
		var err error
		id, err = HookIdentity(id, payload)
		if err != nil {
			return Identity{}, nil, err
		}
	}
	if id.Session == "" || strings.TrimSpace(id.Session) != id.Session {
		return Identity{}, nil, errors.New("missing or invalid declared session")
	}
	headers := map[string]string{a.Session: id.Session}
	if a.Run != "" && id.Run != "" {
		if strings.TrimSpace(id.Run) != id.Run {
			return Identity{}, nil, errors.New("invalid declared run")
		}
		headers[a.Run] = id.Run
	}
	if a.Cwd != "" {
		cwd, err := os.Getwd()
		if err != nil {
			return Identity{}, nil, fmt.Errorf("resolving working directory: %w", err)
		}
		headers[a.Cwd] = cwd
	}
	a.Startup(headers, event, lookup)
	return Identity{}, headers, nil
}

// HookIdentity allows a valid body to supply an omitted session. Never
// combine two different session declarations into one forwarded request.
func HookIdentity(id Identity, payload []byte) (Identity, error) {
	var fields struct {
		Session string `json:"session_id"`
	}
	if bytes.HasPrefix(bytes.TrimSpace(payload), []byte("{")) {
		if err := json.Unmarshal(payload, &fields); err != nil {
			return Identity{}, fmt.Errorf("invalid hook identity payload: %w", err)
		}
	}
	if fields.Session != "" {
		if !usable(fields.Session) || (id.Session != "" && id.Session != fields.Session) {
			return Identity{}, errors.New("conflicting or invalid hook session")
		}
		id.Session = fields.Session
	}
	return id, nil
}

// Startup forwards names of enabled switches only, never their values.
func (a Adapter) Startup(headers map[string]string, event string, lookup func(string) (string, bool)) {
	if a.Harness != "claude" || (event != "session-start" && event != "session-resume" && event != "SessionStart") {
		return
	}
	if a.ChannelFlags != "" {
		var flags []string
		for _, name := range []string{"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC", "DISABLE_GROWTHBOOK", "DISABLE_TELEMETRY", "CLAUDE_CODE_DISABLE_FEATURE_FLAGS", "CLAUDE_CODE_USE_BEDROCK", "CLAUDE_CODE_USE_VERTEX", "CLAUDE_CODE_USE_FOUNDRY"} {
			v, _ := lookup(name)
			switch strings.ToLower(strings.TrimSpace(v)) {
			case "1", "true", "yes", "on":
				flags = append(flags, name)
			}
		}
		headers[a.ChannelFlags] = strings.Join(flags, ",")
	}
	if a.PluginRoot != "" {
		if root, ok := lookup("CLAUDE_PLUGIN_ROOT"); ok && root != "" {
			headers[a.PluginRoot] = (&url.URL{Path: root}).EscapedPath()
		}
	}
}
