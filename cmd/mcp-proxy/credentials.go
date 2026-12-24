package main

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"

	"github.com/punt-labs/mcp-proxy/internal/config"
)

// proxyCredentials belongs to one stdio session. The reconnect loop calls
// suspend only after the failed dial or connection has finished.
type proxyCredentials struct {
	name, url        string
	profile          config.Profile
	headers          map[string]string
	current, refused config.Local
	refusedHeader    string
}

var errUnchanged = errors.New("waiting for replacement credentials")

func (p *proxyCredentials) suspend() bool {
	if p.profile.Auth == "challenge-response" {
		p.refused = p.current
		return true
	}
	// Never load a new credential for a positional URL override. Versioned
	// static profiles can only use the process's inherited environment.
	if p.name == "" || p.profile.Version != 0 || p.url != p.profile.URL {
		return false
	}
	p.refusedHeader, _ = authorization(p.headers)
	return p.refusedHeader != ""
}

func (p *proxyCredentials) prepare(ctx context.Context) (string, map[string]string, error) {
	if p.profile.Auth == "challenge-response" {
		local, err := p.profile.RunDirectory.Discover()
		if err != nil {
			return "", nil, err
		}
		if local.SameCredential(p.refused) {
			return "", nil, errUnchanged
		}
		p.current = local
		h, err := local.Authorize(ctx, p.headers)
		return local.URL("ws", p.profile.URL), h, err
	}
	if p.refusedHeader != "" {
		fresh, err := config.Load(p.name)
		if err != nil {
			return "", nil, fmt.Errorf("reloading credential: %w", err)
		}
		// Ignore changes to unrelated settings. A different destination, CA
		// or routing header must never receive this session's traffic.
		value, rest := authorization(fresh.Headers)
		_, original := authorization(p.profile.Headers)
		if fresh.Version != 0 || fresh.URL != p.url || fresh.CACert != p.profile.CACert ||
			!maps.Equal(original, rest) || value == "" || value == p.refusedHeader {
			return "", nil, errUnchanged
		}
		p.headers = fresh.Headers
	}
	return p.url, p.headers, nil
}

// Reject ambiguous case variants instead of picking a credential by map order.
func authorization(headers map[string]string) (string, map[string]string) {
	rest := maps.Clone(headers)
	var value string
	for k, v := range headers {
		if strings.EqualFold(k, "Authorization") {
			if value != "" || strings.TrimSpace(v) == "" || strings.ContainsAny(v, "\r\n") {
				return "", nil
			}
			value = strings.TrimSpace(v)
			delete(rest, k)
		}
	}
	return value, rest
}
