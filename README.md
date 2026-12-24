# mcp-proxy

> Go binary that bridges MCP stdio to a shared daemon over WebSocket or Streamable HTTP.

[![License](https://img.shields.io/github/license/punt-labs/mcp-proxy)](LICENSE)
[![CI](https://img.shields.io/github/actions/workflow/status/punt-labs/mcp-proxy/test.yml?label=CI)](https://github.com/punt-labs/mcp-proxy/actions/workflows/test.yml)
[![Go Reference](https://pkg.go.dev/badge/github.com/punt-labs/mcp-proxy.svg)](https://pkg.go.dev/github.com/punt-labs/mcp-proxy)

`mcp-proxy` lets many Claude Code sessions share one MCP server process. MCP (Model Context Protocol) is the protocol Claude Code uses to call tools in a separate server program; normally Claude Code starts one server process per session and talks to it over stdin and stdout (stdio). You configure Claude Code to start `mcp-proxy` instead, and the proxy forwards each message over a WebSocket to a single long-running server, called the daemon here. Any MCP server that accepts MCP over a WebSocket endpoint works with it unchanged.

**Platforms:** macOS, Linux

## Quick Start

```bash
(
  set -eu
  script=$(mktemp)
  trap 'rm -f "$script"' EXIT
  curl -fsSL https://raw.githubusercontent.com/punt-labs/mcp-proxy/af23cdbd48d27297d8170b29dd803823db5278c1/install.sh -o "$script"
  sh "$script"
)
```

Both `install.sh` and `install` use `curl` and `sha256sum` or `shasum`.
They verify the v0.7.0 binary against that release's SHA-256 manifest and
check its version before replacing `~/.local/bin/mcp-proxy`. They leave
your MCP client, plugins and profiles unchanged.

**Upgrading:** Install each daemon's named profile before using `--config`.
Missing profiles now fail. Direct WebSocket URLs still work.

<details>
<summary>Manual install</summary>

Create the install directory:

```bash
mkdir -p ~/.local/bin
```

Download the binary. This example is for macOS on Apple silicon; replace `darwin-arm64` with `darwin-amd64`, `linux-arm64`, or `linux-amd64` to match your platform:

```bash
(
  set -eu
  base=https://github.com/punt-labs/mcp-proxy/releases/download/v0.7.0
  asset=mcp-proxy-darwin-arm64
  work=$(mktemp -d)
  trap 'rm -rf "$work"' EXIT
  cd "$work"
  curl -fsSL "$base/$asset" -o "$asset"
  curl -fsSL "$base/checksums.txt" -o checksums.txt
  awk -v name="$asset" '$2 == name {print $1 "  " name; n++} END {exit n != 1}' checksums.txt > selected
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum -c selected
  else
    shasum -a 256 -c selected
  fi
  install -m 0755 "$asset" "$HOME/.local/bin/mcp-proxy"
)
```

Make sure `~/.local/bin` is on your `PATH`.

Or build from source with Go (reports `dev` without the release linker flags):

```bash
CGO_ENABLED=0 go install github.com/punt-labs/mcp-proxy/cmd/mcp-proxy@v0.7.0
```

</details>

<details>
<summary>Inspect before running</summary>

Download the installer:

```bash
curl -fsSL https://raw.githubusercontent.com/punt-labs/mcp-proxy/af23cdbd48d27297d8170b29dd803823db5278c1/install.sh -o install.sh
```

Read it:

```bash
cat install.sh
```

Run it:

```bash
sh install.sh
```

</details>

<details>
<summary>Verify</summary>

Check the installed version:

```bash
mcp-proxy --version
```

Check that a running daemon accepts connections (replace the URL with your daemon's):

```bash
mcp-proxy --health ws://localhost:9000/mcp
```

</details>

Then, in your Claude Code MCP configuration, run `mcp-proxy` with the daemon's URL in place of the MCP server command:

```json
{
  "mcpServers": {
    "example": {
      "type": "stdio",
      "command": "mcp-proxy",
      "args": ["ws://localhost:9000/mcp"]
    }
  }
}
```

## Features

- **One server for many sessions** --- every Claude Code session connects to the same daemon, so state such as loaded models, connection pools, or a single device is held once instead of once per session.
- **Reconnect** --- when the daemon disconnects, the proxy keeps the Claude Code session open, retries with backoff, and forwards messages whose first write is still pending.
- **Handshake replay** --- after a reconnect, the proxy resends the client's cached MCP `initialize` request and `notifications/initialized` notification, so a restarted or upgraded daemon can take requests without a Claude Code restart.
- **Keepalive** --- WebSocket ping and pong frames detect a daemon that holds the connection open but has stopped responding.
- **Session key** --- the proxy tells the daemon which Claude Code session it serves, so the daemon can keep separate state per session.
- **Hook relay** --- forwards a Claude Code hook payload to the daemon and prints its reply.
- **Health check** --- one command that tells you whether the daemon is reachable.

## Commands

The daemon URL is given as a positional argument or through `--config <profile>` (see [Config File](#config-file)). Only unversioned profiles accept URL overrides. In hook mode the URL and `--hook <event>` can appear in either order. `mcp-proxy --help` prints the full flag reference.

| Invocation | What it does |
|------------|--------------|
| `mcp-proxy <url>` | Proxy mode. Reads JSON-RPC messages from stdin, one per line, sends each to the daemon as a WebSocket text frame, and writes the daemon's responses and server-initiated messages to stdout. Reconnects when the daemon disconnects. |
| `mcp-proxy --health <url>` | Health check. Connects to the daemon and closes the connection. Prints `mcp-proxy: ok` to stderr and exits `0` on success; prints the error and exits `1` on failure. |
| `mcp-proxy <url> --hook <event>` | Hook relay. Reads a JSON payload from stdin, sends it to the daemon's `/hook` endpoint as a JSON-RPC request with method `hook/<event>`, waits for the reply, and writes the result to stdout. A JSON-RPC error reply goes to stderr and the exit code is `1`. |
| `mcp-proxy <url> --hook --async <event>` | Asynchronous hook relay. Sends the payload as a JSON-RPC notification (no reply expected) and closes the connection cleanly so the message is delivered before the proxy exits. |
| `mcp-proxy --config <profile>` | Reads the URL, extra headers, and CA certificate from `~/.punt-labs/mcp-proxy/<profile>.toml`. Combines with any of the modes above. |
| `mcp-proxy --request-timeout <duration> <url>` | Sets how long a message from stdin waits for an unreachable daemon (Go duration syntax, default `30s`; zero and negative values are rejected with exit `2`). A request still undelivered then gets a JSON-RPC error, code `-32000`, `mcp-proxy: daemon unreachable for <duration>`, with its original `id`. A notification is dropped and counted in the log. The proxy keeps retrying; the next request gets its own deadline. Overrides `request_timeout` in the profile. |
| `mcp-proxy --version` or `mcp-proxy version` | Prints `mcp-proxy <version>` and exits `0`. |
| `mcp-proxy --help` or `mcp-proxy -h` | Prints the full flag reference and exits `0`. |

In proxy mode the proxy does not change message contents. It reads only the `method` and `id` fields of outgoing messages, to cache the handshake it replays after a reconnect.

## Setup

### Environment Variables

| Variable | Default | Effect |
|----------|---------|--------|
| `MCP_PROXY_TOKEN` | *(unset)* | Bearer token sent as `Authorization: Bearer <token>` when the WebSocket connection opens. |
| `MCP_PROXY_PING_INTERVAL` | `5s` | How often the proxy sends a WebSocket ping. Set to `0` to turn keepalive off. |
| `MCP_PROXY_PONG_TIMEOUT` | `2s` | How long the proxy waits for a pong before it treats the daemon as unresponsive and reconnects. |
| `MCP_PROXY_DEBUG` | *(unset)* | `1` or `true` enables DEBUG records in the private log. Custom log paths are no longer supported. |
| `PUNT_TELEMETRY` | *(unset)* | `off` disables all Punt Labs usage capture. |
| `MCP_PROXY_TELEMETRY` | *(unset)* | `off` disables mcp-proxy usage capture. |

### Config File

For new integrations, install a private TOML file named after the profile.
For example, `~/.punt-labs/mcp-proxy/orchard.toml` contains one section:

```toml
[orchard]
version = 1
discovery = "static"
url = "wss://daemon.example.org/mcp"
transport = "websocket"
auth = "bearer"
harness = "claude"
hooks = "disabled"
request_timeout = "30s"
```

```sh
mcp-proxy --config orchard --check-config
mcp-proxy --config orchard --profile-version 1 --health
mcp-proxy --config orchard --profile-version 1
```

`--check-config` validates the file offline. It does not check credentials,
read the CA certificate or contact the daemon. Run `--health` separately.
`--config NAME` requires `~/.punt-labs/mcp-proxy/NAME.toml` and a matching
`[NAME]` section, even if you also pass a URL. Names never select defaults.
Use `--profile-version 1` in launchers to reject unversioned profiles.
A declared version also enables strict validation under `--config` alone.
Unknown fields and unsupported combinations fail before connecting.
Keys are lowercase. Versioned profiles reject positional URLs.

WebSocket profiles support static MCP endpoints and Claude
identity or `harness = "none"` to omit Claude context. Set `hooks` to
`websocket` for `/hook`, `http` for POST, or `disabled`. Supply a
bearer token through `MCP_PROXY_TOKEN`. `auth = "none"` requires a numeric
loopback address and an unset or empty token. Remote hosts require `wss`
and bearer authentication. The optional `ca_cert` is an absolute path for
`wss`. Omit credentials, queries and fragments from URLs. `request_timeout`
is optional and `--request-timeout` overrides it. The file must belong to
the current user and have mode `0600` or stricter.

### Stateful Streamable HTTP

Save `~/.punt-labs/mcp-proxy/hub.toml` with mode `0600`. Replace `8420`
with the listener port. Start one `mcp-proxy --config hub --profile-version 1`
process per stdio client.

```toml
[hub]
version = 1
discovery = "static"
transport = "streamable-http"
url = "http://127.0.0.1:8420/mcp"
auth = "none"
harness = "none"
hooks = "disabled"
```

With `harness = "none"`, the URL may include one public routing key,
for example `/mcp?session_key=alpha`. Use 1–256 ASCII letters, digits,
or `._~-`. Other queries and fragments are rejected. To use Claude's
declared identity instead, omit the query and select `harness = "claude"`.
The header mappings below apply to every request in that session.

Only numeric loopback addresses permit HTTP or `auth = "none"`. Remote
servers require HTTPS, `auth = "bearer"` and `MCP_PROXY_TOKEN`. An absolute
`ca_cert` path pins HTTPS trust to that PEM file. Redirects are refused.
`--health` opens and deletes a temporary session without Claude identity.

The server must return `Mcp-Session-Id` on successful initialization. The
proxy forwards server pings during negotiation. If initialization fails,
the proxy forwards the JSON-RPC error and exits with a nonzero status.
The proxy accepts JSON and server-sent events (SSE), including unsolicited
messages on GET. For stdio, it removes only raw carriage returns and line
feeds from validated JSON and adds one newline after each message. Spaces,
tabs and escaped characters remain unchanged.

Each POST has a `request_timeout` deadline (default `30s`, overridable by
`--request-timeout`). Messages are limited to 1 MiB. Alongside 64 concurrent
calls, the proxy allows eight ordinary notification POSTs and queues 64 more.
Cancellations and responses to server requests each have four dedicated
POST slots and eight queue entries. If a message cannot enter its queue,
the proxy pauses stdin until space opens. A dropped GET reconnects with the
same session. Events during a gap may be lost. POSTs are never replayed.
On session loss, start a new proxy
and initialize again. Check the outcome of interrupted operations before
retrying. Shutdown sends a best-effort DELETE.

### Harness identity

Claude profiles normally send `session_key` and, for hooks only, `run`
in the query. To send headers instead, declare `session_header` and any
optional fields below within the profile. Use distinct `X-` names.

```toml
session_header = "X-Example-Session"
run_header = "X-Example-Run"
cwd_header = "X-Example-Cwd"
plugin_root_header = "X-Example-Root"
channel_flags_header = "X-Example-Flags"
```

Mapped connections require a declared session. A hook can supply the ID
from its payload if the environment omits it. Conflicting IDs fail before
dialing. Only hooks claim a run. Startup and resume can forward the escaped
plugin path and names of enabled channel flags. Decode the path once.
Health probes carry no harness context.

### Private run directory

For a loopback daemon that issues single-use bindings, specify paths
relative to the current user's home. The following profile needs a private
`0700` directory and two user-owned regular files at `0600` or stricter.
The listener file contains a decimal port, and the token file contains
43 URL-safe characters. Never embed the secret in a profile.

```toml
[orchard]
version = 1
discovery = "run-directory"
run_directory = ".orchard/run"
port_file = "listener"
token_file = "secret"
auth = "challenge-response"
proof_namespace = "orchard"
challenge_path = "/start"
bind_path = "/finish"
health_path = "/ready"
transport = "websocket"
url = "/mcp"
harness = "none"
hooks = "disabled"
```

The host is always `127.0.0.1`. The proxy checks the port-bound daemon
proof before binding. Health requires a valid proof and HTTP 200, without
a ticket. Each reconnect reads both files again and obtains a fresh binding.
A missing port file stops discovery.

### HTTP hooks

For a static WebSocket or private run-directory profile, replace the
`hooks` setting with these fields:

```toml
hooks = "http"
hook_path = "/events/{event}"
hook_mode = "wait"
```

Claude HTTP hooks require a `session_header`. The event name may contain
letters, digits, underscores and hyphens. The endpoint uses the same host,
port, authentication and certificate authority as MCP. `wss` selects HTTPS.
The proxy sends a fresh `X-Request-ID` and the original JSON, with no
redirect or automatic retry. Wait mode requires HTTP 200 and prints the
reply. Async mode requires 202 and discards the body. Omit `hook_mode`
to choose per invocation with `--async`. Explicit `wait` rejects `--async`.
Transport failure exits nonzero. Guard wrappers must treat failure as a
denial; observational wrappers can report the failure and continue.

### Unversioned profiles

Instead of passing a URL, you can keep connection details in a named profile:

```bash
mcp-proxy --config example
```

This reads `~/.punt-labs/mcp-proxy/example.toml`:

```toml
[example]
url = "wss://daemon.example.com:9000/mcp"
ca_cert = "/path/to/ca.pem"
request_timeout = "30s"

[example.headers]
Authorization = "Bearer <token>"
```

- `url` is the daemon URL (`ws://` or `wss://`).
- `ca_cert` is the path to a PEM CA certificate used to verify the daemon's TLS certificate. It applies only to `wss://` URLs; without it the system certificates are used.
- `request_timeout` is how long a message waits for an unreachable daemon, as a Go duration string. It must be positive; the default is `30s`. `--request-timeout` on the command line takes precedence.
- `[<profile>.headers]` lists extra HTTP headers sent when the connection opens. An `Authorization` header here overrides `MCP_PROXY_TOKEN`.

The file must have `0600` permissions or stricter. Supply a URL in the
profile or on the command line. A positional URL overrides `url` and still
receives the configured headers and `ca_cert`. Use only trusted destinations.
To connect directly without profile settings, omit `--config`:

```sh
mcp-proxy --health ws://127.0.0.1:9000/mcp
```

### Diagnostics and Usage

Proxy, hook, and health diagnostics are written at INFO and above to
`~/.punt-labs/mcp-proxy/logs/mcp-proxy.log`. The log and its five
rotating backups are private (`0600`) and limited to 5 MiB each. Look
there for connection, retry, and shutdown diagnostics. Logs do not go to
MCP stdout or contain URLs, tokens, or message contents.
If the rotation lock is held for two seconds during startup, the command
warns once on stderr and continues without file diagnostics.

By default, each completed proxy, hook, or health operation records its
kind, duration, and outcome in `~/.punt-labs/mcp-proxy/telemetry.db`.
The private SQLite store retains usage for 90 days. No usage leaves the
machine. Either environment off switch above disables capture without
disabling diagnostic logs. To disable capture in configuration, put
`disabled = true` in `~/.punt-labs/mcp-proxy/telemetry.conf` (TOML). The same
file accepts `retention_days` from 1 to 3650. The settings file is separate
from daemon connection profiles.

## Exit Codes

| Code | Meaning |
|------|---------|
| `0` | Proxy stopped because stdin closed, health check succeeded, or hook relay succeeded |
| `1` | Runtime error, health check failure, daemon error reply, or shutdown by signal |
| `2` | Usage error (missing or malformed arguments) |

## Signal Handling

The first `SIGINT` or `SIGTERM` closes the daemon connection and stops the proxy with exit code `1`. A second signal forces an immediate exit.

## Daemon Requirements

A daemon that `mcp-proxy` connects to must:

1. Accept WebSocket connections with the `mcp` subprotocol (`Sec-WebSocket-Protocol: mcp`).
2. Speak MCP JSON-RPC 2.0, one JSON object per WebSocket text frame.
3. Be started separately. The proxy does not start the daemon; if the daemon is unreachable, the proxy retries with backoff until it is.

A daemon can also read the `session_key` query parameter to keep state per session, and can push server-initiated messages (for example `notifications/tools/list_changed`), which the proxy writes to stdout as they arrive.

[docs/daemon-guide.md](docs/daemon-guide.md) covers WebSocket ping and pong handling, session identity, authentication, and the hook endpoint.

## How It Works

```text
                    stdio                      WebSocket
Claude Code ◄──────────────► mcp-proxy ◄──────────────────────► daemon
             MCP JSON-RPC                                       (one process)
```

**Session identity.** Claude Code sets `CLAUDE_CODE_SESSION_ID` (the session) for MCP servers and hooks, and `CLAUDE_PID` (the Claude Code run) for hooks only. In proxy mode the proxy connects with `?session_key=<CLAUDE_CODE_SESSION_ID>`; with `--hook` it connects with `?session_key=<CLAUDE_CODE_SESSION_ID>&run=<CLAUDE_PID>`. A daemon learns the run from the SessionStart hook. A variable that is absent, empty, longer than 128 bytes, not valid UTF-8, or holds a control or format character is left out of the URL, and any `session_key` or `run` already in the daemon URL is removed; the proxy never guesses a value and never inspects other processes. The values are read once at start: after `/clear` the MCP connection stays open and still carries the old session id, so a daemon that needs the current session takes it from the hook-stamped tool call. `make test-claude` checks this against a real Claude Code.

**Forwarding.** Messages pass in both directions over one WebSocket connection. Messages the daemon sends on its own, such as `notifications/tools/list_changed`, appear on stdout as soon as they arrive.

**Reconnect.** After a failed dial or disconnect, the proxy waits 250 ms, 500 ms, 1 s, 2 s, 4 s, then 5 s between attempts until shutdown. A successful MCP `initialize` result resets the delay. Connection failures and delays appear in the private log.

**Authorization suspended.** HTTP 401 or 403 during authorization or upgrade, or WebSocket policy close 1008, pauses application traffic. The proxy keeps stdio open, reports the required action once on stderr and answers expired requests with an authorization error. Closing stdin or cancelling the process ends the wait.

The proxy rechecks access after 5, 10, 20, 40 and then 60 seconds between attempts, continuing at 60 seconds until access returns or you cancel. A server `Retry-After` can extend the wait, including after rotation. A server-side grant can restore access with the same credential. Checks use the configured authorization exchange and WebSocket upgrade without prompting or sending a tool call. The proxy requires a WebSocket pong and any cached MCP initialization result before releasing queued messages. It reports recovery on stderr.

The proxy also checks local credentials on the faster reconnect schedule. Rotate the private run-directory token or the existing `Authorization` header in a named unversioned profile. A positional URL override disables profile credential reload. If the effective token comes from `MCP_PROXY_TOKEN`, the denial notice explains when to restart: only a new process can inherit a changed environment value. Restoring server access with the same token needs no restart.

During a suspension, a previously denied credential waits for the scheduled access check, even if another credential was tried in between. The proxy tracks up to 64 denied credential fingerprints in memory. At that limit it uses scheduled probes for all credentials until recovery clears the history. The history contains no raw tokens.

**Endpoint identity.** Changing a profile URL, CA path or routing header could send credentials or queued traffic to a different service. Reload rejects those changes. An invalid daemon proof can mean an unrelated process owns a stale local port. The proxy waits for a changed private listener port or token and requires a fresh proof before binding or upgrading. A timer alone cannot override an identity mismatch.

**Uncertain delivery.** If a WebSocket write fails or the connection drops before a reply arrives, the daemon may already have acted on the request. The proxy answers each outstanding application request once with JSON-RPC error `-32000`, `mcp-proxy: delivery uncertain; request not retried`. It never replays those requests. Check the outcome before submitting one again. Messages still awaiting their first write keep their order and deadlines.

The proxy tracks up to 4,096 unanswered application requests per WebSocket connection, with a combined limit of 4 MiB of encoded request IDs. Excess requests receive error `-32000` before sending. Replies free capacity. The connection stays open.

**Keepalive.** The proxy sends a WebSocket ping every `MCP_PROXY_PING_INTERVAL`. If no pong arrives within `MCP_PROXY_PONG_TIMEOUT`, it closes the connection and reconnects. This catches a daemon whose TCP connection stays open after it has stopped processing messages.

**Formal specification.** The bridge protocol is described in a [Z specification](docs/mcp-proxy.tex) that has been model-checked with ProB. Some Go tests are derived from the test partitions of that specification.

## Documentation

[Design decisions](DESIGN.md) |
[Daemon guide](docs/daemon-guide.md) |
[Distribution](docs/distribution.md) |
[Z specification](docs/mcp-proxy.tex) |
[Contributing](CONTRIBUTING.md) |
[Changelog](CHANGELOG.md)

The development gate, `make check`, scans against the public Go vulnerability
database by default. The snapshot uses an Ethos-managed copy via `VULNCHECK_DB`;
see the [handoff snapshot setup](CONTRIBUTING.md#ethos-handoff-snapshot).

## License

MIT
