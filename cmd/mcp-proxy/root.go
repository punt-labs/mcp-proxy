package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/punt-labs/mcp-proxy/internal/config"
	"github.com/punt-labs/mcp-proxy/internal/hook"
	"github.com/punt-labs/mcp-proxy/internal/reconnect"
	"github.com/punt-labs/mcp-proxy/internal/session"
	"github.com/punt-labs/mcp-proxy/internal/streamable"
)

// flags holds the parsed root-command flag state. Kept as a value type so
// tests can construct it directly.
type flags struct {
	profile        string
	profileVersion string
	checkConfig    bool
	health         bool
	hookEvent      string
	hookAsync      bool
	showVersion    bool

	// requestTimeoutSet records that --request-timeout was given, so that it
	// beats the profile and only an explicit value is validated.
	requestTimeout    time.Duration
	requestTimeoutSet bool
}

// newRootCmd builds the root cobra command. stdin/out/err are captured so
// tests can inject buffers; production callers pass os.Stdin/Stdout/Stderr.
// The returned *flags points at the same struct the command's RunE reads
// from — tests can inspect it after Execute() to verify parsing.
func newRootCmd(stdin io.Reader, stdout, stderr io.Writer) (*cobra.Command, *flags) {
	f := &flags{}

	cmd := &cobra.Command{
		Use:   "mcp-proxy [flags] [daemon-url]",
		Short: "Bridge MCP stdio to a shared daemon over WebSocket or Streamable HTTP.",
		Long: `mcp-proxy bridges MCP stdio to a shared daemon over WebSocket or Streamable HTTP.

The default mode is the long-running MCP bridge: JSON-RPC on stdin/stdout
is forwarded to the daemon over WebSocket. --health performs a one-shot
liveness dial. --hook forwards a single event payload from stdin to the
daemon using the configured hook transport. --config requires an installed
profile. Omit --config to connect directly to a WebSocket URL.`,
		Args:          maxOneURL,
		SilenceErrors: true,
		SilenceUsage:  true,
		Example: `  mcp-proxy ws://localhost:9000/mcp
  mcp-proxy --config sample --profile-version 1
  mcp-proxy --health ws://localhost:9000/mcp
  mcp-proxy --config sample --health
  mcp-proxy ws://localhost:9000 --hook PreToolUse < payload.json
  mcp-proxy --config sample --hook --async SessionEnd < payload.json`,
		PreRun: func(cmd *cobra.Command, _ []string) {
			f.requestTimeoutSet = cmd.Flags().Changed("request-timeout")
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			if cmd.Flags().Changed("profile-version") && f.profileVersion != "1" {
				return &usageError{msg: "unsupported profile version"}
			}
			configSet := cmd.Flags().Changed("config")
			hookSet := cmd.Flags().Changed("hook")
			return dispatch(cmd.Context(), f, configSet, hookSet, args, stdin, stdout, stderr)
		},
	}

	fs := cmd.Flags()
	fs.StringVar(&f.profile, "config", "",
		"Load URL and headers from ~/.punt-labs/mcp-proxy/<profile>.toml")
	fs.StringVar(&f.profileVersion, "profile-version", "",
		"Require a versioned profile (1) with no discovery fallback")
	fs.BoolVar(&f.checkConfig, "check-config", false,
		"Validate a versioned --config profile without connecting")
	fs.BoolVar(&f.health, "health", false,
		"Health check: dial, close, exit 0/1")
	fs.StringVar(&f.hookEvent, "hook", "",
		"Hook relay: send stdin as JSON-RPC hook/<event>")
	fs.BoolVar(&f.hookAsync, "async", false,
		"With --hook: send as notification, no response")
	fs.DurationVar(&f.requestTimeout, "request-timeout", reconnect.DefaultRequestTimeout,
		"How long a message waits for an unreachable daemon before it is answered with an error")
	fs.BoolVar(&f.showVersion, "version", false,
		"Print the version and exit")

	cmd.SetFlagErrorFunc(wrapFlagError)

	cmd.SetUsageTemplate(usageTemplate)
	cmd.SetHelpTemplate(helpTemplate)

	cmd.AddCommand(newVersionCmd(stdout))

	return cmd, f
}

// maxOneURL is the root command's positional-args validator. It wraps
// cobra.MaximumNArgs(1)'s error in *usageError so main() routes it to
// exit 2 alongside pflag parse failures.
func maxOneURL(cmd *cobra.Command, args []string) error {
	if err := cobra.MaximumNArgs(1)(cmd, args); err != nil {
		return &usageError{msg: err.Error()}
	}
	return nil
}

// wrapFlagError adapts pflag's parse errors into *usageError. Installed via
// cobra.Command.SetFlagErrorFunc so main()'s isUsageError classifier stays
// a single type-assertion rather than a string-prefix match.
func wrapFlagError(_ *cobra.Command, err error) error {
	if err == nil {
		return nil
	}
	return &usageError{msg: err.Error()}
}

