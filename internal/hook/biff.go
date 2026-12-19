package hook

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"regexp"

	"github.com/punt-labs/mcp-proxy/internal/config"
	"github.com/punt-labs/mcp-proxy/internal/session"
)

var biffEvent = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// RunBiff posts the original stdin bytes. Only the fallback session is
// decoded; the hook response is plain text, including any trailing newline.
func RunBiff(ctx context.Context, b config.Local, id session.Identity, event string, async bool, stdin io.Reader, stdout io.Writer, logger *slog.Logger) error {
	if !biffEvent.MatchString(event) {
		return errors.New("invalid Biff hook event")
	}
	payload, err := readStdin(stdin, logger)
	if err != nil {
		return fmt.Errorf("reading Biff hook stdin: %w", err)
	}
	if !json.Valid(payload) {
		return ErrInvalidPayload
	}
	if id.Session == "" {
		var fields struct {
			Session string `json:"session_id"`
		}
		if json.Unmarshal(payload, &fields) == nil && fields.Session != "" {
			// Apply the same length and character checks to a hook-supplied ID.
			id.Session = session.ProxyFromEnv(func(string) (string, bool) { return fields.Session, true }, logger).Session
		}
	}
	ctx, cancel := context.WithTimeout(ctx, ResponseTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, b.HooksURL()+event, bytes.NewReader(payload))
	if err != nil {
		return fmt.Errorf("building Biff hook request: %w", err)
	}
	headers, err := b.Headers(ctx, id)
	if err != nil {
		return fmt.Errorf("authorizing hook: %w", err)
	}
	adapter := session.Adapter{Harness: "claude", ChannelFlags: "X-Biff-Channel-Flags", PluginRoot: "X-Biff-Plugin-Root"}
	adapter.Startup(headers, event, os.LookupEnv)
	for name, value := range headers {
		req.Header.Set(name, value)
	}
	req.Header.Set("Content-Type", "application/json")
	client := http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("posting Biff hook: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("posting Biff hook: HTTP status %d", resp.StatusCode)
	}
	if !async {
		if _, err := io.Copy(stdout, resp.Body); err != nil {
			return fmt.Errorf("copying Biff hook response: %w", err)
		}
	}
	return nil
}
