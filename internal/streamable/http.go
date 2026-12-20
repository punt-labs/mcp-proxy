package streamable

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"time"

	"github.com/punt-labs/mcp-proxy/internal/transport"
)

// Endpoint contains only the static destination and resolved caller identity.
type Endpoint struct {
	URL, CA, Token, Session string
	Headers                 map[string]string
	Timeout                 time.Duration
}

type client struct {
	http    *http.Client
	url     string
	headers http.Header
	timeout time.Duration
}

const (
	sessionHeader = "Mcp-Session-Id"
	versionHeader = "Mcp-Protocol-Version"
)

var (
	bearer     = regexp.MustCompile(`^[A-Za-z0-9._~+/-]+=*$`)
	visible    = regexp.MustCompile(`^[!-~]+$`)
	errLost    = errors.New("MCP session expired; initialize a new connection")
	errNetwork = errors.New("MCP HTTP exchange failed")
)

func (e Endpoint) connect() (*client, error) {
	u, err := url.Parse(e.URL)
	if err != nil {
		return nil, errors.New("invalid MCP endpoint")
	}
	if e.Session != "" {
		u.RawQuery = url.Values{"session_key": {e.Session}}.Encode()
	}
	h := make(http.Header)
	for k, v := range e.Headers {
		h.Set(k, v)
	}
	if e.Token != "" {
		if !bearer.MatchString(e.Token) {
			return nil, errors.New("invalid MCP_PROXY_TOKEN")
		}
		h.Set("Authorization", "Bearer "+e.Token)
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	if e.CA != "" {
		tr, err = transport.WithCA(e.CA)
		if err != nil {
			return nil, fmt.Errorf("loading MCP CA: %w", err)
		}
	}
	tr.ResponseHeaderTimeout = e.Timeout
	tr.MaxResponseHeaderBytes = 64 << 10
	hc := &http.Client{Transport: tr, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return &client{http: hc, url: u.String(), headers: h, timeout: e.Timeout}, nil
}

func (c *client) request(ctx context.Context, method string, data []byte) (*http.Response, error) {
	var body io.Reader
	if data != nil {
		// Do not supply GetBody: even a transport retry must not replay a write.
		body = io.NopCloser(bytes.NewReader(data))
	}
	req, err := http.NewRequestWithContext(ctx, method, c.url, body)
	if err != nil {
		return nil, errNetwork
	}
	req.Header = c.headers.Clone()
	req.Header.Set("Accept", "text/event-stream")
	if data != nil {
		req.ContentLength = int64(len(data))
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req) // #nosec G704 -- static, validated v1 URL; redirects disabled.
	if err != nil {
		return nil, errNetwork
	}
	if resp.StatusCode == http.StatusNotFound && c.headers.Get(sessionHeader) != "" {
		_ = resp.Body.Close()
		return nil, errLost
	}
	if id := resp.Header.Values(sessionHeader); len(id) > 0 && c.headers.Get(sessionHeader) != "" && (len(id) != 1 || id[0] != c.headers.Get(sessionHeader)) {
		_ = resp.Body.Close()
		return nil, errLost
	}
	return resp, nil
}

func (c *client) acknowledge(ctx context.Context, data []byte) error {
	resp, err := c.request(ctx, http.MethodPost, data)
	if err != nil {
		return err
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted {
		return fmt.Errorf("expected HTTP 202, got %d", resp.StatusCode)
	}
	return nil
}

func (c *client) post(ctx context.Context, data []byte, m message, emit emitFunc) ([]byte, error) {
	if m.ID == nil || m.Method == "" {
		return nil, c.acknowledge(ctx, data)
	}
	resp, err := c.request(ctx, http.MethodPost, data)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("MCP POST returned HTTP %d", resp.StatusCode)
	}
	// Initialization SSE may issue a ping before returning the negotiated
	// version. Bind a validated session header for that exchange immediately.
	if m.Method == "initialize" {
		ids := resp.Header.Values(sessionHeader)
		if len(ids) > 0 {
			if len(ids) != 1 || len(ids[0]) > 4096 || !visible.MatchString(ids[0]) {
				return nil, errors.New("invalid MCP session ID")
			}
			c.headers.Set(sessionHeader, ids[0])
		}
	}
	reply, err := readReply(resp, m.ID, emit)
	if err != nil || m.Method != "initialize" {
		return reply, err
	}
	var init struct {
		Result struct {
			Protocol string `json:"protocolVersion"`
		}
		Error json.RawMessage
	}
	if json.Unmarshal(reply, &init) != nil {
		return nil, errFrame
	}
	if init.Error != nil {
		return reply, nil
	}
	if c.headers.Get(sessionHeader) == "" || len(init.Result.Protocol) > 128 || !visible.MatchString(init.Result.Protocol) {
		return nil, errors.New("missing or invalid MCP session or protocol version")
	}
	c.headers.Set(versionHeader, init.Result.Protocol)
	return reply, nil
}

func (c *client) listen(ctx context.Context, emit emitFunc) error {
	delay := 100 * time.Millisecond
	for {
		resp, err := c.request(ctx, http.MethodGet, nil)
		if err == nil {
			switch resp.StatusCode {
			case http.StatusMethodNotAllowed:
				_ = resp.Body.Close()
				return nil
			case http.StatusOK:
				_, err = readReply(resp, nil, emit)
			default:
				if resp.StatusCode < 500 {
					err = fmt.Errorf("MCP GET returned HTTP %d", resp.StatusCode)
				}
			}
			_ = resp.Body.Close()
		}
		if err != nil && !errors.Is(err, errNetwork) && !errors.Is(err, io.ErrUnexpectedEOF) {
			return err
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(delay):
		}
		delay = min(2*delay, 5*time.Second)
	}
}

func (c *client) close() {
	defer c.http.CloseIdleConnections()
	if c.headers.Get(sessionHeader) == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), min(c.timeout, 2*time.Second))
	defer cancel()
	if resp, err := c.request(ctx, http.MethodDelete, nil); err == nil {
		_ = resp.Body.Close()
	}
}