// dispatch resolves the URL, validates flag interactions, and hands off
// to the right execution mode. It never talks to the network directly —
// every mode calls a helper that owns its own I/O and lifecycle.
//
// configSet and hookSet are cmd.Flags().Changed("config") and
// cmd.Flags().Changed("hook"), read at the RunE call site where the
// *cobra.Command is in scope. dispatch takes them as plain bools so the
// function has no cobra dependency and stays trivially testable.
func dispatch(ctx context.Context, f *flags, configSet, hookSet bool, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	if (f.checkConfig || f.profileVersion == "1") && (!configSet || f.showVersion) {
		return &usageError{msg: "profile options require --config"}
	}
	if f.checkConfig && (f.health || hookSet || f.hookAsync || f.requestTimeoutSet || len(args) > 0) {
		return &usageError{msg: "--check-config only accepts a profile"}
	}
	if f.showVersion {
		if f.profile != "" || f.health || f.hookEvent != "" || f.hookAsync || f.requestTimeoutSet || len(args) > 0 {
			return &usageError{msg: "--version takes no other arguments"}
		}
		_, _ = fmt.Fprintf(stdout, "mcp-proxy %s\n", version)
		return nil
	}

	if f.health && f.hookEvent != "" {
		return &usageError{msg: "--health and --hook are mutually exclusive"}
	}
	// pflag lets --hook="" through silently; without this guard, an empty
	// event name falls through to runProxy and the caller gets a silent
	// long-running bridge instead of a usage error. Mirrors --config="".
	if f.hookEvent == "" && hookSet {
		return &usageError{msg: "--hook requires an event name"}
	}
	// pflag's StringVar for --hook consumes the next argv token even when
	// it starts with '-'. Without this guard, `mcp-proxy --hook --help`
	// binds hookEvent="--help" and dispatches to hook mode with a
	// nonsense event. The rewriteHookAsync pre-pass covers --async; every
	// other flag-shaped value slips through.
	if hookSet && strings.HasPrefix(f.hookEvent, "-") {
		return &usageError{msg: fmt.Sprintf("--hook requires an event name; got flag-shaped %q", f.hookEvent)}
	}
	if f.hookAsync && f.hookEvent == "" {
		return &usageError{msg: "--async requires --hook"}
	}

	if f.requestTimeoutSet && f.requestTimeout <= 0 {
		return &usageError{msg: "--request-timeout must be a positive duration, such as 30s"}
	}

	// pflag lets --config="" through silently; the old parser rejected it.
	if f.profile == "" && configSet {
		return &usageError{msg: "--config requires a non-empty profile name"}
	}
	// Reject a flag swallowed as a profile name before opening a file.
	if configSet && strings.HasPrefix(f.profile, "-") {
		return &usageError{msg: fmt.Sprintf("--config requires a profile name; got flag-shaped %q", f.profile)}
	}

	if len(args) == 1 && strings.TrimSpace(args[0]) == "" || len(args) == 0 && f.profile == "" {
		return &usageError{msg: "daemon URL required (or use --config)"}
	}

	if f.checkConfig {
		if _, err := config.LoadVersioned(f.profile); err != nil {
			return &profileRejectedError{err: err}
		}
		_, _ = fmt.Fprintln(stdout, "profile v1: ok")
		return nil
	}
	role := "proxy"
	switch {
	case f.health:
		role = "health"
	case f.hookEvent != "":
		role = "hook"
	}
	logger, closeDiagnostics := openDiagnostics(role, stderr)
	defer closeDiagnostics()

	settings, err := config.LoadTelemetry()
	if err != nil {
		logger.Warn("Could not load telemetry settings; disabling capture", "file", "telemetry.conf")
		settings.Disabled = true
	}
	return observeOperation(logger, role, settings, func() error {
		var prof config.Profile
		if f.profile != "" {
			load := config.Load
			if f.profileVersion == "1" {
				load = config.LoadVersioned
			}
			p, err := load(f.profile)
			if err != nil {
				return &profileRejectedError{err: err}
			}
			prof = p
			if prof.Version != 0 {
				if err := prof.ValidateInvocation(len(args) > 0, hookSet, os.LookupEnv); err != nil {
					return &profileRejectedError{err: err}
				}
			}
		}
		daemonURL := resolveURL(args, prof)
		if strings.TrimSpace(daemonURL) == "" {
			return &profileRejectedError{err: &config.ProfileError{Problem: "daemon URL required in profile or on command line"}}
		}
		extraHeaders := prof.Headers
		caCert := prof.CACert
		var id session.Identity
		if role != "health" {
			var payload []byte
			var err error
			if hookSet && prof.Adapter.Session != "" {
				payload, err = hook.ReadPayload(stdin, logger)
				if err != nil {
					return err
				}
				stdin = bytes.NewReader(payload)
			}
			var mapped map[string]string
			id, mapped, err = prof.Adapter.Resolve(f.hookEvent, payload, os.LookupEnv, logger.With("component", toolName+".session"))
			if err != nil {
				return err
			}
			if mapped != nil {
				extraHeaders = mapped
			}
		}
		if prof.StreamableHTTP() {
			endpoint := streamable.Endpoint{URL: daemonURL, CA: caCert, Headers: extraHeaders, Session: id.Session, Timeout: resolveRequestTimeout(f, prof)}
			if prof.Auth == "bearer" {
				endpoint.Token = os.Getenv("MCP_PROXY_TOKEN")
			}
			ctx, stop := signal.NotifyContext(ctx, syscall.SIGINT, syscall.SIGTERM)
			defer stop()
			if role == "health" {
				if err := endpoint.Health(ctx); err != nil {
					return fmt.Errorf("health check failed: %w", err)
				}
				_, _ = fmt.Fprintln(stderr, "mcp-proxy: ok")
				return nil
			}
			go forceExitOnSecondSignal(ctx, stderr)
			return endpoint.Run(ctx, stdin, stdout)
		}
		switch role {
		case "health":
			if prof.Auth == "challenge-response" {
				local, err := prof.RunDirectory.Discover()
				if err != nil {
					return &profileRejectedError{err: err}
				}
				if err := local.Health(ctx); err != nil {
					return fmt.Errorf("health check failed: %w", err)
				}
				_, _ = fmt.Fprintln(stderr, "mcp-proxy: ok")
				return nil
			}
			return runHealthCheck(ctx, daemonURL, extraHeaders, caCert, stderr, logger)
		case "hook":
			if prof.Hooks == "http" {
				return hook.Post(ctx, prof, f.hookEvent, f.hookAsync, extraHeaders, stdin, stdout, logger)
			}
			return runHook(daemonURL, f.hookEvent, f.hookAsync, id, extraHeaders, caCert, stdin, stdout, stderr, logger)
		default:
			var current, refused config.Local
			prepare := func(ctx context.Context) (string, map[string]string, error) {
				if prof.Auth != "challenge-response" {
					return daemonURL, extraHeaders, nil
				}
				local, err := prof.RunDirectory.Discover()
				if err != nil {
					return "", nil, err
				}
				if local.SameCredential(refused) {
					return "", nil, errors.New("waiting for replacement credentials")
				}
				current = local
				h, err := local.Authorize(ctx, extraHeaders)
				return local.URL("ws", prof.URL), h, err
			}
			suspend := func() bool {
				refused = current
				return prof.Auth == "challenge-response"
			}
			return runProxy(prepare, suspend, id, caCert, resolveRequestTimeout(f, prof), stdin, stdout, stderr, logger)
		}
	})
}

