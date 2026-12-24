# Changelog

All notable changes to this project will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/).

## [Unreleased]

### Fixed

- WebSocket reconnects back off across immediate drops until MCP initialization succeeds. After authorization denial, the proxy keeps stdio open, detects rotated credentials and rechecks server-side grants with capped delays. It honors `Retry-After` and keeps mismatched endpoints blocked.
- If a WebSocket disconnects after a write succeeds or fails, each unanswered application call receives one delivery-uncertain error. The proxy never replays these calls. Unsent messages keep their order and deadlines.

## [0.7.0] - 2026-12-19

### Added

- Named profiles can bridge stdio to stateful MCP Streamable HTTP servers.
  Each process negotiates its own session and receives asynchronous events.
  Concurrent calls can finish while another call waits or is cancelled.

- Profiles can select HTTP POST hooks with a validated event path and
  waiting or asynchronous delivery. WebSocket hooks remain available.

- Private run-directory profiles discover the loopback listener and obtain
  a fresh, single-use binding on every connection.

- Versioned profiles select Claude identity headers or `harness = "none"`.

- `--check-config` validates a versioned TOML profile offline. Use
  `--profile-version 1` to require the version 1 schema.

### Changed

- `install` and `install.sh` fetch the v0.7.0 binary and checksum manifest,
  verify the exact asset and version before replacement, and no longer
  require Claude Code or Git or register a plugin marketplace.

- `--config NAME` requires an installed file and matching section. Missing
  profiles no longer select a default URL or trigger local discovery.
  Install the daemon's profile before upgrading its launcher. Explicit
  unversioned profiles and direct WebSocket URLs remain supported.

## [0.6.0] - 2026-12-11

### Fixed

- Concurrent Claude Code sessions now reach the daemon with distinct
  session keys. The proxy sends `session_key` from `CLAUDE_CODE_SESSION_ID`
  instead of the process id of the topmost `claude` ancestor, which could
  name several sessions with one key. `--hook` also sends a new `run`
  parameter from `CLAUDE_PID`, which Claude Code sets for hooks and not for
  MCP servers. An absent, empty or unusable value is left out of the URL,
  and a `session_key` or `run` already in the daemon URL is removed. The
  proxy no longer runs `ps` (DES-022).
- `--health` no longer sends `session_key=0`.
- A WebSocket upgrade rejected with an HTTP reply reports the status code.
- A tool call made while the daemon is unreachable no longer waits without
  limit. The proxy holds the message for at most the request timeout
  (30 s by default), then answers the request with a JSON-RPC error
  (code -32000, `mcp-proxy: daemon unreachable for 30s`) and keeps
  retrying the connection. An expired notification, or a reply from
  Claude Code to the daemon, is dropped and counted in a warning (DES-021).
- The proxy exits when stdin closes even while the daemon is unreachable,
  including when more than 64 messages were waiting and when a connection
  attempt is in progress. Before, a proxy whose client exited during an
  outage kept retrying the daemon forever.
- A broken stdout ends the proxy. Before, it reconnected again and again
  while every reply was lost.
- Connection-failure warnings now say why: a keepalive timeout logs
  `timeout`, a broken stdout `stdout_closed`, and a daemon that dies
  `connection_reset`, `broken_pipe`, `connection_closed` or
  `unexpected_eof`, where all of these logged `unclassified`. A daemon read error is no longer replaced by "context
  canceled", and a reader failure at shutdown is logged.
- Cancelling the proxy (SIGINT, SIGTERM) during an outage always reports
  the cancellation instead of sometimes exiting as if stdin had closed.
- Messages dropped because stdin closed during an outage are counted in a
  warning; their content is never logged.

### Removed

- The unused WebSocket error accessors and their write-only state in the mock daemon.

### Added

- `--request-timeout <duration>` flag and `request_timeout` profile key set
  how long a message waits for an unreachable daemon (default 30s). The
  flag wins over the profile; zero, negative and empty values are
  rejected, and `--version` does not combine with it.

- An Ethos snapshot profile for the full Linux amd64 handoff gate, with a
  pinned offline runtime and a Go vulnerability database refreshed separately
  by Ethos. Live checks continue to use the public vulnerability database.
- biff is enabled for this repo (`.punt-labs/biff/enabled`). A new
  `Biff CI Notifications` workflow (`.github/workflows/biff-notify.yml`) posts
  a biff relay notification when a push-triggered Docs, Lint, Release, or Test
  run fails. It uses the org `BIFF_RELAY_TOKEN` secret and `BIFF_RELAY_URL`
  variable; pull-request runs and successful runs send nothing.

