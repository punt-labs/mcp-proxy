# mcp-proxy Design Decision Log

This file is the authoritative record of design decisions, prior approaches, and their outcomes. **Every design change must be logged here before implementation.**

## Rules

1. Before proposing ANY design change, consult this log for prior decisions on the same topic.
2. Do not revisit a settled decision without new evidence.
3. Log the decision, alternatives considered, and outcome.

---

## System Architecture

```text
MCP bridge (long-running, bidirectional, reconnecting):

                    stdio                      WebSocket
Claude Code ◄──────────────► mcp-proxy ◄──────────────────────► daemon
             MCP JSON-RPC    (static Go       ws://host/mcp     (one process)
             (NDJSON)         binary)

Hook relay (one-shot, per-event):

                    stdin/stdout                WebSocket
Hook script ──────────────────► mcp-proxy ──────────────────────► daemon
             JSON payload       (same Go        ws://host/hook    (same process)
                                 binary)

Health check (one-shot, no payload):

mcp-proxy --health ws://host/mcp ──► dial + close ──► exit 0/1
```

**MCP bridge** is transparent — messages are opaque byte sequences forwarded without modification. **Hook relay** constructs a JSON-RPC envelope around the hook payload and inspects the response for success/error (a deliberate exception to opaque forwarding). **Health check** sends no payload.

### Package Map

| Package | What It Does |
|---------|-------------|
| `main` | Entry point: parse args, health check, hook relay, reconnecting proxy, signal handling |
| `internal/bridge` | Bidirectional stdin↔WebSocket forwarding (two goroutines + WaitGroup) |
| `internal/hook` | One-shot JSON-RPC relay for hook scripts (sync request/response, async notification) |
| `internal/reconnect` | Reconnecting bridge: stdin channel, per-connection goroutines, backoff |
| `internal/transport` | WebSocket dial with typed errors, session key injection, bearer token auth |
| `internal/session` | Process-tree walking to resolve Claude Code session key |
| `cmd/mcp-proxy/observe.go` | Shared private diagnostics and local usage telemetry |
| `internal/testutil` | Mock daemon (`httptest.Server` + WebSocket), stdio pipe helpers |
| `internal/e2e` | Black-box binary tests (build tag `e2e`) |
| `internal/integration` | Real daemon roundtrip tests (build tag `integration`) |

---

## DES-001: Transport — WebSocket

**Date:** 2026-03-11
**Status:** SETTLED
**Topic:** Proxy-to-daemon transport protocol

### Design

Use **WebSocket** (`github.com/coder/websocket`) for the proxy-to-daemon connection. The daemon adds a WebSocket upgrade endpoint at `/mcp` on its existing HTTP server.

### Why

Three constraints drove the decision:

1. **Bidirectional push is required.** A subset of MCP daemons need to push server-initiated messages (`notifications/tools/list_changed`, progress notifications, interaction events). HTTP cannot deliver unsolicited messages.
2. **Built-in framing and keepalive.** WebSocket provides RFC 6455 message framing and ping/pong keepalive. Raw Unix sockets require DIY framing (~20 lines) and DIY keepalive (~20 lines) — small but must be correct.
3. **Composes with an existing HTTP server.** A daemon that already has an HTTP server (`serve` subcommand, health endpoint, etc.) can add a WebSocket upgrade on the same port. One port serves HTTP clients and WebSocket proxy connections.

### Rejected: HTTP

Fails constraint 1. No server push. Workarounds (SSE sidecar, polling, file watching) add complexity that erodes HTTP's simplicity advantage.

### Rejected: Raw Unix Domain Socket (NDJSON)

Solves push. SageOx ships this in production and chose NDJSON for debuggability (`echo '{"type":"ping"}' | socat - UNIX:/path/sock`). But reimplements what WebSocket provides (framing, keepalive), and is local-only (no cross-machine future).

### Trade-off Accepted

WebSocket requires a third-party Go library (`github.com/coder/websocket` — not in stdlib). This is the only external dependency beyond testify. Acceptable given what it provides.

---

## DES-002: Session Identity — Process Tree Walking

**Date:** 2026-03-11
**Status:** SUPERSEDED by DES-022
**Topic:** How the proxy identifies which Claude Code session spawned it

Superseded by DES-022. The proxy reads `CLAUDE_CODE_SESSION_ID` and
`CLAUDE_PID` from its environment and no longer reads the process tree.

### Design

Parse `ps -eo pid=,ppid=,comm=`, walk upward from the proxy's PID, and return the PID of the **topmost** `claude` ancestor. Pass the session key as `?session_key=<pid>` on the WebSocket upgrade request.

### Why

The proxy is always a direct descendant of Claude Code (spawned as an MCP stdio subprocess). The topmost `claude` ancestor is the stable session identity — not the nearest, because Claude spawns child `claude` processes.

### Why Topmost

Claude Code's process tree: `claude (main) → claude (child) → mcp-proxy`. The child claude PID changes on reconnect. The main claude PID is stable for the session lifetime.

### Fallback

If no `claude` ancestor is found (e.g., running the proxy manually for testing), falls back to `os.Getppid()`. This preserves pre-DES-011a behavior.

### Platform Differences

macOS `ps` reports full paths (`/Applications/Claude.app/.../claude`). Linux reports basenames (`claude`). The algorithm uses `path.Base()` to normalize.

---

## DES-003: Concurrency Model — Two Goroutines + WaitGroup

**Date:** 2026-03-11
**Status:** SETTLED
**Topic:** How the bridge handles concurrent stdin reads and daemon writes

### Design

Two goroutines sharing one WebSocket connection, coordinated by `sync.WaitGroup` with context cancellation:

1. **Scanner goroutine**: `bufio.Scanner` on stdin → `conn.Write()` to daemon
2. **Reader goroutine**: `conn.Read()` from daemon → `fmt.Fprintf()` to stdout

Either goroutine cancels the shared context on completion or error. `sync.Mutex` serializes stdout writes.

### Why Not errgroup

`errgroup` would also work, but adds an import for two goroutines. The explicit WaitGroup + context pattern is more transparent about shutdown semantics: stdin EOF triggers clean WebSocket close, which triggers reader exit, which completes the WaitGroup.

### Shutdown Sequence

**Stdin EOF (clean):**

1. Scanner goroutine reaches EOF → cancels context
2. Reader goroutine sees context cancellation → exits, closes stdin (unblocks scanner if stuck)
3. WaitGroup completes → `Run()` returns nil

**Daemon disconnect:**

1. Reader goroutine gets WebSocket error → cancels context, closes stdin
2. Scanner goroutine sees write error or stdin close → exits
3. WaitGroup completes → `Run()` returns daemon error

**Signal (SIGINT/SIGTERM):**

1. `main.go` cancels context via `signal.NotifyContext`
2. Both goroutines see context cancellation → exit
3. Second signal force-exits via `forceExitOnSecondSignal` goroutine

### Race Safety

`-race` is mandatory for all test runs. The proxy's two goroutines share `conn` (safe — coder/websocket is concurrent-safe for one reader and one writer) and `stdout` (serialized by mutex).

---

## DES-004: Message Format — Opaque NDJSON

**Date:** 2026-03-11
**Status:** SETTLED
**Topic:** Whether the proxy should parse JSON-RPC messages

### Design

The proxy treats messages as **opaque byte sequences**. No JSON parsing, no schema validation, no message routing. `bufio.Scanner` reads lines from stdin, each line becomes one WebSocket text message. Each WebSocket message received becomes one stdout line.

### Why

1. **Transparency.** The proxy doesn't need to understand MCP to forward it. The daemon is the real MCP server.
2. **Zero-copy efficiency.** No allocation for JSON parse/serialize per message.
3. **Forward compatibility.** New MCP methods, new JSON-RPC fields, protocol extensions — all pass through unchanged.
4. **Simplicity.** No JSON-RPC types, no error mapping, no message ID tracking.

### MCP stdio Format

MCP over stdio uses **newline-delimited JSON-RPC 2.0** (one JSON object per line), not the LSP `Content-Length` header format. This was confirmed by reading the MCP specification. The proxy's `bufio.Scanner` line-oriented approach matches this exactly.

---

## DES-005: Daemon Lifecycle — Not The Proxy's Job

**Date:** 2026-03-11
**Status:** SETTLED
**Topic:** Should the proxy start the daemon if it's not running?

### Design

**No.** The proxy assumes the daemon is running. If it can't connect, it exits with code 1 and a clear error message to stderr. Daemon lifecycle is managed externally (launchd/systemd, shell script, user invocation).

