package main

import (
	"fmt"
	"testing"

	"github.com/punt-labs/mcp-proxy/internal/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRotationHistoryBoundAndRecovery(t *testing.T) {
	profile := func(i int) config.Profile {
		return config.Profile{URL: "ws://127.0.0.1/mcp", Headers: map[string]string{"Authorization": fmt.Sprintf("Bearer token-%d", i)}}
	}
	initial := profile(0)
	p := proxyCredentials{name: "daemon", url: initial.URL, profile: initial, headers: initial.Headers}
	for i := range maxRotationKeys + 2 {
		require.True(t, p.suspend())
		require.NoError(t, p.replace(profile(i+1), false))
	}
	assert.Len(t, p.denied, maxRotationKeys)
	assert.ErrorIs(t, p.replace(initial, true), errUnchanged)
	assert.NoError(t, p.replace(initial, false))
	p.restored()
	assert.Empty(t, p.denied)
	require.True(t, p.suspend())
	assert.NoError(t, p.replace(profile(1), true), "earlier suspension must not block a fresh rotation")
}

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
