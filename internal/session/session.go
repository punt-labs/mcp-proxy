// Package session reads the session identity Claude Code declares in the
// environment of every MCP server and hook it spawns.
package session

import (
	"log/slog"
	"unicode"
	"unicode/utf8"
)

// Environment variables Claude Code sets for the processes it spawns.
const (
	SessionVar = "CLAUDE_CODE_SESSION_ID"
	RunVar     = "CLAUDE_PID"
)

// MaxValueLen is the longest value, in bytes, the proxy forwards.
const MaxValueLen = 128

// Identity is what Claude Code declared about the process that spawned us.
// A field is empty when the variable was absent, empty or unusable; the
// daemon then assigns its own handle. Nothing is guessed in its place.
type Identity struct {
	Session string // CLAUDE_CODE_SESSION_ID, sent as session_key
	Run     string // CLAUDE_PID, sent as run
}

// FromEnv builds an Identity from lookup, which has the signature of
// os.LookupEnv. Every omission is logged by variable name and reason, never
// by value: an absent or empty variable at debug, an invalid one at warn.
// It then logs once what will be sent.
func FromEnv(lookup func(string) (string, bool), logger *slog.Logger) Identity {
	id := Identity{
		Session: declared(lookup, SessionVar, logger),
		Run:     declared(lookup, RunVar, logger),
	}
	run := id.Run
	if run == "" {
		run = "none"
	}
	logger.Debug("Declared session identity", "run", run, "session", presence(id.Session))
	return id
}

func presence(v string) string {
	if v == "" {
		return "absent"
	}
	return "present"
}

func declared(lookup func(string) (string, bool), name string, logger *slog.Logger) string {
	v, ok := lookup(name)
	switch {
	case !ok:
		logger.Debug("Session variable omitted", "variable", name, "reason", "absent")
		return ""
	case v == "":
		logger.Debug("Session variable omitted", "variable", name, "reason", "empty")
		return ""
	case !usable(v):
		logger.Warn("Session variable omitted", "variable", name, "reason", "invalid")
		return ""
	}
	return v
}

// usable reports whether v is safe to forward: valid UTF-8, at most
// MaxValueLen bytes, and free of control, format (such as U+202E or U+200B)
// and line or paragraph separator (U+2028, U+2029) characters.
func usable(v string) bool {
	if len(v) > MaxValueLen || !utf8.ValidString(v) {
		return false
	}
	for _, r := range v {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || r == '\u2028' || r == '\u2029' {
			return false
		}
	}
	return true
}