### Why

1. **Single responsibility.** The proxy does one thing: bridge stdio to WebSocket. Adding daemon management creates coupling and complexity.
2. **Platform differences.** launchd (macOS) vs systemd (Linux) vs manual. Each daemon project may have different requirements.
3. **SageOx lesson.** SageOx's daemon management includes restart loop detection, exponential backoff, and inactivity timeout. This is daemon-specific logic that doesn't belong in a generic proxy.
4. **Beads lesson.** Beads deleted 24K lines of daemon code. Keep the proxy small.

### Future

Individual daemon projects may add auto-start logic to their own installers or launch agents. The proxy stays agnostic.

---

## DES-006: Debug Logging — File-Only via MCP_PROXY_DEBUG

Superseded by [DES-018](#des-018-shared-diagnostics-and-usage-telemetry).

**Date:** 2026-03-11
**Status:** SETTLED
**Topic:** How the proxy exposes diagnostic information

### Design

Debug logging is off by default and controlled by `MCP_PROXY_DEBUG`:

| Value | Behavior |
|-------|----------|
| unset / empty | No logging (nop logger, zero-cost calls) |
| `1` or `true` | Log to `$TMPDIR/mcp-proxy-<pid>.log` |
| any other value | Treated as file path |

Uses `slog.Logger` with `slog.LevelDebug`. All log entries include structured fields (message sizes, connection events, errors).

### Why File-Only

**Stdout is the data channel.** MCP JSON-RPC messages flow through stdout — any diagnostic output would corrupt the protocol stream. Stderr is also risky: some MCP clients capture stderr, and mixed diagnostics/error output is hard to parse.

File logging provides clean separation: data on stdout, errors on stderr, diagnostics in a file.

### Why slog

`slog` is stdlib (Go 1.21+), structured, and has zero-cost disabled paths. The `Nop()` logger discards at the handler level, so disabled `logger.Debug()` calls don't allocate.

### Test Logger

`NewTestLogger(t)` sends log messages to `t.Log()`. Go shows them when a test fails or when run with `-v`.

---

## DES-007: Bearer Token Authentication — MCP_PROXY_TOKEN

**Date:** 2026-03-12
**Status:** SETTLED
**Topic:** How the proxy authenticates with remote or secured daemons

### Design

If `MCP_PROXY_TOKEN` is set, the proxy sends `Authorization: Bearer <token>` on the WebSocket upgrade request. No token means no header.

```bash
MCP_PROXY_TOKEN=your-api-key mcp-proxy wss://remote-host/mcp
```

### Why Environment Variable

MCP server configurations (`claude_desktop_config.json`, `plugin.json`) support `env` blocks for injecting environment variables, but have no mechanism for secrets in `args`. Environment variables are the standard channel for secrets in the MCP ecosystem.

### Why Bearer

Bearer tokens are the most common HTTP auth scheme for API keys. The header is set on the HTTP upgrade request (before WebSocket is established), which is the standard WebSocket authentication point.

### Rejected: Multiple Auth Schemes

Only Bearer is supported. Adding Basic, custom headers, or mTLS would increase surface area without evidence of demand. The proxy can add schemes later if needed — the current design doesn't preclude it.

### Rejected: Config File

A config file for a single env var would be over-engineering. If the proxy ever needs multiple config knobs, a file may make sense — but the current interface (one URL arg + two optional env vars) is sufficient.

---

## DES-008: Signal Handling — Double-Signal Pattern

**Date:** 2026-03-11
**Status:** SETTLED
**Topic:** How the proxy handles SIGINT and SIGTERM

### Design

Two-phase signal handling:

1. **First signal:** Cancels context via `signal.NotifyContext`. Bridge goroutines see cancellation and shut down gracefully (close WebSocket, drain pending writes).
2. **Second signal:** `forceExitOnSecondSignal` goroutine calls `os.Exit(1)` immediately.

### Why Two Phases

Graceful shutdown matters: an abrupt exit can leave the daemon with a half-open WebSocket connection that won't be cleaned up until the keepalive timeout. But if graceful shutdown hangs (blocked on stdin read, unresponsive daemon), the user needs an escape hatch.

This is the standard Go pattern — `kubectl`, `docker`, and most Go CLI tools use the same two-signal approach.

---

## DES-009: Reconnect on Daemon Disconnect

**Date:** 2026-03-12
**Status:** SETTLED
**Topic:** Proxy behavior when the daemon restarts or disconnects

### Design

The proxy reconnects automatically with exponential backoff (250ms, 500ms, 1s, 2s, 4s, 5s cap). Dial failures and disconnects share the schedule until the daemon returns a successful `initialize` result. `internal/reconnect` continues reading stdin and expiring requests during suspension.

HTTP 401/403 during authorization or upgrade and WebSocket close 1008 suspend application traffic. A grant can change without changing a credential. The proxy probes access non-interactively after 5, 10, 20, 40, then 60 seconds indefinitely. Local rotation checks use the faster reconnect schedule. A valid `Retry-After` date or delay sets a lower bound for all network attempts. An accepted upgrade must answer a control ping and complete any cached initialization before application writes resume.

An invalid private listener proof indicates a possible port takeover. Only a local port or token change permits another proof exchange. A changed profile endpoint, CA or routing header cannot redirect the suspended session. No access probe bypasses those checks.

### Why bridge.Run Can't Be Looped

`bridge.Run`'s daemon reader goroutine closes stdin to unblock the scanner on disconnect. Once `os.Stdin` is closed, it can't be reopened. A simple `for { dial(); bridge.Run() }` loop breaks on the second iteration.

### Architecture

```text
os.Stdin → [stdin goroutine] → chan []byte → [writer] → conn → daemon
                                                          ↑ new conn on reconnect
daemon → conn → [reader goroutine] → stdout
          ↑ new goroutine on reconnect
```

**Stdin goroutine** (process lifetime): reads lines via `bufio.Scanner`, copies bytes, sends to buffered channel. Closes channel on EOF.

**Per-connection**: writer reads from channel, writes to conn. Reader reads from conn, writes to stdout. Either can trigger reconnect.

**Message preservation**: the proxy holds lines until their first write attempt. A failed write or a lost connection before a reply leaves delivery uncertain. After the reader stops, the proxy reports each unanswered application request once to the active client. Only MCP lifecycle frames are replayed (DES-016).

### Key Coordination Detail

The reader goroutine cancels `connCtx` when it detects daemon disconnect. This unblocks the writer's `select` on `<-connCtx.Done()`. The main loop then calls `conn.CloseNow()` and waits for the reader to exit before starting a new connection (no concurrent stdout writes).

On stdin EOF, the writer cancels `connCtx` to unblock the reader's `conn.Read()`, then waits for it to exit. This prevents the 5-second stall that would occur if the deferred `connCancel` ran after `<-readerDone`.

### Rejected: Looping bridge.Run

Stdin close is irreversible. Even with an `io.Pipe` wrapper, the bridge's "close stdin to unblock scanner" pattern is fundamentally at odds with process-lifetime stdin reading.

### Rejected: Separate Reconnect Binary

A wrapper script that restarts the proxy would lose in-flight messages and require re-resolving the session key. Reconnect belongs inside the proxy.

### Backpressure

Superseded by DES-021. A message waiting for the daemon is held for at most a deadline (30 s by default), then answered with an error. The proxy keeps reading stdin during an outage, so it always sees stdin close.

### Trade-off Accepted

The `internal/bridge` package remains unchanged — it's still the right primitive for unit testing the bidirectional forwarding logic in isolation. The reconnect package is a higher-level coordinator that uses the same WebSocket operations but manages connection lifecycle.

---

## DES-010: Health Check Flag

**Date:** 2026-03-12
**Status:** SETTLED
**Topic:** Liveness probe for daemon availability

### Design

`mcp-proxy --health <url>` — dial with no session identity, close immediately, exit 0/1. Prints `mcp-proxy: ok` or `mcp-proxy: health check failed: <error>` to stderr. Timeout is `DialTimeout + 1s` (safety net beyond Dial's internal timeout).

### Why

Three call sites need daemon liveness checks:

1. **Daemon `doctor` commands** — health check embedded in a CLI diagnostics subcommand.
2. **launchd `KeepAlive` / systemd `ExecStartPre`** — restart the daemon if it stops responding.
3. **CI** — verify a daemon is running before a test suite that depends on it.

### Rejected: Separate Health Check Binary

A `mcp-proxy-health` binary would duplicate URL parsing, auth setup, and transport code. A single flag on the existing binary is simpler and ensures the health check uses the same transport path as the proxy.

---

## DES-011: Hook Relay Mode

**Amendment (2026-12-19).** Versioned profiles select WebSocket JSON-RPC,
HTTP POST or disabled hooks. A single URL and credential policy covers
both the bridge and hooks. POST preserves the original JSON bytes and
does not follow redirects. The wrapper chooses whether to block an edit
on failure. A waiting call requires 200; an asynchronous call requires
202 and returns no response body to the harness. The original unversioned
HTTP integration retains its successful 2xx response contract until migration.

In a Linux loopback comparison, 50 fresh compiled processes per transport
ran a waiting PreToolUse hook after five warmups. Timing included process
startup, a local synthetic reply and process exit, with telemetry off and
no authentication. The earlier WebSocket binary took 18.0 ms median,
22.7 ms p95 and 33.9 ms maximum. HTTP took 18.8 ms median, 27.0 ms p95
and 27.4 ms maximum. Both stayed below 100 ms. Remote latency and daemon
operation time are separate from these measurements.

**Date:** 2026-03-12
**Status:** SETTLED
**Topic:** One-shot CLI mode for Claude Code hook scripts to reach the daemon

### Problem

Claude Code hooks are shell scripts with brutal latency budgets:

| Hook Event | Budget | Nature |
|-----------|--------|--------|
| `PreToolUse` | < 100ms | Sync (blocking) |
| `UserPromptSubmit` | < 100ms | Sync (blocking) |
| `PostToolUse` | < 200ms | Async (observational) |
| `Stop` | < 200ms | Sync (blocking) |
| `SessionStart` | < 500ms | Sync (blocking) |
| `Notification` | unlimited | Async |
| `SessionEnd` | unlimited | Async |

Python import tax makes these budgets impossible to meet through normal CLI invocation: a full daemon-owning Python CLI takes seconds to import before its first line of user code runs. Even lightweight stdlib-only entry points still miss the 100ms budget by an order of magnitude. A static Go binary that opens one WebSocket connection is the right shape for hook-latency work.

### Design

A new `--hook` mode on `mcp-proxy` makes one-shot WebSocket calls to the daemon on a dedicated `/hook` endpoint, using the same auth and transport as the MCP bridge mode.

```bash
# Sync hook (round-trip): sends JSON-RPC request, waits for response, prints to stdout
mcp-proxy <url> --hook <event> < payload.json

# Async hook (fire-and-forget): sends JSON-RPC notification, exits immediately
mcp-proxy <url> --hook --async <event> < payload.json
```

The `<url>` is the base daemon URL (e.g., `ws://localhost:8080`). The proxy appends `/hook` for hook relay mode. For MCP bridge mode, the user passes the full URL including path (e.g., `ws://localhost:8080/mcp`) — the proxy dials it verbatim. This keeps hook invocations simple (same base URL, proxy appends the endpoint) while bridge mode remains explicit about the daemon's MCP path.

**Wire protocol — JSON-RPC over WebSocket at `/hook`:**

Sync hooks send a JSON-RPC **request** (has `id`). The proxy reads messages until it receives one whose `id` matches, discarding any others.

```jsonc
// → daemon
{"jsonrpc": "2.0", "method": "hook/SessionStart", "id": 1, "params": { /* stdin payload */ }}
// ← daemon
{"jsonrpc": "2.0", "id": 1, "result": {"additionalContext": "..."}}
```

Async hooks send a JSON-RPC **notification** (no `id`). The proxy performs a graceful WebSocket close and exits.

```jsonc
// → daemon (no id = notification, no response expected)
{"jsonrpc": "2.0", "method": "hook/SessionEnd", "params": { /* stdin payload */ }}
```

**Usage in hook scripts:**

```bash
#!/usr/bin/env bash
[[ -f "$HOME/.punt-hooks-kill" ]] && exit 0
# Fast gate: skip if the caller has not opted in for this project
[[ -f "$REPO_ROOT/.enabled" ]] || exit 0

# Stdin from Claude Code passes through to daemon
mcp-proxy ws://localhost:8080 --hook SessionStart
```

### Why Separate `/hook` Endpoint

The `/mcp` endpoint speaks the MCP protocol, which requires an `initialize` → `initialized` handshake before processing messages. A hook connection that sends `hook/SessionStart` without this handshake would either be rejected or force every daemon to maintain a pre-initialization fast path.

A dedicated `/hook` endpoint avoids this entirely:

- No MCP initialization handshake required
- No `mcp` WebSocket subprotocol negotiation
- Daemon can reason independently about hook handler requirements vs MCP tool requirements
- Clean separation of concerns in daemon route handlers

Both endpoints share the same HTTP server, the same bearer token auth (`Authorization` header on upgrade), and the same session identity mechanism (`?session_key=<pid>`). One transport, one auth, two URL paths.

### Why JSON-RPC Distinguishes Sync vs Async

JSON-RPC 2.0 already defines the distinction:

- **Request** (has `id`): server MUST reply. Caller blocks until response.
- **Notification** (no `id`): server MUST NOT reply. Caller exits immediately.

The `--async` flag on the CLI maps directly to "send a notification instead of a request." No new protocol concepts needed.

### Method Naming

Methods use `hook/<EventName>` where `<EventName>` matches Claude Code's PascalCase event names: `PreToolUse`, `PostToolUse`, `SessionStart`, `SessionEnd`, `Stop`, `UserPromptSubmit`, `Notification`, `PreCompact`. The proxy passes the event name from the CLI argument directly — no case conversion. Daemon code pattern-matches on these names.

### Session Identity

Hook relay sends `?session_key=<CLAUDE_CODE_SESSION_ID>&run=<CLAUDE_PID>` on the WebSocket upgrade, each omitted when absent or unusable (DES-022). Unlike MCP bridge mode, which sends only `session_key`, a hook gets a current `CLAUDE_PID` from Claude Code. The daemon uses this to route hook responses to the correct session's state. A hook's JSON payload also carries `session_id`; the proxy forwards it unchanged.

### Stdin Payload Handling

Claude Code passes hook context as JSON on stdin. The proxy reads available stdin data using deadline-based reads (see DES-012) — it does not wait for EOF, since Claude Code may not close the pipe promptly. The bytes are validated as JSON, wrapped as the `params` field of the JSON-RPC envelope, and sent as a complete message. This is a deliberate difference from bridge mode (which streams lines): hooks deliver a single complete payload, not a stream.

The proxy validates that stdin is well-formed JSON before sending but does not inspect its structure — same opaque forwarding principle as DES-004. The one exception: the proxy constructs the JSON-RPC envelope (`jsonrpc`, `method`, `id`) around the raw payload bytes. This is minimal JSON construction, not full parsing.

### Response Handling

For sync hooks, the proxy must parse enough of the daemon's response to determine success vs error:

- JSON-RPC `result` field → print response to stdout, exit 0
- JSON-RPC `error` field → print error to stderr, exit 1

This is a deliberate exception to DES-004's opaque forwarding. The proxy inspects two top-level fields (`id` for matching, `error` for exit code) but does not parse the contents of `result` or `error.data`.

### Timeouts

Two separate timeouts govern sync hook calls:

| Timeout | What | Default |
|---------|------|---------|
| Dial timeout | WebSocket upgrade handshake | `transport.DialTimeout` (5s) |
| Response timeout | Waiting for daemon reply after send | Configurable, default TBD |

These are separate because a daemon that takes 4.8s to respond should not be killed by a 5s combined timeout that started at dial time. The response timeout starts after the message is sent.

For hooks with tight budgets (100ms for `PreToolUse`), the caller's shell script can set its own timeout via the hook framework. The proxy's response timeout is a safety net against hangs, not a budget enforcer — the hook framework kills the process if the budget is exceeded.

Async hook calls have no response timeout — they perform a graceful WebSocket close after sending.

### Graceful Close for Async Hooks

Async hooks must not use `CloseNow()` after sending. A TCP RST can race the notification frame and prevent delivery. The correct sequence:

1. Send the JSON-RPC notification
2. Send a WebSocket Close frame (`conn.Close(StatusNormalClosure, "")`)
3. Wait for the daemon's Close echo (RFC 6455 §7.1.2)
4. Exit

The extra half-round-trip is negligible against hook budgets, and guarantees the notification is delivered.

### Connection Failure — Fail Fast

Hook mode does not reconnect. If the daemon is unreachable, the proxy exits immediately with code 1. Hooks have tight budgets — a single retry at 250ms already blows the PreToolUse budget. The hook script is responsible for treating a missing daemon as a non-fatal skip (the `|| exit 0` pattern).

### Read Limit

Hook connections set `conn.SetReadLimit(1024 * 1024)` (1MB), matching the MCP bridge mode. A daemon returning a large `additionalContext` payload (e.g., SessionStart injecting conversation context) could exceed the default 32KB limit.

### Exit Codes

| Code | Meaning |
|------|---------|
| 0 | Success (sync: response received; async: message sent) |
| 1 | Error (connection failed, timeout, daemon error response) |
| 2 | Usage error (missing arguments) |

### What This Replaces

A daemon-owning CLI whose hook script imports the full CLI pays the cold-start tax on every hook invocation. `--hook` mode replaces that with a static Go binary that opens one WebSocket connection — well under any sync-hook budget the Claude Code framework enforces today.

### What This Does NOT Replace

- **Shell-level decisions** (file existence checks, env var gates, kill switches) stay in bash. The proxy is for reaching the daemon, not for replacing a project's own on/off gate file.
- **The MCP bridge mode** (`mcp-proxy <url>` without `--hook`) is unchanged — long-running, bidirectional, reconnecting.
- **Daemon-side hook handlers.** Each daemon must implement `hook/*` JSON-RPC methods. The proxy just delivers the messages.

### Rejected: Shared `/mcp` Endpoint

Using the MCP endpoint for hooks would require either faking the MCP `initialize`/`initialized` handshake on every hook call or maintaining a pre-initialization fast path in every daemon. A separate `/hook` endpoint is cleaner — independent handler logic, no subprotocol negotiation, same auth.

### Rejected: Separate HTTP Endpoint

Adds a second transport (HTTP vs WebSocket) to the daemon. WebSocket is already proven, authed, and fast enough for one-shot calls.

### Rejected: Persistent Hook Connection

A long-running hook relay (single WebSocket connection reused across hook invocations) would save the per-call upgrade handshake. But it requires a background process or Unix socket to multiplex hook calls — significantly more complexity for a small per-call saving. One-shot calls are simple, stateless, and fast enough.

### Rejected: Separate Binary (`cli-proxy`)

Same distribution story problem as DES-010 (health check). One binary, one install, one version to track. The `--hook` flag is the natural extension of `--health`.

### Files Affected

| File | Change |
|------|--------|
| `main.go` | Add `--hook` arg parsing, `runHook()` function |
| `internal/hook/hook.go` | One-shot send/receive logic (new package) |
| `internal/transport/dial.go` | Accept endpoint path parameter (currently hardcodes `/mcp`) |

The `internal/bridge` and `internal/reconnect` packages are unchanged — hook mode is a third execution mode alongside MCP bridge and health check.

### Scalability

Hook events fire at CLI-command frequency, not high-throughput rates. Under realistic Claude Code usage the aggregate connect rate stays well within what any daemon that can serve a persistent MCP connection can handle. One-shot connections are correct here.

---

## DES-012: Stdin Read — Deadline-Based, Not EOF-Based

**Date:** 2026-03-12
**Status:** SETTLED
**Topic:** How hook relay reads stdin without hanging when Claude Code doesn't close the pipe

### Problem

`io.ReadAll(stdin)` blocks until EOF. Claude Code pipes hook payloads to stdin but doesn't always close the pipe promptly — especially for `SessionStart` resume/compact events. A blocking `sys.stdin.read()` in a Python hook handler exhibits the same bug: the session-resume hook hangs indefinitely.

### Design

Deadline-based chunked reads using `(*os.File).SetReadDeadline` (available on Unix since Go 1.19):

1. **100ms initial timeout** — wait for first data. If nothing arrives, return empty (null params).
2. **50ms inter-chunk timeout** — after getting data, wait for more. If nothing, return what we have.
3. **EOF** — return immediately (normal case when Claude Code closes the pipe).

For readers without deadline support (e.g., `strings.Reader` in tests), falls back to `io.ReadAll` — these readers don't block.

### Why These Timeouts

In practice, Claude Code writes the payload in <1ms — the timeouts are safety nets for the pathological case. The worst-case overhead is 50ms (data arrives but no EOF), which is acceptable within hook budgets (100ms for PreToolUse).

### Why Not a Goroutine

A goroutine running `io.ReadAll` with a `select` timeout would work, but `io.ReadAll` is all-or-nothing — if data exists but no EOF arrives, the goroutine blocks forever (leaked goroutine). The process exits anyway so the leak is harmless, but deadline-based reads are deterministic: no goroutine leak, no channel, the Read call returns with `os.ErrDeadlineExceeded`.

### Test Coverage

| Test | Scenario |
|------|----------|
| `TestNoEOFStdinDoesNotHang` | Data on pipe, no EOF — completes in ~50ms |
| `TestEmptyStdinNoEOF` | Open pipe, no data, no EOF — completes in ~100ms |

---

## DES-013: WebSocket Keepalive — Ping/Pong Liveness Detection

**Date:** 2026-03-12
**Status:** SETTLED
**Topic:** How the proxy detects a hung or unreachable daemon

### Problem

A daemon can become unresponsive without closing its TCP connection — process hang, full GC pause, deadlock, or network partition on remote daemons. Without active liveness probing, the proxy would forward messages into a black hole indefinitely. The proxy's stdin reader lives for the process lifetime and is decoupled from connection state (DES-009), so the write side must detect the problem.

### Design

VIP-style keepalive using RFC 6455 WebSocket ping/pong control frames:

1. **Ping goroutine** starts per connection in `runConnection`. Fires every `PingInterval` (default 5s).
2. Each ping is wrapped in `context.WithTimeout(connCtx, PongTimeout)` (default 2s). If the pong doesn't arrive in time, the ping goroutine cancels `connCtx`, which tears down the reader and writer.
3. The reconnect loop (DES-009) sees the connection failure and redials with backoff.
4. Guard: `if cfg.PingInterval > 0 && cfg.PongTimeout > 0` — zero disables the ping goroutine entirely.

Worst-case detection time: **PingInterval + PongTimeout** = 7s with defaults.

### Configuration

| Parameter | Default | Env Var | Effect |
|-----------|---------|---------|--------|
| Ping interval | 5s | `MCP_PROXY_PING_INTERVAL` | How often the proxy pings |
| Pong timeout | 2s | `MCP_PROXY_PONG_TIMEOUT` | How long to wait for pong |

`envDuration()` parses `time.ParseDuration` format, warns to stderr on invalid values, and rejects negative durations.

### Why WebSocket Pings, Not Application-Level

WebSocket ping/pong is handled at the protocol layer by most libraries (Go, Python, Node — see `docs/daemon-guide.md` for compatibility table). It requires **zero daemon code changes** in most stacks. An application-level health check would require every daemon to implement a custom endpoint.

### Why 5s/2s

Modeled on VIP health check intervals. Fast enough to detect failures before a user notices (7s worst case), slow enough to be negligible overhead (~200 bytes/s per connection). The 2s pong timeout accommodates GC pauses in managed-language daemons without false positives.

### Rejected: Read Timeout

A 5-minute `SetReadDeadline` on the WebSocket connection was considered first. This is fundamentally wrong for MCP: the daemon may legitimately sit idle for hours between tool invocations. Read timeouts conflate "no messages" with "daemon is dead."

### Rejected: Application-Level JSON-RPC Ping

A `{"method":"ping"}` JSON-RPC message would work but requires every daemon to handle it. WebSocket pings are invisible to the application layer — the daemon's WebSocket library handles pong automatically.

### Conn Interface Extension

Added `Ping(context.Context) error` to the `reconnect.Conn` interface. This maps directly to `(*websocket.Conn).Ping` from `coder/websocket`, which sends a ping frame and blocks until the matching pong arrives (or context expires).

### Test Coverage

| Test | Scenario |
|------|----------|
| `TestPingTimeout_TriggersReconnect` | `hangableConn` blocks on Ping → proxy reconnects within PingInterval+PongTimeout |
| `TestBasicRequestResponse` | Default config (no pings) — verifies zero-value guard doesn't interfere |

---

## DES-014: Static Build Enforcement — CGO_ENABLED=0

**Date:** 2026-03-12
**Status:** SETTLED
**Topic:** Ensuring the binary is fully static with no C library dependencies

### Problem

Go's default build mode uses CGO for DNS resolution (`cgo` resolver) and other platform calls. This produces a dynamically-linked binary that depends on the host's libc version. On Linux, this means a binary built on Ubuntu 24.04 may not run on Amazon Linux 2 or Alpine. On macOS, the binary links against system frameworks, creating implicit version dependencies.

### Design

`CGO_ENABLED=0` on all build commands:

- `Makefile` `build` target
- `Makefile` `dist` target (all 4 platform combinations)
- `.github/workflows/release.yml` build loop

With `CGO_ENABLED=0`, Go uses its pure-Go DNS resolver and avoids all C library calls. The resulting binary is fully static on Linux (verified with `ldd`/`file`) and links only to system frameworks on macOS (unavoidable, but no user-space C libs).

### Why Not a Build Tag

`-tags netgo` forces the pure-Go DNS resolver but doesn't disable all CGO paths. `CGO_ENABLED=0` is the definitive switch — it cannot be overridden by import paths or build constraints.

### Binary Size

`-ldflags="-s -w"` strips symbols; the release binary stays a small, single-file static executable acceptable for a proxy that runs as a persistent child process. The exact size drifts with Go toolchain and dependency updates and is not pinned in this document.

---

## DES-015: URL Canonicalization for Hook Endpoint

**Date:** 2026-03-12
**Status:** SETTLED
**Topic:** How `--hook` mode constructs the daemon URL to avoid path doubling

### Problem

Users can invoke hook mode with either a base URL (`ws://host:8080`) or an explicit hook URL (`ws://host:8080/hook`). The original code unconditionally ran `appendPath(rawURL, "hook")`, which produced `ws://host:8080/hook/hook` when the user already included `/hook` in the URL. This was caught by Copilot's Bugbot review on PR #9.

### Design

Conditional path construction in `main.go`:

1. Parse the URL, trim trailing slashes from the path.
2. If the path is already `/hook`, canonicalize and use as-is (`u.Path = "/hook"; hookURL = u.String()`).
3. Otherwise, `appendPath(rawURL, "hook")` appends `/hook` to the base path.

The canonicalization via `u.String()` normalizes the URL (strips default ports, resolves `.` and `..` segments), preventing subtle mismatches.

### Why Not Just Always Strip `/hook` and Re-add

Stripping and re-adding works but is fragile if the daemon's hook endpoint ever changes path. The conditional approach is explicit about both code paths and doesn't silently mutate user-provided URLs beyond normalization.

---

## DES-016: MCP Handshake Replay on Reconnect

**Date:** 2026-04-09
**Status:** SETTLED
**Topic:** Replaying `initialize` / `notifications/initialized` after daemon reconnect
**Bead:** mcp-lo3 (closed)
**Implementation:** `internal/reconnect/handshake.go`

### Problem

After a daemon restart, the proxy reconnects the WebSocket (DES-009) but never replays the MCP lifecycle handshake. Daemons that open a fresh `ServerSession` per connection require `initialize` before answering tool calls. Claude Code sends `initialize` once at session start. Post-reconnect `tools/call` messages land on an uninitialized server and hang. User must restart Claude Code every time the daemon bounces.

### Design

Narrow exception to DES-004 (opaque NDJSON forwarding), following the precedent set by DES-011 (hook response parsing).

**Cache on first connection:**

1. In the writer path of `runConnection`, parse each outgoing line's top-level `method` field.
2. When `method` equals `"initialize"`, cache the verbatim bytes and extract the `id` field.
3. When `method` equals `"notifications/initialized"`, cache the verbatim bytes.
4. Both frames pass through to the daemon unchanged on the first connection.

**Replay on reconnect:**

1. Write the cached `initialize` request to the new connection.
2. Write the cached `notifications/initialized` notification if available.
3. Wait for a matching successful `initialize` result. Forward it if the client is still waiting for its first reply. Suppress duplicates.
4. Resume normal forwarding. A rejected replay or a missing result after the request timeout triggers another reconnect. Queued requests retain their original deadlines.

**Parsing scope:** The proxy reads top-level `method` and `id`. For a matching initialize reply, it checks for an object `result` without an `error`. It does not inspect capabilities or parameters.

### Why Cache Verbatim Bytes

The cached frames include the client's original `protocolVersion`, `capabilities`, and `clientInfo`. Replaying them verbatim ensures the daemon sees exactly what the client negotiated. No JSON construction, no field mapping, no version drift.

### Why Swallow the Replayed Response

The daemon responds to `initialize` with its own `protocolVersion`, `capabilities`, and `serverInfo`, keyed by the same `id` the client used. Forwarding this to stdout would deliver a second response for an `id` the client already resolved. MCP clients (Claude Code) do not expect duplicate responses.

### Trade-off: Stale Capabilities After Daemon Upgrade

If the daemon was upgraded between connections, its `initialize` response may advertise different capabilities than the original. The proxy swallows this response, so the client operates with the original capability set. This is acceptable because:

1. Daemon upgrades mid-session are rare (daemons restart from crashes or deploys, not capability changes).
2. The user can restart Claude Code to get fresh capabilities.
3. Detecting and propagating capability changes would require the proxy to diff `initialize` responses and synthesize a client notification — far beyond the scope of a reconnect fix.

Document this as a known limitation. Revisit if daemons begin changing capabilities between restarts.

### Edge Cases

- **First connection drops before `initialize` sent:** Cache is empty, nothing to replay. Falls back to current behavior (client sends whatever it sends next). This is correct — the client's MCP session never fully initialized, so there's nothing to restore.
- **`notifications/initialized` never arrives:** Only `initialize` is cached. Replay sends `initialize` only. The daemon may reject subsequent RPCs, but this matches the client's actual protocol state. Do not synthesize a notification the client never sent.
- **Client sends `initialize` more than once:** Cache the latest. MCP spec does not define re-initialization, but if a client does it, the proxy should replay the most recent version.

### Rejected: ID Remapping

The cached `initialize` is replayed with the client's original `id`. Clients use monotonic integer IDs, so the original `id` (typically `0` or `1`) will not collide with post-reconnect request IDs (which are higher). If a collision were possible, the proxy would need to generate a synthetic ID and remap the swallowed response — unnecessary complexity for a scenario that doesn't occur in practice. Write a test to confirm.

### Rejected: Daemon-Side Idempotent Initialize

Making daemons accept `initialize` on an already-initialized session would solve the problem without proxy changes. Rejected because:

1. It requires changes to every downstream daemon rather than one fix in the proxy.
2. The MCP Python SDK's `ServerSession` is not designed for re-initialization — making it idempotent requires forking or monkey-patching the SDK.
3. The proxy is the correct layer: it owns connection lifecycle (DES-009) and already has a precedent for narrow protocol awareness (DES-011).

### Related

- DES-004: Opaque NDJSON (this ADR is a narrow exception)
- DES-009: Reconnect on Daemon Disconnect (this ADR extends reconnect behavior)
- DES-011: Hook Relay Mode (precedent for protocol-aware exception)
- mcp-proxy-qlo: In-flight request error synthesis (shares request-ID tracking infrastructure)

---

## DES-017: CLI Framework — Cobra

**Date:** 2026-08-29
**Status:** SETTLED
**Topic:** Migrate hand-rolled flag parsing to spf13/cobra
**Bead:** mcp-proxy-6cx
**Design:** [docs/cli-cobra.md](docs/cli-cobra.md)
**Implementation:** `cmd/mcp-proxy/root.go`, `cmd/mcp-proxy/main.go`

### Design

Adopt `github.com/spf13/cobra` (v1.10.1) as mcp-proxy's CLI framework. The root command runs the MCP bridge with `Args: cobra.MaximumNArgs(1)`. `--health`, `--hook <event>`, `--async`, `--config <profile>`, `--version`, and `--help` are local flags on the root command. One Layer-2 subcommand (`version`) is added for standards alignment; every existing argv shape from the pre-migration CLI keeps working.

Package layout moves from repo-root `main.go` to `cmd/mcp-proxy/` per `punt-kit/standards/go.md` module-layout rules; Makefile build paths update in the same PR.

### Why

Three drivers:

1. **Standards alignment.** `punt-kit/standards/cli.md` mandates cobra for Go CLIs. mcp-proxy was the last Punt Labs Go binary on hand-rolled `flag`.
2. **Bug fix.** The pre-migration parser treated `--help` as a URL and entered the reconnect loop (see `docs/cli-cobra.md` §1). Cobra fixes this for free.
3. **Order-independence.** The old parser hand-emulated flag-anywhere positional handling (pre-migration `main.go:102-116`). Cobra's pflag layer does this natively — deletes a class of edge cases.

Backward compatibility is preserved: every argv the pre-migration CLI accepted continues to parse to the same behavior. Exit codes 0/1/2 retain their exact contract via `SilenceErrors: true`, `SilenceUsage: true`, and a typed `usageError` sentinel in `main`.

### Deviation from `cli.md:158-162` (Naked Root Runs the Bridge)

The standard says "Running the binary without a subcommand prints help — do not default to a subcommand like `serve`." mcp-proxy deviates: `mcp-proxy <url>` runs the bridge with no subcommand at position 1. Justification (design §1): mcp-proxy is not a user-facing tool — it is spawned by Claude Code from a fixed `command: mcp-proxy` config and by hook shell scripts from a fixed argv. Requiring a subcommand at position 1 would break every downstream config on the disk. The standard's single-verb-tool allowance (cli.md:36-44) covers this case; documented here as an accepted deviation ratified by the operator.

### Implementation-Time Discovery

The design's §2 table asserted that the argv shape `--hook --async <event>` parses to `hook=<event>, async=true` under a StringVar `--hook`. Empirical check showed pflag greedily consumes `--async` as `--hook`'s value regardless of the `-` prefix. Fix: a 15-line `rewriteHookAsync` pre-parse that swaps `--hook --async` to `--async --hook` before cobra sees argv. Preserves every existing consumer's argv byte-for-byte; no custom Var type. Guarded by `TestHook_E2E_AsyncSuccess` and `TestRewriteHookAsync`.

### Rejected: keep stdlib `flag`

Falls behind the standard, misses the `--help` bug fix, and forces mcp-proxy to keep growing custom parser code as flags are added. The old parser was already 85 lines for six flag combinations; each new mode added another branch.

### Rejected: urfave/cli

Popular alternative to cobra. Rejected because `cli.md:130-133` names cobra as the canonical Go framework, and no evidence suggests urfave/cli's ergonomics buy anything cobra doesn't already provide for a single-command binary.

### Rejected: alecthomas/kingpin

Effectively unmaintained (last release 2024, v2 archived). Adopting a decaying dependency to save ~1 MiB of binary is a bad trade against DES-014's static-build invariant.

### Rejected: alecthomas/kong

Struct-tag-driven flag parser; well-designed. Rejected on consistency: `punt-kit/standards/cli.md` names cobra as the canonical Go framework, and every other Punt Labs Go CLI uses it. Divergence has an ongoing cost (reviewers, contributors, cross-repo scaffolding) not paid back by kong's smaller binary footprint.

### Rejected: no subcommands at all (root-command-only cobra)

Considered as a fifth option. Rejected because cli.md:80-88 requires `version` as a subcommand for every Layer-2-compliant CLI; adding one subcommand costs nothing structural and lets future admin verbs (`doctor`, `install`) land without another framework migration.

### Rejected: `mcp-proxy run|health|hook` subcommands

Cleanest cobra-idiomatic layout: one subcommand per mode. Rejected because every existing invocation shape (Claude Code MCP config, hook script patterns, DES-010 launchd integration) is pinned to the current argv. Migration would break every downstream consumer and operator unit file in the same release. Cleaner tree not worth the coordination cost.

### Trade-off accepted

- One new direct dependency (cobra); two new transitive dependencies (pflag, mousetrap-windows). All pure Go, all cgo-free. DES-014's `CGO_ENABLED=0` invariant is preserved.
- Stripped-binary size on linux/amd64: **7,110,818 → 9,232,546 bytes** (+2,121,728, +29.8%). Larger than the design's 1.0-1.5 MiB estimate; still well within any distribution envelope. `file dist/mcp-proxy-linux-amd64` still reports "statically linked".
- `go install github.com/punt-labs/mcp-proxy@latest` becomes `go install github.com/punt-labs/mcp-proxy/cmd/mcp-proxy@latest`. Documented in CHANGELOG and README.
- The design noted a pflag-error string-prefix classifier as a brittle spot. The review-cycle fix replaced it with `cobra.Command.SetFlagErrorFunc` and custom `PositionalArgs` validators that wrap every parse or Args error in `*usageError` at source; `isUsageError` collapses to a single `errors.As` call and stops depending on pflag's message wording.

### Related

- DES-010 — Health check flag (preserved verbatim)
- DES-011 — Hook relay mode (preserved verbatim)
- DES-014 — Static build enforcement (constrains dependency choice)

---

## DES-018: Shared Diagnostics and Usage Telemetry

**Status:** SETTLED
**Issue:** PL-1316

The proxy, hook and health entry points use punt-observe-go for a private
diagnostic file shared across processes. This supersedes DES-006: the default
is INFO and `MCP_PROXY_DEBUG=1` or `true` enables DEBUG in the same file.
Arbitrary log paths are no longer supported. The sink owns locking, rotation
and final-record redaction; callers emit only fixed messages and safe metadata.
MCP stdout remains reserved for protocol traffic.

Each runtime invocation records one versioned span with its latency and
outcome, without identifiers or wire data. The shared package owns local
SQLite and retention, and can be disabled independently from diagnostics.
User-owned telemetry settings live apart from daemon connection profiles,
which other tools may regenerate. The shared sink waits at most two seconds
for the rotation lock during startup. If the diagnostic sink cannot be opened
privately, warn once on stderr and continue without a diagnostic sink.
Its pure-Go driver preserves the static build required by DES-014.

---

## Open Questions

1. ~~**Daemon auto-start.** Proxy starts daemon if missing, or always user's responsibility?~~ Settled: no auto-start (DES-005), but reconnect with backoff (DES-009) handles daemon restarts transparently.
2. ~~**Graceful degradation.** Daemon down → fall back to in-process server, or fail fast?~~ Settled: reconnect with backoff (DES-009). No in-process fallback.
3. ~~**Hook CLI forwarding.** Whether hook shell scripts should shell out to the daemon-owning CLI or reach the daemon directly.~~ Settled: reach the daemon directly via `--hook` relay mode (DES-011).
4. ~~**WebSocket over Unix socket vs TCP.**~~ Settled by DES-001: WebSocket over TCP localhost. URLs are simpler (`ws://localhost:8420/mcp`), and TCP allows remote daemons (enabled by DES-007 bearer auth).

---

## DES-019: Advisory Edit Checks and Staged Quality Gates

**Date:** 2026-11-22
**Status:** SETTLED
**Issue:** PL-1344

Adopt Ethos DES-085 with the repository-owned `go-default` check set selected
by `.punt-labs/ethos.yaml`. Edits run read-only `gofmt -l` with a five-second
budget and advisory feedback, not the full `make check`. Commit checks block
on formatting and package-scoped vet; module/workspace manifest changes vet
the whole module. All checks exclude `.tmp/**` and `.punt-labs/local/**`.

Handoff runs the existing `make check` with a twenty-minute budget even with
no attributed files. This retains lint, stricter formatting, vulnerability,
documentation and race-test coverage; e2e remains a separate explicit target.
Vet, lint and test failures no longer interrupt intermediate edits or TDD.
Keeping the full gate on every edit was rejected because it repeats
repository-wide work for file-local feedback.

Regenerate marked `.claude/agents` files through the new Ethos SessionStart
generator rather than embedding policy in generated shell. The legacy
`.punt-labs/ethos/agents` prompts are not generated hook-bearing files and
remain unchanged. Runtime policy requires ethos 5.2.0 or later on PATH;
blocking commits additionally require the pre-commit shim, and handoffs require
the updated SubagentStop integration. Mission-result checks are not yet wired.

## DES-020: Verified Handoff Snapshot

The `go-default` sidecar runs the existing `full-gate` in Ethos's verified
worktree snapshot. The Linux amd64 runtime pins Go, Node, npm, npx and
dependency inputs by archive digest. Those executables come from the
runtime PATH; `system.tools` declares only host tools such as GCC and make.
In Ethos, `system.tools` keys host dependencies without restricting PATH; the preflight checks that declared tools resolve and bundled tools come from the runtime.
Builds, temporary files and npm cache writes stay private. Only loopback
is available for the tests.

Ethos refreshes the Go vulnerability database separately from the runtime
archive and mounts it read-only at `{runtime}/data/govulndb` for govulncheck.
Ethos must defer when the database is missing or more than 24 hours old.
Live and CI checks still use the public database.
Do not use ambient host caches or skip gate targets to accommodate isolation.

## DES-021: Bounded Wait for an Unreachable Daemon

**Date:** 2026-12-09
**Status:** SETTLED
**Topic:** What happens to a message from Claude Code while the daemon is unreachable

### Design

Each message read from stdin carries its arrival time. While the proxy is
disconnected, it keeps reading stdin and holds the messages it cannot send.
A held message waits at most `request_timeout` (30 s by default; the
`--request-timeout` flag or the profile's `request_timeout` key, flag first).
When it passes that deadline:

- A request (it has a `method` and an `id`) is answered on stdout with a
  JSON-RPC error for that `id`, code -32000, message
  `mcp-proxy: daemon unreachable for <duration>`.
- A notification (a `method`, no `id`) is dropped, and the drop is logged at
  Warn with a count.
- A response (an `id`, no `method`: Claude Code answering a request the
  daemon sent) is dropped and counted the same way. An error reply would go
  to Claude Code, which did not ask for one.

The proxy keeps running and keeps retrying the connection with the DES-009
backoff. The retry itself has no limit; only each message's wait does.
Messages still held when the daemon returns are sent in order, after the
handshake replay (DES-016). Each unsent message keeps its original arrival
time. stdin EOF still ends the proxy at once, even while the daemon
is unreachable.

### Why

DES-009 held messages with no time limit and stopped reading stdin once 64
were waiting. Two failures followed:

- A tool call made during an outage waited until the daemon came back or
  Claude Code gave up on its own, with nothing to tell the user why.
- With 64 messages waiting, the stdin goroutine blocked and never saw stdin
  close. A proxy whose client had exited kept retrying forever.

An error for the one request that aged out gives Claude Code a prompt,
specific failure and leaves the proxy ready for the next call.

### Rejected

- **Exit after 30 s of failed retries.** The next tool call would find no
  proxy, and Claude Code does not restart an MCP server that exited.
- **A larger in-memory queue (1,024 messages, excess dropped).** It removes
  the hang, but a tool call still waits with no limit.
- **Fail every request at once while disconnected.** A daemon restart takes
  a second or two; failing calls in that window turns a short blip into
  errors.

The waiting deadline covers unsent messages. For calls already sent and
unanswered on disconnect (PL-344), see DES-009, Message preservation.

## DES-022: Session and Run Come From Claude Code's Variables

**Date:** 2026-12-10
**Status:** SETTLED
**Topic:** How the proxy tells the daemon which Claude Code session and run it serves
**Supersedes:** DES-002
**Standard:** punt-kit `standards/mcp-caller-identity.md` (PL-2060); biff DES-064; ethos DES-074

### Design

Claude Code declares two variables, but not to every process it starts
(observed below):

| Variable | MCP server (proxy mode) | Hook (`--hook` mode) |
|----------|-------------------------|----------------------|
| `CLAUDE_CODE_SESSION_ID`: the session, a UUID | set at start, not updated | set, current |
| `CLAUDE_PID`: the process id of this Claude Code run | **not set** | set, current |

The proxy sends what its mode is given, read once at start, on the
WebSocket upgrade URL:

- Proxy mode: `session_key=<CLAUDE_CODE_SESSION_ID>`. It never reads
  `CLAUDE_PID` and never sends `run`: the only `CLAUDE_PID` an MCP server
  can see is one inherited from an outer Claude Code, which names the wrong
  process.
- Hook mode: `session_key=<CLAUDE_CODE_SESSION_ID>` and `run=<CLAUDE_PID>`.
- `--health`: neither.

Any `session_key` or `run` already in the daemon URL is removed first, so a
URL or profile cannot stand in for an undeclared value. Values are sent as
declared; the proxy does not parse them. The daemon compares `run` for
equality only: a new value for a known session is a new run. A daemon learns
the run from the SessionStart hook, which carries both values, and ties it
to the MCP connection by session id.

A variable that is absent or empty is left out of the URL. So is a value
that is longer than 128 bytes, is not valid UTF-8, or holds a control
character, a Unicode format character, or U+2028/U+2029. Each omission is
logged with its reason, never the value. The proxy does not guess a
substitute. A daemon that gets no `session_key` assigns its own handle
(lux already does). An older Claude Code that sets neither variable
therefore gets one anonymous connection per proxy, which is what a second
session would get anyway.

Nothing in the proxy reads the process tree.

### After `/clear`

Observed on Claude Code 2.1.341 (2026-12-10), with a stdio MCP server that
logged its process id, its environment and every message:

- The server started once, with `CLAUDE_CODE_SESSION_ID=a48d8d9a-…`.
- After `/clear`, Claude Code wrote a new transcript, `39e60fe6-…`: a new
  session id.
- The next tool call went to the same server process (same pid), with no
  new `initialize`. The server was not restarted and its environment still
  named `a48d8d9a-…`.

So the MCP connection survives `/clear`, and the proxy's `session_key`
names the old session until the proxy restarts. The daemon corrects this,
not the proxy: the next tool call stamped by the PreToolUse hook carries
the new session id, and the daemon re-labels the connection (biff
DES-064).

### Where `CLAUDE_PID` is set

Observed on Claude Code 2.1.341 (2026-12-10) with the same probe server plus
SessionStart and PreToolUse hooks that logged both variables:

- Started from a shell inside another Claude Code, the probe server saw
  `CLAUDE_PID=84605`: the outer Claude Code, not its own (59060).
- Started with `CLAUDE_PID` removed from its environment, the probe server
  saw no `CLAUDE_PID` at all, while its hooks saw `CLAUDE_PID=6302`, the
  pid of their own Claude Code.
- After `/clear`, the hooks saw the new session id in both the variable and
  the payload, and the same `CLAUDE_PID`.

So Claude Code sets `CLAUDE_PID` for hooks and not for MCP servers. In proxy
mode the variable is either absent or inherited and wrong, which is why
proxy mode does not read it. The standard (PL-2060) records the same.
`make test-claude` repeats this observation against the real binary.

### Why

DES-002 named the session by the process id of the topmost `claude`
ancestor, found by parsing `ps`. ethos DES-074 measured that walk giving
one key to six concurrent sessions, because several sessions can share
one topmost `claude` process. The walk also costs a `ps` fork at every
start and differs by platform. Claude Code now declares the session
itself, so the proxy has no reason to infer it.

### Rejected

- **Fall back to the process-tree walk when the variables are absent.** It
  is the wrong answer DES-074 measured, and a wrong label is worse than no
  label: it merges two sessions on the daemon.
- **Keep the PID as `session_key` and add the session id as a new
  parameter.** Every consumer treats `session_key` as an opaque string
  (lux caps it at 64 characters; quarry, biff and vox do not read it), so
  changing its value breaks no reader, and two names for one thing would
  stay forever.
- **Send `CLAUDE_PID` from proxy mode when it is present.** Claude Code
  does not set it for MCP servers, so a present value was inherited from
  an outer Claude Code and names the wrong run.

## DES-023: Automatic local Biff connections

**Superseded by DES-029.**

Only `--config biff` without a profile file or positional URL selects the
local daemon. Read its private run directory and construct a numeric loopback
address. Never merge these credentials with configured destinations or follow
redirects. Each new connection gets a fresh request ID.

Another process could occupy a stale daemon port. Keep `serve.token` local
as the HMAC-SHA256 key. Before each upgrade or hook, POST a fresh nonce
to `/auth/challenge` and verify the daemon's proof in constant time. Only
then POST the client proof to `/auth/bind`. Use the resulting bearer once.
Both proofs follow `biff.wire.frame_proof.Handshake`, with distinct role
labels and reversed nonce order. The daemon prefixes the client nonce with
`127.0.0.1:PORT:` in its proof, using its listening socket. The proxy checks
against its configured port. A proof from a different port cannot authorize
the exchange. Reconnect repeats the exchange.

Health checks verify the daemon proof and then call `GET /health`. They
require no client binding or MCP session. A successful HTTP status alone
cannot establish the identity of a listener on a stale port.

Biff reads identity from headers on both WebSocket upgrades and HTTP hook
requests. MCP requires a session ID and omits the run, including on reconnect.
Only hooks supply the run. As DES-022 describes, an MCP server can inherit
an outer `CLAUDE_PID`. Claiming that PID could displace the active run.
A hook may supply its session in the JSON body
when the environment lacks it. Forward the original bytes and return the
daemon's text directly, since these hooks do not use JSON-RPC.
Startup and resume send the plugin root and the names of enabled channel
flags so the daemon can name the right polling command. No provider
credentials are included.

## DES-024: Products select proxy capabilities through named profiles

**Decision.** The product distributes a profile. The proxy validates a
versioned set of supported combinations before opening a connection. The
daemon enforces its authentication and authorization policy. Profile names
identify files and sections. They do not select product logic in version 1.

**Alternatives.** Selecting a transport by product name would require a new
proxy release for each product. Allowing arbitrary executable configuration
would put product logic and secret handling inside the proxy. Inferring
security policy from a missing file could send credentials to the wrong port.

**Outcome.** A launcher can require version 1 even when there is no file.
An installer can check syntax and capabilities without a live daemon or token.
The initial combination is static WebSocket MCP, Claude identity, optional
WebSocket hooks and explicit authentication. Reject unsupported schemes
instead of substituting a weaker one. Keep unversioned consumers working
during migration. DES-029 ends the temporary exception in DES-023.

## DES-025: Bind Claude identity independently of transport

Keep host facts in the session adapter. Let profiles name headers instead of
hardcoding a consumer or letting profiles select arbitrary environment keys.
The original query format remains available. A mapped hook can fill a missing
session from the payload but cannot override a conflicting declaration.
The daemon interprets subagents and session transitions. A new hook after
`/clear` uses its own declaration. A reconnect keeps the MCP session and
never promotes an inherited PID to a run. Other hosts can omit all Claude
context, and health checks always do so.

## DES-026: Resolve the local endpoint and proof together

Selecting a profile by product name would tie new consumers to releases.
Instead, a private run directory selects the loopback port, and the profile
names the proof namespace and local routes. The version 1 listener verifies
the existing two-nonce handshake with `<namespace>-daemon-v1` and
`<namespace>-client-v1` labels. The proof covers the listening port.
On reconnect the proxy resolves the address and credential as a pair.
It discards the previous ticket. Static profiles continue to select their
own authentication, and neither path can switch strategies on a failure.

## DES-028: One stateful Streamable HTTP session per stdio client

The harness owns MCP negotiation. Forward its initialize request and return
the server's result. Bind the session ID from the response header and the
protocol version from the result to this process. A server ping on the
initialization stream can precede that result. Forward the ping and POST
the matching client response with the available session ID under the same
deadline. Send the version header only after successful negotiation.
A public `session_key` may route a static profile when the harness supplies
no identity. It never
replaces the negotiated session ID. Keep endpoint values out of errors.

Wait for the server to accept `notifications/initialized` before starting
GET and independent POSTs. A single loop owns stdout and tracks outstanding
request IDs. Ordinary notifications, cancellations and replies to server
requests have independent bounded queues and workers. Blocked notifications
can then accumulate without occupying the workers that can unblock a call.
Only raw CR and LF conflict with stdio framing. Remove these bytes after
JSON validation, preserve all other bytes and append a single LF.

A disconnected POST may already have changed server state. Report an error
for its request ID and never replay it. Reopen a dropped notification GET
with bounded backoff; HTTP 405 disables that stream. A 404 or changed session
ID fails outstanding requests and ends the bridge. Only a fresh client can
negotiate a replacement session. Cancel workers before a bounded DELETE.

## DES-029: Profile names identify files and sections only

**Decision.** Supersede DES-023. The daemon installer supplies its profile
before the launcher switches to `--config NAME --profile-version 1`.
Only validated fields select discovery, proof routes, identity headers,
transport and hooks. A missing run-directory port file is an error.

**Rationale.** A missing profile may mean an interrupted install or a typo.
Guessing a local listener could send traffic to the wrong process. Accepting
an override after a failed load could silently omit authentication or TLS
settings. Both cases must fail before dialing.

**Compatibility.** Require the named file and section for every `--config`.
Unversioned profiles accept a positional URL and retain headers, CA and
request timeout. Without an override they require an explicit URL.
Version 1 rejects URL overrides. Direct URL callers omit `--config`.

**Verification.** The ordinary Go test suite scans source and fixtures for
known consumer names and defaults, and checks for comparisons and switches
on profile names. Binary tests exercise synthetic profiles, including fresh
proofs on reconnect. Each consumer tests its installer and daemon together.

## Prior Art

### SageOx (sageox/ox) — closest match

Go CLI (97.8%), **shipped per-workspace daemon** with NDJSON over Unix domain socket. The most relevant prior art.

**Architecture:** `ox daemon start` launches a background Go process. Clients connect over Unix socket, send one JSON object per line (NDJSON), get one response. 18+ message types: status, sync, heartbeat (one-way), checkout (streaming progress), telemetry, agent instance tracking.

**IPC protocol:**

```text
Client → Daemon:  {"type":"ping"}\n
Daemon → Client:  {"success":true}\n

Client → Daemon:  {"type":"checkout","payload":{...}}\n
Daemon → Client:  {"progress":{"stage":"cloning","percent":30}}\n
Daemon → Client:  {"success":true,"data":{...}}\n
```

Chose NDJSON over length-prefix for debuggability: `echo '{"type":"ping"}' | socat - UNIX:/path/sock` works. Can't do that with length-prefix or WebSocket.

**Session tracking:** Heartbeat-based. Agents send `{"type":"heartbeat","payload":{"agent_id":"Oxa7b3"}}`. Daemon tracks instances (last heartbeat, active/idle status, context tokens consumed). No process tree walking.

**Daemon lifecycle:** Per-workspace scope. Inactivity auto-exit. Restart loop detection (exponential backoff 5s→2min). Liveness via socket ping (not PID file). Socket mode 0600 (owner-only). Max 100 concurrent connections.

**What they got right:** NDJSON debuggability. Per-workspace scoping. Heartbeat session tracking. Inactivity timeout. `NeedsHelp` pattern (daemon flags issues for LLM reasoning).

**The push gap:** SageOx is request-response only — no persistent connections where the daemon pushes unsolicited messages. Works for sync status, but wouldn't work for MCP server-initiated notifications (`notifications/tools/list_changed`, progress updates) or daemon-side interaction events.

**Key difference:** SageOx's daemon is a separate IPC service alongside the MCP server. Ours *is* the MCP server — the proxy bridges stdio to it.

Sources: [GitHub](https://github.com/sageox/ox), [daemon.go](https://github.com/sageox/ox/blob/8553ad83/cmd/ox/daemon.go), [ipc.go](https://github.com/sageox/ox/blob/8553ad83/internal/daemon/ipc.go), [ipc_unix.go](https://github.com/sageox/ox/blob/8553ad83/internal/daemon/ipc_unix.go)

### Beads (steveyegge/beads) — daemon removed

Go CLI (92.9%) with Python MCP server (stateless CLI wrapper). **Had a daemon, deleted it in v0.51.0** — removed ~70K lines (daemon, RPC, SQLite, JSONL sync, 3-way merge). Replaced with [Dolt](https://github.com/dolthub/dolt) (versioned MySQL-compatible database) for native multi-writer.

**Lesson:** If shared state lives in a database with native multi-writer support, you don't need a daemon. **Warning:** They found their daemon complex enough to delete 24K lines of it. Keep ours small.

**Why this doesn't apply:** Our shared state (ML models, NATS connections, audio queues, display servers) can't live in a database.

Sources: [GitHub](https://github.com/steveyegge/beads), [vscode-beads #65](https://github.com/jdillon/vscode-beads/issues/65)

### Entire.io (entireio/cli) — no daemon

Go CLI (97.8%, 3.5K stars). Session provenance capture via git hooks. Stores checkpoints on a separate branch (`entire/checkpoints/v1`). No daemon, no MCP server. Stateless CLI + filesystem.

**Why this doesn't apply:** Solves write-heavy provenance, not concurrent reads of expensive in-memory state.

Sources: [GitHub](https://github.com/entireio/cli), [Claude plugin](https://github.com/entireio/claude-plugins)

### When is a daemon necessary?

| Project | Shared State | Lives In | Daemon? |
|---------|-------------|----------|---------|
| Beads | Issue graph | Dolt (MySQL) | Removed — database handles multi-writer |
| Entire.io | Session transcripts | Git (filesystem) | Never had one |
| SageOx | Sync state, code index | In-memory + filesystem | Yes — coordinates sync, tracks agents |
| **Quarry** | LanceDB + embedding model | In-memory | **Needed** — ~200MB per session without sharing |
| **Biff** | NATS connection + session state | In-memory + NATS | **Needed** — push notifications require persistent connection |
| **Vox** | Audio queue + provider clients | In-memory | **Needed** — serialized playback requires single queue |
| **Lux** | Display server + scene state | In-memory (ImGui) | **Already exists** — Unix socket to display |

A daemon is necessary when per-invocation state loading is prohibitive, or the system requires server-initiated push. Our projects have both constraints.