### Changed

- Proxy, hook, and health diagnostics now use a private, shared rotating
  log at `~/.punt-labs/mcp-proxy/logs/mcp-proxy.log`. `MCP_PROXY_DEBUG=1`
  or `true` enables DEBUG in that file instead of selecting a separate path.
  Startup warns once on stderr and continues without file diagnostics if the
  shared rotation lock cannot be acquired within two seconds.
- Usage telemetry records operation duration and outcome in a private local
  SQLite store; it can be disabled independently of diagnostic logging.
- Generated Ethos agent edit hooks now use advisory, read-only Go formatting
  checks instead of running `make check` after every edit. The project check
  set blocks formatting/vet failures at commit and runs the full gate at
  handoff with a twenty-minute budget (DES-019; requires ethos 5.2.0).
- Linear is the tracker of record (Punt Labs team, label `repo:mcp`).
  The beads tracker is removed: `.beads/`, the `BEADS_*` block in
  `.envrc`, the `bd` gitattributes merge driver, the `bd` permission
  entry, and every `bd` instruction in `CLAUDE.md` and `AGENTS.md`.

### Security

- Clear 3 open Dependabot alerts (1 high): `google.golang.org/grpc`
  1.83.1 → 1.83.2 (GHSA-2v4p-qf9q-27wj) and the `go.opentelemetry.io/otel`
  modules 1.45.0 → 1.47.0 (GHSA-q7gw-24fr-5p69). testify
  1.11.1 → 1.12.1 comes along as a requirement of otel 1.47.0.

- Go toolchain bumped from go1.26.10 to go1.26.11, fixing standard-library
  advisory GO-2026-6859 (net/http `MaxBytesReader` header race) that
  `govulncheck` flags in the shipped binary.
- Go moves to 1.27 (`go 1.27.0`, toolchain go1.27.5). Every module is
  updated to its latest release, among them `coder/websocket` 1.8.14 →
  1.8.16, `modernc.org/sqlite` 1.46.1 → 1.64.0, `spf13/cobra` 1.10.1 →
  1.10.2, `punt-observe-go` to 2026-12-01, otel 1.47.0 → 1.48.0 and grpc
  1.83.2 → 1.85.1. `golang.org/x/net` 0.60.0 → 0.65.0 clears GO-2026-6866
  and GO-2026-6860, which `govulncheck` reported in a required module.