// resolveURL allows a positional override for unversioned profiles.
func resolveURL(args []string, prof config.Profile) string {
	if len(args) == 1 && args[0] != "" {
		return args[0]
	}
	return prof.URL
}

// resolveRequestTimeout applies the precedence: --request-timeout beats the
// profile's request_timeout beats the default.
func resolveRequestTimeout(f *flags, prof config.Profile) time.Duration {
	switch {
	case f.requestTimeoutSet:
		return f.requestTimeout
	case prof.RequestTimeout > 0:
		return prof.RequestTimeout
	default:
		return reconnect.DefaultRequestTimeout
	}
}

// helpTemplate produces plain-text --help output — no colour, no markdown,
// with the environment block appended after the flag list.
const helpTemplate = `{{.Long}}

Usage:
  {{.UseLine}}
  mcp-proxy version

Flags:
{{.LocalFlags.FlagUsages}}
Environment:
  MCP_PROXY_TOKEN          Bearer token added to the WebSocket upgrade
  MCP_PROXY_DEBUG          1|true to enable DEBUG in the private log
  PUNT_TELEMETRY           off to disable all Punt Labs telemetry
  MCP_PROXY_TELEMETRY      off to disable mcp-proxy telemetry
  MCP_PROXY_PING_INTERVAL  WebSocket ping cadence (default 5s)
  MCP_PROXY_PONG_TIMEOUT   Pong wait after each ping (default 2s)

Examples:
{{.Example}}

Exit codes:
  0  Success
  1  Runtime error (dial failure, daemon error, unclean shutdown)
  2  Usage error (unrecognized flag, missing required argument)
`

// usageTemplate is what cobra prints on a parse error. Kept short because
// main() also emits the 'mcp-proxy: <err>' line.
const usageTemplate = `Usage:
  {{.UseLine}}
  mcp-proxy version
`
