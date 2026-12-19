package config

import (
	"testing"
	"time"

	"github.com/punt-labs/mcp-proxy/internal/session"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestProfileEndpoints(t *testing.T) {
	for _, tc := range []struct {
		url, auth, ca string
		valid         bool
	}{
		{"ws://127.0.0.1:1234/rpc", "none", "", true},
		{"ws://[::1]/rpc", "none", "", true},
		{"wss://example.org/mcp", "bearer", "/certificates/authority.pem", true},
		{"ws://example.org/mcp", "bearer", "", false},
		{"wss://example.org/mcp", "none", "", false},
		{"wss://example.org/mcp", "bearer", "relative.pem", false},
		{"ws://127.0.0.1/mcp", "bearer", "/ignored.pem", false},
		{"ws://127.0.0.1:65536/mcp", "bearer", "", false},
		{"ws://127.0.0.1:0/mcp", "bearer", "", false},
		{"ws://127.0.0.1/mcp?session_key=secret", "none", "", false},
		{"wss://user:secret@example.org/mcp", "bearer", "", false},
		{"https://example.org/mcp", "bearer", "", false},
		{"", "none", "", false},
	} {
		t.Run(tc.url, func(t *testing.T) {
			timeout := "12s"
			m := manifest{Version: 1, Discovery: "static", Transport: "websocket", Adapter: session.Adapter{Harness: "claude"}, Hooks: "disabled", Auth: tc.auth, URL: tc.url, CACert: tc.ca, RequestTimeout: &timeout}
			p, err := m.resolve()
			if !tc.valid {
				var refused *ProfileError
				require.ErrorAs(t, err, &refused)
				assert.NotContains(t, err.Error(), "secret")
				return
			}
			require.NoError(t, err)
			assert.Equal(t, 12*time.Second, p.RequestTimeout)
			lookup := func(string) (string, bool) { return "ambient", true }
			require.ErrorContains(t, p.ValidateInvocation(false, true, lookup), "disabled")
			if tc.auth == "none" {
				require.ErrorContains(t, p.ValidateInvocation(false, false, lookup), "unset")
			}
		})
	}
}
