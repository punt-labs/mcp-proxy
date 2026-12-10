// Package session reads the session identity Claude Code declares in the
// environment of every MCP server and hook it spawns.
package session

import (
	"log/slog"
	"unicode"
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
// os.LookupEnv. A rejected value is logged once at debug, by name only.
func FromEnv(lookup func(string) (string, bool), logger *slog.Logger) Identity {
	return Identity{
		Session: declared(lookup, SessionVar, logger),
		Run:     declared(lookup, RunVar, logger),
	}
}

func declared(lookup func(string) (string, bool), name string, logger *slog.Logger) string {
	v, ok := lookup(name)
	if !ok || v == "" {
		return ""
	}
	if !usable(v) {
		logger.Debug("Ignoring declared session variable", "variable", name, "reason", "control_character_or_too_long")
		return ""
	}
	return v
}

func usable(v string) bool {
	if len(v) > MaxValueLen {
		return false
	}
	for _, r := range v {
		if unicode.IsControl(r) {
			return false
		}
	}
	return true
}
