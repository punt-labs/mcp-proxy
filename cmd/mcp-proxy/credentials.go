package main

import (
	"context"
	"crypto/sha256"
	"maps"
	"net/http"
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

// Credential failures have fixed descriptions. TOML errors can quote secrets.
type credentialProblem string

func (e credentialProblem) Error() string         { return string(e) }
func (e credentialProblem) FailureReason() string { return string(e) }

const errUnchanged credentialProblem = "waiting for replacement credentials"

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
			return "", nil, credentialProblem("cannot read or validate private listener credentials")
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
			return "", nil, credentialProblem("cannot read or validate replacement profile")
		}
		if err := p.replace(fresh); err != nil {
			return "", nil, err
		}
	}
	return p.url, p.headers, nil
}

// A different destination, CA or routing header must never receive this session.
func (p *proxyCredentials) replace(fresh config.Profile) error {
	value, rest := authorization(fresh.Headers)
	_, original := authorization(p.profile.Headers)
	if fresh.Version != 0 || fresh.URL != p.url || fresh.CACert != p.profile.CACert || !maps.Equal(original, rest) {
		return credentialProblem("replacement profile conflicts with original settings")
	}
	if value == "" {
		return credentialProblem("missing or ambiguous replacement authorization header")
	}
	if p.refused[sha256.Sum256([]byte(value))] {
		return errUnchanged
	}
	p.headers = fresh.Headers
	return nil
}

// Reject ambiguous case variants instead of picking a credential by map order.
func authorization(headers map[string]string) (string, map[string]string) {
	rest := make(map[string]string, len(headers))
	var value string
	for k, v := range headers {
		name := http.CanonicalHeaderKey(k)
		if name == "Authorization" {
			if value != "" || strings.TrimSpace(v) == "" || strings.ContainsAny(v, "\r\n") {
				return "", nil
			}
			value = strings.TrimSpace(v)
			if scheme, token, ok := strings.Cut(value, " "); ok {
				value = strings.ToLower(scheme) + " " + strings.TrimSpace(token)
			}
			continue
		}
		if _, exists := rest[name]; exists {
			return "", nil
		}
		rest[name] = v
	}
	return value, rest
}
