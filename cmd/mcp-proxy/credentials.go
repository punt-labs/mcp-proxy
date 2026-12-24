package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"maps"
	"net/http"
	"strings"

	"github.com/punt-labs/mcp-proxy/internal/config"
	"github.com/punt-labs/mcp-proxy/internal/transport"
)

// proxyCredentials belongs to one stdio session. The reconnect loop calls
// suspend only after the failed dial or connection has finished.
type proxyCredentials struct {
	name, url   string
	profile     config.Profile
	headers     map[string]string
	current     [sha256.Size]byte
	reload      bool
	listener    string
	proofFailed bool
	denied      map[rotationKey]struct{}
}

// A credential refused during this suspension is still eligible for a slow
// grant probe. Scope local tokens to the listener that actually refused them.
type rotationKey struct {
	credential [sha256.Size]byte
	listener   string
}

// Bound history even if a file changes indefinitely. At capacity use only
// scheduled probes until recovery rather than forgetting an earlier denial.
const maxRotationKeys = 64

func (p *proxyCredentials) eligibleForRotation(credential [sha256.Size]byte, listener string) bool {
	_, seen := p.denied[rotationKey{credential, listener}]
	return !seen && len(p.denied) < maxRotationKeys && (credential != p.current || listener != p.listener)
}

func (p *proxyCredentials) restored() { p.denied = nil }

func (p *proxyCredentials) usesEnvironmentToken() bool {
	if p.profile.Auth == "challenge-response" {
		return false
	}
	for name := range p.headers {
		if http.CanonicalHeaderKey(name) == "Authorization" {
			return false // Profile headers override MCP_PROXY_TOKEN.
		}
	}
	return true
}

// Credential failures have fixed descriptions. TOML errors can quote secrets.
type credentialProblem string

func (e credentialProblem) Error() string         { return string(e) }
func (e credentialProblem) FailureReason() string { return string(e) }

const errUnchanged credentialProblem = "waiting for replacement credentials"

func (p *proxyCredentials) suspend() bool {
	if !p.reload && p.profile.Auth != "challenge-response" {
		// Never load a new credential for a positional URL override. Versioned
		// static profiles can only use the process's inherited environment.
		if p.name == "" || p.profile.Version != 0 || p.url != p.profile.URL {
			return false
		}
		value, rest := authorization(p.headers)
		if value == "" {
			return false
		}
		p.current = sha256.Sum256([]byte(value))
		// Subsequent dials reload the header for that attempt only.
		p.profile.Headers = rest
		p.headers = nil
	}
	p.reload = true
	if !p.proofFailed && len(p.denied) < maxRotationKeys {
		if p.denied == nil {
			p.denied = make(map[rotationKey]struct{})
		}
		p.denied[rotationKey{p.current, p.listener}] = struct{}{}
	}
	return true
}

func (p *proxyCredentials) prepare(ctx context.Context, rotationOnly bool) (string, map[string]string, error) {
	if p.profile.Auth == "challenge-response" {
		local, err := p.profile.RunDirectory.Discover()
		if err != nil {
			return "", nil, credentialProblem("cannot read or validate private listener credentials")
		}
		listener := local.URL("ws", p.profile.URL)
		credential := local.CredentialID()
		// A listener that failed mutual proof could be an unrelated process
		// occupying a stale port. Require fresh local discovery evidence.
		if p.proofFailed && listener == p.listener && credential == p.current {
			return "", nil, credentialProblem("daemon identity mismatch; check private listener and token")
		}
		if rotationOnly && !p.eligibleForRotation(credential, listener) {
			return "", nil, errUnchanged
		}
		p.current, p.listener = credential, listener
		h, err := local.Authorize(ctx, p.headers)
		p.proofFailed = errors.Is(err, transport.ErrPeerMismatch)
		return listener, h, err
	}
	if p.reload {
		fresh, err := config.Load(p.name)
		if err != nil {
			return "", nil, credentialProblem("cannot read or validate replacement profile")
		}
		if err := p.replace(fresh, rotationOnly); err != nil {
			return "", nil, err
		}
		return p.url, fresh.Headers, nil
	}
	return p.url, p.headers, nil
}

// A different destination, CA or routing header must never receive this session.
func (p *proxyCredentials) replace(fresh config.Profile, rotationOnly bool) error {
	value, rest := authorization(fresh.Headers)
	_, original := authorization(p.profile.Headers)
	if fresh.Version != 0 || fresh.URL != p.url || fresh.CACert != p.profile.CACert || !maps.Equal(original, rest) {
		return credentialProblem("replacement profile conflicts with original settings")
	}
	if value == "" {
		return credentialProblem("missing or ambiguous replacement authorization header")
	}
	credential := sha256.Sum256([]byte(value))
	if rotationOnly && !p.eligibleForRotation(credential, "") {
		return errUnchanged
	}
	p.current = credential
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
