package main

import (
	"testing"

	"github.com/punt-labs/mcp-proxy/internal/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCredentialsSeparateRotationFromSlowProbe(t *testing.T) {
	const url = "ws://127.0.0.1:18000/mcp"
	profile := func(value string) config.Profile {
		return config.Profile{URL: url, Headers: map[string]string{"Authorization": value}}
	}
	initial := profile("Bearer first")
	p := proxyCredentials{name: "daemon", url: url, profile: initial, headers: initial.Headers}
	require.True(t, p.suspend())
	assert.Empty(t, p.profile.Headers["Authorization"])
	assert.Empty(t, p.headers["Authorization"])
	assert.ErrorIs(t, p.replace(initial, true), errUnchanged)
	require.NoError(t, p.replace(initial, false))
	require.NoError(t, p.replace(profile("Bearer second"), true))
	require.True(t, p.suspend())
	assert.Empty(t, p.headers["Authorization"])
	for _, value := range []string{"Bearer second", "bearer  second"} {
		assert.ErrorIs(t, p.replace(profile(value), true), errUnchanged)
		assert.NoError(t, p.replace(profile(value), false))
	}
	assert.ErrorIs(t, p.replace(initial, true), errUnchanged)
	assert.ErrorIs(t, p.replace(profile("bearer  first"), true), errUnchanged)
	assert.NoError(t, p.replace(initial, false), "scheduled grant probes can reuse a denied token")
	assert.NoError(t, p.replace(profile("Bearer third"), true), "new credentials still qualify for fast rotation")
	assert.Error(t, p.replace(profile(""), false))
	duplicate := profile("Bearer third")
	duplicate.Headers["authorization"] = "Bearer second"
	assert.Error(t, p.replace(duplicate, false))
	for _, rotated := range []bool{false, true} {
		other := profile("Bearer third")
		other.URL = "ws://127.0.0.1:19000/mcp"
		assert.Error(t, p.replace(other, rotated))
		other = profile("Bearer third")
		other.CACert = "another.pem"
		assert.Error(t, p.replace(other, rotated))
		other = profile("Bearer third")
		other.Headers["X-Route"] = "other"
		assert.Error(t, p.replace(other, rotated))
	}
}
