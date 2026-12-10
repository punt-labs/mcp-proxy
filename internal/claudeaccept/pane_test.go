//go:build claude

package claudeaccept

import (
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// paneSeq makes tmux socket names unique within one test process.
var paneSeq atomic.Int64

// pane is a detached tmux session running one command, on a tmux server of
// its own so it never touches the user's sessions.
type pane struct {
	t      *testing.T
	socket string
}

const sessionName = "claude"

// startPane runs shellCmd in cwd inside a new detached tmux session, killed
// when t ends.
func startPane(t *testing.T, cwd, shellCmd string) *pane {
	t.Helper()
	p := &pane{t: t, socket: fmt.Sprintf("mcp-proxy-accept-%d-%d", time.Now().UnixNano(), paneSeq.Add(1))}
	t.Cleanup(func() {
		_ = exec.Command("tmux", "-L", p.socket, "kill-server").Run()
	})
	p.must("new-session", "-d", "-s", sessionName, "-x", "200", "-y", "50", "-c", cwd, shellCmd)
	return p
}

// must runs a tmux command and fails the test if it fails.
func (p *pane) must(args ...string) string {
	p.t.Helper()
	out, err := exec.Command("tmux", append([]string{"-L", p.socket}, args...)...).CombinedOutput()
	if err != nil {
		p.t.Fatalf("tmux %s: %v: %s", strings.Join(args, " "), err, out)
	}
	return string(out)
}

// screen returns the text currently shown in the pane.
func (p *pane) screen() string {
	out, err := exec.Command("tmux", "-L", p.socket, "capture-pane", "-p", "-t", sessionName).CombinedOutput()
	if err != nil {
		return fmt.Sprintf("(capture-pane failed: %v: %s)", err, out)
	}
	return string(out)
}

// pid returns the process id of the command the pane runs. It is Claude
// Code's own id when the command is env exec-ing claude.
func (p *pane) pid() int {
	p.t.Helper()
	out := strings.TrimSpace(p.must("display", "-p", "-t", sessionName, "#{pane_pid}"))
	n, err := strconv.Atoi(out)
	if err != nil {
		p.t.Fatalf("pane pid %q is not a number: %v", out, err)
	}
	return n
}

// keys sends named keys, such as Enter or Down, to the pane.
func (p *pane) keys(names ...string) {
	p.t.Helper()
	p.must(append([]string{"send-keys", "-t", sessionName}, names...)...)
}

// submit types text into the pane, waits until it is on screen, and presses
// Enter. Waiting for the echo keeps Enter from racing the typed text.
func (p *pane) submit(text string) {
	p.t.Helper()
	p.must("send-keys", "-t", sessionName, "-l", "--", text)
	echo := text
	if len(echo) > 24 {
		echo = echo[:24]
	}
	if !waitFor(10*time.Second, func() bool { return strings.Contains(p.screen(), echo) }) {
		p.t.Fatalf("typed %q but it never appeared on screen:\n%s", text, p.screen())
	}
	p.keys("Enter")
}

// answerTrustPrompt accepts Claude Code's folder-trust dialog when it is
// showing. The dialog starts on "No, exit", so Down comes before Enter.
func (p *pane) answerTrustPrompt() {
	s := p.screen()
	if !strings.Contains(s, "trust this folder") {
		return
	}
	if strings.Contains(s, "❯ No, exit") {
		p.keys("Down")
		return
	}
	p.keys("Enter")
}
