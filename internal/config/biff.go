package config

import (
	"context"
	"fmt"
	"os"

	"github.com/punt-labs/mcp-proxy/internal/session"
)

// LoadBiff keeps unversioned launchers working until their profile is installed.
func LoadBiff() (Local, error) {
	return (RunDirectory{Directory: ".punt-labs/biff/run", TokenFile: "serve.token", PortFile: "serve.port", Namespace: "biffd", ChallengePath: "/auth/challenge", BindPath: "/auth/bind", HealthPath: "/health"}).open("8424")
}

// MCPURL is the legacy upgrade endpoint.
func (b Local) MCPURL() string { return b.URL("ws", "/mcp") }

// HooksURL returns the loopback hook endpoint prefix.
func (b Local) HooksURL() string { return fmt.Sprintf("http://127.0.0.1:%d/hooks/", b.port) }

// Headers obtains a one-use bearer for a single POST or WebSocket upgrade.
func (b Local) Headers(ctx context.Context, id session.Identity) (map[string]string, error) {
	cwd, err := os.Getwd()
	if err != nil {
		return nil, fmt.Errorf("resolving Biff working directory: %w", err)
	}
	binding, err := b.bind(ctx)
	if err != nil {
		return nil, fmt.Errorf("authenticating Biff daemon: %w", err)
	}
	h := map[string]string{
		"Authorization": "Bearer " + binding,
		"X-Biff-Cwd":    cwd,
		"X-Request-ID":  randomHex(),
	}
	if id.Session != "" {
		h["X-Biff-Session"] = id.Session
	}
	if id.Run != "" {
		h["X-Biff-Run"] = id.Run
	}
	return h, nil
}
