// Package transport handles connecting to the daemon process.
package transport

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/coder/websocket"

	"github.com/punt-labs/mcp-proxy/internal/session"
)

// CACertError is returned when the CA certificate file cannot be read or
// contains no valid PEM certificate blocks.
type CACertError struct {
	Path string
	Err  error
}

func (e *CACertError) Error() string {
	if e.Err != nil {
		return fmt.Sprintf("loading CA cert %q: %v", e.Path, e.Err)
	}
	return fmt.Sprintf("loading CA cert %q: no valid certificate blocks found", e.Path)
}

func (e *CACertError) Unwrap() error {
	return e.Err
}

// DialTimeout is the maximum duration for a WebSocket dial attempt.
const DialTimeout = 5 * time.Second

// ConnectionRefusedError indicates the daemon is not listening.
type ConnectionRefusedError struct {
	Addr string
}

func (e *ConnectionRefusedError) Error() string {
	return fmt.Sprintf("connection refused: %s", e.Addr)
}

// TimeoutError indicates the connection attempt timed out.
type TimeoutError struct {
	Addr string
}

func (e *TimeoutError) Error() string {
	return fmt.Sprintf("connection timed out: %s", e.Addr)
}

// InvalidURLError indicates the daemon URL is malformed.
type InvalidURLError struct {
	URL string
	Err error
}

func (e *InvalidURLError) Error() string {
	return fmt.Sprintf("invalid URL %q: %v", e.URL, e.Err)
}

func (e *InvalidURLError) Unwrap() error {
	return e.Err
}

// ErrPeerMismatch means the listener failed to authenticate itself. This is
// distinct from a known server rejecting the client's authorization.
var ErrPeerMismatch = errors.New("invalid daemon proof")

// AuthorizationError marks a refusal that suspends application traffic.
type AuthorizationError struct{ Err error }

func (e *AuthorizationError) Error() string { return e.Err.Error() }
func (e *AuthorizationError) Unwrap() error { return e.Err }

// FailureReason classifies errors without logging addresses, URLs or peer text.
func FailureReason(err error) string {
	var refused *ConnectionRefusedError
	var timeout *TimeoutError
	var invalid *InvalidURLError
	var ca *CACertError
	var auth *AuthorizationError
	var classified interface{ FailureReason() string }
	switch {
	case errors.As(err, &classified):
		return classified.FailureReason()
	case errors.As(err, &refused):
		return "connection_refused"
	case errors.As(err, &timeout), errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.As(err, &invalid):
		return "invalid_url"
	case errors.As(err, &ca):
		return "ca_certificate"
	case errors.As(err, &auth):
		return "authorization_rejected"
	case errors.Is(err, ErrPeerMismatch):
		return "daemon_identity_mismatch"
	case websocket.CloseStatus(err) != -1:
		return "websocket_closed"
	case errors.Is(err, io.EOF):
		return "unexpected_eof"
	case errors.Is(err, syscall.ECONNRESET):
		return "connection_reset"
	case errors.Is(err, syscall.EPIPE):
		return "broken_pipe"
	case errors.Is(err, net.ErrClosed):
		return "connection_closed"
	case errors.Is(err, io.ErrUnexpectedEOF):
		return "unexpected_eof"
	default:
		return "unclassified"
	}
}

// Dial connects to the daemon at rawURL with the MCP subprotocol,
// passing id as the session_key and run query parameters; an empty field is
// omitted. Returns the WebSocket connection or a typed error.
//
// extraHeaders are merged into the HTTP upgrade request headers. They extend
// (and may override) any headers already set by environment variables such as
// MCP_PROXY_TOKEN.
//
// caCertPath is the path to a PEM-encoded CA certificate for TLS verification.
// Empty means use the system certificate pool.
func Dial(ctx context.Context, rawURL string, id session.Identity, extraHeaders map[string]string, caCertPath string, logger *slog.Logger) (*websocket.Conn, error) {
	return dial(ctx, rawURL, id, []string{"mcp"}, extraHeaders, caCertPath, logger)
}

// DialHook connects to the daemon at rawURL without any subprotocol,
// passing id as the session_key and run query parameters; an empty field is
// omitted. Used for one-shot hook relay
// connections on the /hook endpoint.
//
// extraHeaders are merged into the HTTP upgrade request headers.
//
// caCertPath is the path to a PEM-encoded CA certificate for TLS verification.
// Empty means use the system certificate pool.
func DialHook(ctx context.Context, rawURL string, id session.Identity, extraHeaders map[string]string, caCertPath string, logger *slog.Logger) (*websocket.Conn, error) {
	return dial(ctx, rawURL, id, nil, extraHeaders, caCertPath, logger)
}

