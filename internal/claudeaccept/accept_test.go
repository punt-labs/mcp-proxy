//go:build claude

package claudeaccept

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"text/tabwriter"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	serverName = "probe"
	toolName   = "mcp__" + serverName + "__" + probeTool
	prompt     = "Call the " + probeTool + " tool once and reply with its output only."
	budget     = 120 * time.Second // for one Claude Code step: start up, or one model turn
)

// TestClaudeCode_DeclaredIdentity runs the real Claude Code against the real
// mcp-proxy binary, through one /clear, and checks what the daemon receives
// from the proxy and from the hooks.
func TestClaudeCode_DeclaredIdentity(t *testing.T) {
	claude, err := exec.LookPath("claude")
	if err != nil {
		t.Skip("claude is not on PATH")
	}
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux is not on PATH")
	}
	bin := buildProxy(t)

	cases := []struct {
		name string
		env  string // arguments to env(1) that set or clear CLAUDE_PID
	}{
		{"pid_unset", "-u CLAUDE_PID"},
		// A Claude Code started inside another inherits the outer one's value.
		{"pid_inherited", "CLAUDE_PID=1"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runScenario(t, claude, bin, tc.env)
		})
	}
}

// runScenario drives one Claude Code session: a tool call, /clear, a second
// tool call. It then asserts on what the daemon recorded.
func runScenario(t *testing.T, claude, bin, pidEnv string) {
	d := newDaemon(t)
	cwd, cfg := t.TempDir(), t.TempDir()
	mcp := writeMCPConfig(t, cfg, bin, d.mcpURL())
	settings := writeSettings(t, cfg, bin, d.baseURL())

	// PUNT_TELEMETRY=off keeps the run out of the user's usage telemetry; the
	// children inherit it. CLAUDE_CODE_SESSION_ID is cleared so only this run's
	// own id reaches its children.
	cmd := fmt.Sprintf("env -u CLAUDE_CODE_SESSION_ID %s PUNT_TELEMETRY=off %s --strict-mcp-config --mcp-config %s --settings %s --model haiku",
		pidEnv, claude, mcp, settings)
	p := startPane(t, cwd, cmd)
	pid := p.pid()
	requireIsOurClaude(t, pid, mcp)

	recorded := false
	record := func() {
		if !recorded {
			recorded = true
			logConnections(t, d, pid)
		}
	}
	t.Cleanup(record)

	require.True(t, waitFor(budget, func() bool {
		p.answerTrustPrompt()
		return hasMessage(d.kind("mcp"), "tools/list")
	}), "Claude Code never listed the probe tool; screen:\n%s", p.screen())

	p.submit(prompt)
	require.True(t, waitFor(budget, func() bool { return d.totalCalls() >= 1 }),
		"no tools/call after the first prompt; screen:\n%s", p.screen())

	p.submit("/clear")
	require.True(t, waitFor(budget, func() bool { return len(hooksNamed(d, "SessionStart")) >= 2 }),
		"no SessionStart hook after /clear; screen:\n%s", p.screen())

	p.submit(prompt)
	require.True(t, waitFor(budget, func() bool { return d.totalCalls() >= 2 }),
		"no second tools/call after /clear; screen:\n%s", p.screen())
	require.True(t, waitFor(budget, func() bool { return len(d.kind("hook")) >= 4 }),
		"fewer than four hook connections; screen:\n%s", p.screen())
	record()

	assertIdentity(t, d, pid)
}

// assertIdentity checks the identity the daemon was told, against what Claude
// Code itself reported in its hook payloads.
func assertIdentity(t *testing.T, d *daemon, pid int) {
	t.Helper()
	hooks := d.kind("hook")
	var events []string
	for _, h := range hooks {
		events = append(events, h.event())
	}
	require.Equal(t, []string{"SessionStart", "PreToolUse", "SessionStart", "PreToolUse"}, events,
		"hook events in arrival order")
	first, second := hooks[0].payload(), hooks[2].payload()
	require.NotEmpty(t, first, "first SessionStart payload has no session_id")
	assert.NotEqual(t, first, second, "SessionStart after /clear must carry a new session id")
	assert.Equal(t, first, hooks[1].payload(), "PreToolUse before /clear carries the first session id")
	assert.Equal(t, second, hooks[3].payload(), "PreToolUse after /clear carries the second session id")

	for i, h := range hooks {
		key, _ := h.session()
		assert.Equal(t, h.payload(), key, "hook %d (%s): session_key must equal the payload's session_id", i, h.event())
		run, has := h.run()
		want := strconv.Itoa(pid)
		if run == "1" && want != "1" {
			assert.Fail(t, "hook carries an inherited CLAUDE_PID",
				"hook %d (%s): run=1 is the CLAUDE_PID Claude Code inherited, not Claude Code's own pid %s: Claude Code does not set CLAUDE_PID for its hooks", i, h.event(), want)
			continue
		}
		assert.True(t, has && run == want, "hook %d (%s): run = %q (present %v), want Claude Code's pid %s", i, h.event(), run, has, want)
	}

	mcp := d.kind("mcp")
	require.Len(t, mcp, 1, "exactly one MCP connection for the whole run, across /clear")
	proxy := mcp[0]
	key, has := proxy.session()
	assert.True(t, has && key == first, "proxy session_key = %q (present %v), want the first session id %s: the MCP server is spawned once and keeps that id after /clear", key, has, first)
	run, hasRun := proxy.run()
	assert.False(t, hasRun, "proxy connection must not send run: its CLAUDE_PID is not Claude Code's own (run=%q)", run)
	assert.Equal(t, 2, proxy.calls(), "both tools/call, before and after /clear, travel on the one proxy connection")
	assert.False(t, proxy.Closed, "the proxy connection stays open across /clear")
}

