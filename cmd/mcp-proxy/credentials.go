package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"maps"
	"strings"

	"github.com/punt-labs/mcp-proxy/internal/config"
)

// proxyCredentials belongs to one stdio session. The reconnect loop calls
// suspend only after the failed dial or connection has finished.
type proxyCredentials struct {
	name, url string
	profile   config.Profile
	headers   map[string]string
	current   [sha256.Size]byte
	refused   map[[sha256.Size]byte]bool
}

var errUnchanged = errors.New("waiting for replacement credentials")

func (p *proxyCredentials) suspend() bool {
	if p.profile.Auth != "challenge-response" {
		// Never load a new credential for a positional URL override. Versioned
		// static profiles can only use the process's inherited environment.
		if p.name == "" || p.profile.Version != 0 || p.url != p.profile.URL {
			return false
		}
		value, _ := authorization(p.headers)
		if value == "" {
			return false
		}
		p.current = sha256.Sum256([]byte(value))
	}
	if p.refused == nil {
		p.refused = make(map[[sha256.Size]byte]bool)
	}
	p.refused[p.current] = true
	return true
}

func (p *proxyCredentials) prepare(ctx context.Context) (string, map[string]string, error) {
	if p.profile.Auth == "challenge-response" {
		local, err := p.profile.RunDirectory.Discover()
		if err != nil {
			return "", nil, err
		}
		p.current = local.CredentialID()
		if p.refused[p.current] {
			return "", nil, errUnchanged
		}
		h, err := local.Authorize(ctx, p.headers)
		return local.URL("ws", p.profile.URL), h, err
	}
	if len(p.refused) > 0 {
		fresh, err := config.Load(p.name)
		if err != nil {
			return "", nil, fmt.Errorf("reloading credential: %w", err)
		}
		// Ignore changes to unrelated settings. A different destination, CA
		// or routing header must never receive this session's traffic.
		value, rest := authorization(fresh.Headers)
		_, original := authorization(p.profile.Headers)
		if fresh.Version != 0 || fresh.URL != p.url || fresh.CACert != p.profile.CACert ||
			!maps.Equal(original, rest) || value == "" || p.refused[sha256.Sum256([]byte(value))] {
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
			if scheme, token, ok := strings.Cut(value, " "); ok {
				value = strings.ToLower(scheme) + " " + strings.TrimSpace(token)
			}
			delete(rest, k)
		}
	}
	return value, rest
}