func dial(ctx context.Context, rawURL string, id session.Identity, subprotocols []string, extraHeaders map[string]string, caCertPath string, logger *slog.Logger) (*websocket.Conn, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, &InvalidURLError{URL: rawURL, Err: err}
	}
	if u.Scheme != "ws" && u.Scheme != "wss" {
		return nil, &InvalidURLError{URL: rawURL, Err: fmt.Errorf("scheme must be ws or wss, got %q", u.Scheme)}
	}
	if u.Host == "" {
		return nil, &InvalidURLError{URL: rawURL, Err: fmt.Errorf("missing host")}
	}

	// The daemon URL is configuration, not identity: drop any session_key or
	// run it carries so only the declared identity can name the session.
	q := u.Query()
	q.Del("session_key")
	q.Del("run")
	if id.Session != "" {
		q.Set("session_key", id.Session)
	}
	if id.Run != "" {
		q.Set("run", id.Run)
	}
	u.RawQuery = q.Encode()

	dialCtx, cancel := context.WithTimeout(ctx, DialTimeout)
	defer cancel()

	opts := &websocket.DialOptions{
		Subprotocols: subprotocols,
	}
	// Build request headers. MCP_PROXY_TOKEN sets Authorization; extraHeaders
	// are layered on top and may override it.
	token := os.Getenv("MCP_PROXY_TOKEN")
	if token != "" {
		opts.HTTPHeader = http.Header{
			"Authorization": []string{"Bearer " + token},
		}
	}
	if len(extraHeaders) > 0 {
		if opts.HTTPHeader == nil {
			opts.HTTPHeader = make(http.Header)
		}
		for k, v := range extraHeaders {
			opts.HTTPHeader.Set(k, v)
		}
		logger.Debug("merging extra headers from config", "count", len(extraHeaders))
	}
	// Log the effective auth source after all headers are merged.
	if token != "" {
		if opts.HTTPHeader.Get("Authorization") == "Bearer "+token {
			logger.Debug("using bearer token from MCP_PROXY_TOKEN")
		} else {
			logger.Debug("MCP_PROXY_TOKEN bearer token overridden by config Authorization header")
		}
	}

	// Build a custom TLS config when a CA cert path is provided. An error here
	// is always a configuration mistake — don't silently fall back to system roots.
	// CA certs only apply to TLS connections; ws:// never does a TLS handshake.
	if caCertPath != "" && u.Scheme == "wss" {
		tr, err := WithCA(caCertPath)
		if err != nil {
			return nil, err
		}
		opts.HTTPClient = &http.Client{Transport: tr}
		logger.Debug("Using custom CA certificate")
	} else if caCertPath != "" {
		logger.Debug("ignoring ca_cert for non-TLS scheme", "scheme", u.Scheme)
	}

	// A redirect would re-send the upgrade without the identity rules above.
	// Report it as an HTTP status instead of following it.
	if opts.HTTPClient == nil {
		opts.HTTPClient = &http.Client{}
	}
	opts.HTTPClient.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}

	conn, resp, err := websocket.Dial(dialCtx, u.String(), opts)
	if err != nil {
		// coder/websocket returns a non-nil *http.Response when the HTTP upgrade
		// fails with a real HTTP reply. Drain and close the Body so net/http can
		// return the underlying TCP connection to its idle pool for reuse
		// instead of leaking it into TIME_WAIT.
		if resp != nil && resp.Body != nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
		}
		addr := u.Host
		if resp != nil && (resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden) {
			logger.Debug("Daemon rejected WebSocket authorization", "status", resp.StatusCode)
			denied := &AuthorizationError{Err: fmt.Errorf("dialing %s: %w", addr, err)}
			return nil, WithRetryAfter(denied, resp.Header.Get("Retry-After"))
		}

		var netErr *net.OpError
		if errors.As(err, &netErr) {
			if netErr.Op == "dial" {
				var dnsErr *net.DNSError
				if errors.As(netErr.Err, &dnsErr) || isConnectionRefused(netErr.Err) {
					logger.Debug("Daemon dial failed", "reason", "connection_refused")
					return nil, &ConnectionRefusedError{Addr: addr}
				}
			}
		}

		if errors.Is(err, context.DeadlineExceeded) || isTimeout(err) {
			logger.Debug("Daemon dial failed", "reason", "timeout")
			return nil, &TimeoutError{Addr: addr}
		}

		// Connection refused shows up in different ways depending on platform.
		if isConnectionRefused(err) {
			logger.Debug("Daemon dial failed", "reason", "connection_refused")
			return nil, &ConnectionRefusedError{Addr: addr}
		}

		if resp != nil {
			logger.Debug("Daemon dial failed", "reason", "upgrade_or_transport", "status", resp.StatusCode)
			failure := fmt.Errorf("dialing %s: HTTP status %d: %w", addr, resp.StatusCode, err)
			return nil, WithRetryAfter(failure, resp.Header.Get("Retry-After"))
		}
		logger.Debug("Daemon dial failed", "reason", "upgrade_or_transport")
		return nil, fmt.Errorf("dialing %s: %w", addr, err)
	}

	return conn, nil
}

// WithCA preserves the caller's HTTPS proxy and timeouts when
// installing a private authority for either WebSocket or HTTP requests.
func WithCA(path string) (*http.Transport, error) {
	cfg, err := tlsConfigWithCA(path)
	if err != nil {
		return nil, err
	}
	tr := &http.Transport{Proxy: http.ProxyFromEnvironment}
	if base, ok := http.DefaultTransport.(*http.Transport); ok {
		tr = base.Clone()
	}
	tr.TLSClientConfig = cfg
	return tr, nil
}

// tlsConfigWithCA builds a tls.Config that trusts only the CA cert at path.
// System roots are not included; the pool is pinned to the provided cert.
func tlsConfigWithCA(path string) (*tls.Config, error) {
	// filepath.Clean normalizes the caller-supplied path (from the [profile]
	// TOML file, which Load reads only after verifying 0o600 ownership).
	pem, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		return nil, &CACertError{Path: path, Err: err}
	}

	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pem) {
		return nil, &CACertError{Path: path}
	}

	return &tls.Config{
		RootCAs:    pool,
		MinVersion: tls.VersionTLS13,
	}, nil
}

func isConnectionRefused(err error) bool {
	if err == nil {
		return false
	}
	// Check for syscall-level connection refused.
	var opErr *net.OpError
	if errors.As(err, &opErr) {
		return isConnectionRefused(opErr.Err)
	}
	return strings.Contains(err.Error(), "connection refused")
}

func isTimeout(err error) bool {
	var netErr net.Error
	if errors.As(err, &netErr) {
		return netErr.Timeout()
	}
	return false
}
