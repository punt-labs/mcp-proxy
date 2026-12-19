package hook

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"

	"github.com/punt-labs/mcp-proxy/internal/config"
	"github.com/punt-labs/mcp-proxy/internal/session"
)

// RunBiff posts the original stdin bytes. Only the fallback session is
// decoded; the hook response is plain text, including any trailing newline.
func RunBiff(ctx context.Context, b config.Local, id session.Identity, event string, async bool, stdin io.Reader, stdout io.Writer, logger *slog.Logger) error {
	if !eventName.MatchString(event) {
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
	headers, err := b.Headers(ctx, id)
	if err != nil {
		return fmt.Errorf("authorizing hook: %w", err)
	}
	adapter := session.Adapter{Harness: "claude", ChannelFlags: "X-Biff-Channel-Flags", PluginRoot: "X-Biff-Plugin-Root"}
	adapter.Startup(headers, event, os.LookupEnv)
	return postBytes(ctx, b.HooksURL()+event, "", headers, payload, stdout, async, true)
}
