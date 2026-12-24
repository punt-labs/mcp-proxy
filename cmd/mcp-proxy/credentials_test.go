package main

import (
	"testing"

	"github.com/punt-labs/mcp-proxy/internal/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCredentialsRejectRollback(t *testing.T) {
	const url = "ws://127.0.0.1:18000/mcp"
	profile := func(value string) config.Profile {
		return config.Profile{URL: url, Headers: map[string]string{"Authorization": value}}
	}
	initial := profile("Bearer first")
	p := proxyCredentials{name: "daemon", url: url, profile: initial, headers: initial.Headers}
	require.True(t, p.suspend())
	require.NoError(t, p.replace(profile("Bearer second")))
	require.True(t, p.suspend())
	for _, value := range []string{"Bearer first", "Bearer second", "bearer  first"} {
		assert.ErrorIs(t, p.replace(profile(value)), errUnchanged)
	}
	assert.Error(t, p.replace(profile("")))
	duplicate := profile("Bearer third")
	duplicate.Headers["authorization"] = "Bearer second"
	assert.Error(t, p.replace(duplicate))
}
