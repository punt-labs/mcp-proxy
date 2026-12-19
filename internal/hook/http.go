package hook

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"

	"github.com/punt-labs/mcp-proxy/internal/config"
	"github.com/punt-labs/mcp-proxy/internal/transport"
)

var eventName = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)

// StatusError preserves the status but never the peer's response body.
type StatusError struct{ Code int }

func (e *StatusError) Error() string { return fmt.Sprintf("hook: unexpected HTTP status %d", e.Code) }

// Post relays a single event without following redirects or retrying a write.
func Post(ctx context.Context, p config.Profile, event string, async bool, metadata map[string]string, stdin io.Reader, stdout io.Writer, logger *slog.Logger) error {
	if !eventName.MatchString(event) {
		return errors.New("invalid hook event")
	}
	if p.HookMode == "wait" && async {
		return errors.New("waiting hook cannot use --async")
	}
	async = async || p.HookMode == "async"
	body, err := ReadPayload(stdin, logger)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, ResponseTimeout)
	defer cancel()
	path := strings.Replace(p.HookPath, "{event}", event, 1)
	endpoint, headers, err := prepareHTTP(ctx, p, path, metadata)
	if err != nil {
		return err
	}
	return postBytes(ctx, endpoint, p.CACert, headers, body, stdout, async, false)
}

func prepareHTTP(ctx context.Context, p config.Profile, path string, metadata map[string]string) (string, map[string]string, error) {
	if p.Auth == "challenge-response" {
		local, err := p.RunDirectory.Discover()
		if err != nil {
			return "", nil, fmt.Errorf("discovering hook endpoint: %w", err)
		}
		h, err := local.Authorize(ctx, metadata)
		if err != nil {
			return "", nil, fmt.Errorf("authorizing hook: %w", err)
		}
		return local.URL("http", path), h, nil
	}
	u, err := url.Parse(p.URL)
	if err != nil {
		return "", nil, fmt.Errorf("parsing hook endpoint: %w", err)
	}
	if u.Scheme == "wss" {
		u.Scheme = "https"
	} else {
		u.Scheme = "http"
	}
	u.Path = path
	u.RawPath = ""
	var id [16]byte
	_, _ = rand.Read(id[:])
	headers := map[string]string{"X-Request-ID": hex.EncodeToString(id[:])}
	maps.Copy(headers, metadata)
	if p.Auth == "bearer" {
		headers["Authorization"] = "Bearer " + os.Getenv("MCP_PROXY_TOKEN")
	}
	return u.String(), headers, nil
}

func postBytes(ctx context.Context, endpoint, ca string, headers map[string]string, body []byte, stdout io.Writer, async, legacy bool) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("building hook request: %w", err)
	}
	for name, value := range headers {
		req.Header.Set(name, value)
	}
	req.Header.Set("Content-Type", "application/json")
	client := http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	if ca != "" {
		cfg, err := transport.TLSConfigWithCA(ca)
		if err != nil {
			return fmt.Errorf("hook TLS: %w", err)
		}
		client.Transport = &http.Transport{TLSClientConfig: cfg}
		defer client.CloseIdleConnections()
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("posting hook: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	want := http.StatusOK
	if async {
		want = http.StatusAccepted
	}
	if resp.StatusCode != want && (!legacy || resp.StatusCode < 200 || resp.StatusCode >= 300) {
		return &StatusError{Code: resp.StatusCode}
	}
	if !async {
		if _, err := io.Copy(stdout, resp.Body); err != nil {
			return fmt.Errorf("copying hook reply: %w", err)
		}
	}
	return nil
}