// logConnections writes a compact table of every connection the daemon saw.
func logConnections(t *testing.T, d *daemon, pid int) {
	t.Helper()
	var b strings.Builder
	w := tabwriter.NewWriter(&b, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "#\tkind\twhat\tsession_key\trun\tpayload session_id\tsubprotocol")
	for i, c := range d.snapshot() {
		what := fmt.Sprintf("%d msgs, %d calls", len(c.Messages), c.calls())
		if c.Kind == "hook" {
			what = c.event()
		}
		key, hasKey := c.session()
		run, hasRun := c.run()
		fmt.Fprintf(w, "%d\t%s\t%s\t%s\t%s\t%s\t%s\n", i, c.Kind, what, show(key, hasKey), show(run, hasRun), short(c.payload()), show(c.Negotiated, c.Negotiated != ""))
	}
	_ = w.Flush()
	t.Logf("claude pid %d; connections the daemon accepted (ids shortened):\n%s", pid, b.String())
}

func show(v string, present bool) string {
	if !present {
		return "-"
	}
	return short(v)
}

// short keeps the first eight characters of a UUID-sized value.
func short(v string) string {
	if len(v) > 8 && strings.Count(v, "-") == 4 {
		return v[:8]
	}
	return v
}

func hasMessage(cs []conn, method string) bool {
	for _, c := range cs {
		for _, m := range c.Messages {
			if m.Method == method {
				return true
			}
		}
	}
	return false
}

func hooksNamed(d *daemon, event string) []conn {
	var out []conn
	for _, h := range d.kind("hook") {
		if h.event() == event {
			out = append(out, h)
		}
	}
	return out
}

// requireIsOurClaude fails unless pid is the claude process launched with
// mcpConfig, which proves the tmux pane's pid is Claude Code's own.
func requireIsOurClaude(t *testing.T, pid int, mcpConfig string) {
	t.Helper()
	var cmdline string
	ok := waitFor(10*time.Second, func() bool {
		out, err := exec.Command("ps", "-o", "command=", "-p", strconv.Itoa(pid)).Output()
		cmdline = strings.TrimSpace(string(out))
		return err == nil && strings.Contains(cmdline, mcpConfig)
	})
	require.True(t, ok, "pane pid %d is not the claude process (command: %q)", pid, cmdline)
}

// buildProxy builds cmd/mcp-proxy into a temporary directory.
func buildProxy(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "mcp-proxy")
	cmd := exec.Command("go", "build", "-o", bin, "./cmd/mcp-proxy")
	cmd.Dir = moduleRoot(t)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "go build: %s", out)
	return bin
}

func moduleRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	require.NoError(t, err)
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		require.NotEqual(t, dir, parent, "no go.mod above the working directory")
		dir = parent
	}
}

// writeMCPConfig writes an mcp.json with one server: the proxy against url.
func writeMCPConfig(t *testing.T, dir, bin, url string) string {
	t.Helper()
	return writeJSON(t, filepath.Join(dir, "mcp.json"), map[string]any{
		"mcpServers": map[string]any{
			serverName: map[string]any{"command": bin, "args": []string{url}},
		},
	})
}

// writeSettings writes a settings.json that relays SessionStart and the probe
// tool's PreToolUse to the daemon through the proxy's hook mode, and allows the
// probe tool so no permission prompt interrupts the run.
func writeSettings(t *testing.T, dir, bin, baseURL string) string {
	t.Helper()
	hook := func(event string) []any {
		return []any{map[string]any{"type": "command", "command": fmt.Sprintf("%s %s --hook --async %s", bin, baseURL, event)}}
	}
	return writeJSON(t, filepath.Join(dir, "settings.json"), map[string]any{
		"permissions": map[string]any{"allow": []string{toolName}},
		"hooks": map[string]any{
			"SessionStart": []any{map[string]any{"hooks": hook("SessionStart")}},
			"PreToolUse":   []any{map[string]any{"matcher": "mcp__" + serverName + "__.*", "hooks": hook("PreToolUse")}},
		},
	})
}

func writeJSON(t *testing.T, path string, v any) string {
	t.Helper()
	b, err := json.MarshalIndent(v, "", "  ")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, b, 0o600))
	return path
}