- The lint tools move to releases that read Go 1.27 packages: staticcheck
  0.7.0 → 0.8.2, golangci-lint 2.12.1 → 2.16.0, govulncheck 1.7.0 → 1.10.0.
  staticcheck 0.7.0 failed `make check` under Go 1.27 ("export data version
  5 is greater than maximum supported version 2").

## [0.5.0] - 2026-10-22

### Added

- `mcp-proxy version` subcommand. Prints `mcp-proxy <semver>` and exits 0.
  `--version` continues to work identically. (mcp-proxy-6cx)

### Changed

- CLI is now built on [cobra](https://cobra.dev/) instead of a hand-rolled
  `flag`-based parser. All existing argv shapes continue to work
  (`mcp-proxy <url>`, `mcp-proxy --health <url>`,
  `mcp-proxy <url> --hook <event>`, `mcp-proxy --config <profile>`, in
  either order). See DES-017. (mcp-proxy-6cx)
- Source layout: the CLI entry point moved from repo-root `main.go` to
  `cmd/mcp-proxy/main.go`. Consumers who install from source must run
  `go install github.com/punt-labs/mcp-proxy/cmd/mcp-proxy@latest`.
  Binary consumers (release download, `install.sh`) are unaffected.
- Stripped-binary size on linux/amd64 grew from **7,110,818 to
  9,232,546 bytes** (+2,121,728, +29.8%) — cost of adding cobra + pflag.
  `file dist/mcp-proxy-linux-amd64` still reports "statically linked".

### Fixed

- `mcp-proxy --help` and `mcp-proxy -h` now print usage and exit 0.
  Previously, `--help` was treated as a URL positional and the proxy
  entered the reconnect loop. (mcp-proxy-6cx)

- `.gitignore` no longer excludes `.claude/settings.json`. The bare `.claude/`
  directory rule excluded it outright, and git cannot re-include a file whose
  parent directory is excluded — so the committed permission config survived in
  version control only because it predated the rule. Adopted the pattern from
  biff: `.claude/*` (a file glob, anchored to the repo root, leaving the
  negation live), `!.claude/settings.json`, and `*/**/.claude/` to restore the
  any-depth coverage the bare rule provided. (pkit-rc97)

- Removed two dead `Write(path)` deny rules (`Write(.env)`, `Write(.envrc)`) from
  `.claude/settings.json`. Claude Code matches path-scoped rules under
  `Edit(path)` only — that one form covers Write, Edit, and NotebookEdit — so a
  `Write(path)` rule matched nothing and printed a startup warning every session.
  Enforcement is unchanged: `Edit(.env)` and `Edit(.envrc)` remain and are what
  actually blocks writes to those files. (mcp-ptd)

### Security

- Go toolchain bumped from go1.26.6 to go1.26.10, fixing standard-library
  advisories GO-2026-6809 (crypto/x509) and GO-2026-6617 (net/http) that
  `govulncheck` flags in the shipped binary.

## [0.4.1] - 2026-04-09

### Fixed

- Replay MCP `initialize`/`notifications/initialized` handshake on WebSocket
  reconnect. Daemons that open a fresh server session per connection (quarry,
  biff, vox) no longer hang after a daemon restart — the proxy automatically
  re-establishes the MCP handshake. (mcp-lo3)

## [0.4.0] - 2026-04-01

### Added

- `ca_cert` field in profile TOML (`~/.punt-labs/mcp-proxy/<profile>.toml`) —
  path to a PEM CA certificate for TLS verification. When set, WebSocket dials
  use a custom cert pool pinned to that CA (system roots excluded). Required for
  quarry remote connections over `wss://` with a self-signed CA.
- `CACertError` typed error for cert-file load failures (missing file, invalid PEM).

### Security

- TLS minimum version raised to TLS 1.3 when a CA cert path is configured.

## [0.3.0] - 2026-03-30

### Added

- `--config <profile>` flag reads `~/.punt-labs/mcp-proxy/<profile>.toml`, extracting `[<profile>].url` and `[<profile>.headers]` for use as daemon URL and WebSocket upgrade headers
- Config file permission enforcement: exits with error if file permissions are wider than 0600
- `internal/config` package for profile loading with silent fallback to `ws://localhost:8420/mcp` when file or section is absent

## [0.2.0] - 2026-03-13

### Added

- `--version` flag prints the binary version (`dev` locally, release version in published binaries)
- WebSocket keepalive with ping/pong liveness detection (5s/2s defaults, configurable via env vars)
- `install.sh` following punt-labs convention (platform detection, SHA256 verification, marketplace registration)
- `docs/daemon-guide.md` — how to build a daemon compatible with mcp-proxy

### Changed

- Makefile: `build` and `dist` targets inject version via `-ldflags` (`make build VERSION=X.Y.Z`)
- Release workflow uses Makefile targets (`make lint test`, `make dist`) instead of inline commands
- Static build enforcement: `CGO_ENABLED=0` on all build targets
- README reframed around runtime protection with simplified install section

## [0.1.0] — 2026-03-12

### Added

- Hook relay mode (`--hook`) for one-shot JSON-RPC calls from Claude Code hook scripts to the daemon
- Async hook mode (`--hook --async`) for fire-and-forget notifications with graceful close
- Dedicated `/hook` WebSocket endpoint (no MCP subprotocol, no initialize handshake)
- Automatic reconnect with exponential backoff when daemon disconnects (250ms–5s)
- Message preservation across reconnects — no messages lost during daemon restart
- `--health` flag for liveness probes (`mcp-proxy --health ws://localhost:8420/mcp`)
- Bidirectional JSON-RPC forwarding between stdio and WebSocket daemon
- Session identity resolution via process tree walking (ported from biff)
- WebSocket transport with typed connection errors
- Debug file logging via `MCP_PROXY_DEBUG` environment variable
- Double-signal handling: first SIGINT/SIGTERM graceful, second force-exits
- Z specification with ProB model checking (6 states, 43 transitions, all invariants verified)
- Mock daemon test infrastructure for integration testing
- E2E binary tests with build tag `e2e`
- TTF partition tests derived from Z specification (21 testable partitions covered)
- Hardening tests: 1MB boundary, broken stdout, partial line + EOF, exit timing
- GitHub Actions release workflow — cross-compile + SHA256 checksums on `v*` tags
- Install docs: Homebrew, `go install`, binary download
- Quarry integration tests: real MCP roundtrip through proxy to quarry daemon
- Bearer token authentication via `MCP_PROXY_TOKEN` environment variable for remote/authenticated daemons

### Fixed

- WebSocket dial now negotiates `mcp` subprotocol (required by MCP SDK WebSocket transport)
- Flaky `TestHardening_PartialLineBeforeEOF` — poll daemon received messages instead of asserting immediately after bridge shutdown
