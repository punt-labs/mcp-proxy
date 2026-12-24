package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/punt-labs/mcp-proxy/internal/hook"
	"github.com/punt-labs/mcp-proxy/internal/reconnect"
	"github.com/punt-labs/mcp-proxy/internal/session"
	"github.com/punt-labs/mcp-proxy/internal/transport"
)

// runHealthCheck dials, closes, and reports the result.
func runHealthCheck(ctx context.Context, rawURL string, extraHeaders map[string]string, caCert string, stderr io.Writer, logger *slog.Logger) error {
	if ctx == nil {
		ctx = context.Background()
	}
	// Safety-net timeout slightly beyond Dial's internal DialTimeout,
	// so runHealthCheck never hangs even if Dial's internals change.
	dialCtx, cancel := context.WithTimeout(ctx, transport.DialTimeout+time.Second)
	defer cancel()

	conn, err := transport.Dial(dialCtx, rawURL, session.Identity{}, extraHeaders, caCert, logger.With("component", toolName+".transport"))
	if err != nil {
		return fmt.Errorf("health check failed: %w", err)
	}
	_ = conn.CloseNow()
	_, _ = fmt.Fprintln(stderr, "mcp-proxy: ok")
	return nil
}

// runProxy runs the long-lived bridge. Signal handling is inside this
// function, not at the cobra layer (DES-008).
func runProxy(credentials *proxyCredentials, id session.Identity, caCert string, requestTimeout time.Duration, stdin io.Reader, stdout, stderr io.Writer, logger *slog.Logger) error {
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()
	go forceExitOnSecondSignal(ctx, stderr)

	dialLogger := logger.With("component", toolName+".transport")
	dial := func(dialCtx context.Context, rotationOnly bool) (reconnect.Conn, error) {
		rawURL, h, err := credentials.prepare(dialCtx, rotationOnly)
		if err != nil {
			return nil, fmt.Errorf("preparing upgrade headers: %w", err)
		}
		conn, err := transport.Dial(dialCtx, rawURL, id, h, caCert, dialLogger)
		if err != nil {
			return nil, err
		}
		conn.SetReadLimit(1024 * 1024)
		return conn, nil
	}

	cfg := reconnect.Config{
		Stderr:         stderr,
		InheritedToken: os.Getenv("MCP_PROXY_TOKEN") != "" && credentials.usesEnvironmentToken(),
		OnRestored:     credentials.restored,
		OnDenied: func() reconnect.DialFunc {
			if credentials.suspend() {
				return func(ctx context.Context) (reconnect.Conn, error) { return dial(ctx, true) }
			}
			return nil
		},
		PingInterval:   envDuration("MCP_PROXY_PING_INTERVAL", 5*time.Second, logger),
		PongTimeout:    envDuration("MCP_PROXY_PONG_TIMEOUT", 2*time.Second, logger),
		RequestTimeout: requestTimeout,
	}
	logger.Debug("config", "ping_interval", cfg.PingInterval, "pong_timeout", cfg.PongTimeout, "request_timeout", cfg.RequestTimeout)

	connect := func(ctx context.Context) (reconnect.Conn, error) { return dial(ctx, false) }
	if credentials.profile.Auth == "challenge-response" {
		// prepare checks the failed proof's token and listener even on a
		// scheduled probe. A restored token still needs a fresh proof.
		cfg.RecheckPeer = connect
	}
	return reconnect.RunWithConfig(ctx, stdin, stdout, connect, cfg, logger.With("component", toolName+".reconnect"))
}

// runHook does the one-shot hook relay.
func runHook(rawURL, event string, async bool, id session.Identity, extraHeaders map[string]string, caCert string, stdin io.Reader, stdout, stderr io.Writer, logger *slog.Logger) error {
	logger.Debug("Preparing hook relay", "async", async)

	u, err := url.Parse(rawURL)
	if err != nil {
		// Malformed URL is a usage error, not a runtime error.
		return &usageError{msg: fmt.Sprintf("invalid URL: %v", err)}
	}
	u.Path = "/hook"
	u.RawPath = ""
	u.Fragment = ""
	hookURL := u.String()

	dialCtx, dialCancel := context.WithTimeout(context.Background(), transport.DialTimeout+time.Second)
	defer dialCancel()

	conn, err := transport.DialHook(dialCtx, hookURL, id, extraHeaders, caCert, logger.With("component", toolName+".transport"))
	if err != nil {
		return err
	}
	defer func() { _ = conn.CloseNow() }()

	conn.SetReadLimit(1024 * 1024)

	ctx, cancel := context.WithTimeout(context.Background(), hook.ResponseTimeout)
	defer cancel()

	if err := hook.Run(ctx, stdin, stdout, stderr, conn, event, async, logger); err != nil {
		if errors.Is(err, hook.ErrDaemonError) {
			return &silentError{err: err}
		}
		return err
	}
	return nil
}

// forceExitOnSecondSignal waits for context cancellation (first signal),
// then installs a handler that exits immediately on the next signal.
func forceExitOnSecondSignal(ctx context.Context, stderr io.Writer) {
	<-ctx.Done()
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	<-sig
	_, _ = fmt.Fprintln(stderr, "mcp-proxy: forced exit")
	os.Exit(1)
}

// envDuration reads a duration from an environment variable. Accepts Go
// duration strings (e.g. "5s", "500ms"). Warns on parse errors
// or negative values. Zero is allowed.
func envDuration(key string, fallback time.Duration, logger *slog.Logger) time.Duration {
	v := os.Getenv(key)
	if v == "" {
		return fallback
	}
	d, err := time.ParseDuration(v)
	if err != nil || d < 0 {
		logger.Warn("Rejected duration setting; using default", "setting", key, "default", fallback)
		return fallback
	}
	return d
}
