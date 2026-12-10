// Package claudeaccept runs the real Claude Code against the real mcp-proxy
// binary and records what a daemon receives. Its tests build only under the
// claude tag, so go test ./... and make check never run them; make test-claude
// does.
package claudeaccept
