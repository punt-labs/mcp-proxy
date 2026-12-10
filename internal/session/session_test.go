package session_test

import (
	"io"
	"log/slog"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/punt-labs/mcp-proxy/internal/session"
)

func lookup(env map[string]string) func(string) (string, bool) {
	return func(k string) (string, bool) {
		v, ok := env[k]
		return v, ok
	}
}

func TestFromEnv(t *testing.T) {
	tests := []struct {
		name string
		env  map[string]string
		want session.Identity
	}{
		{"both", map[string]string{session.SessionVar: "abc-123", session.RunVar: "4101"}, session.Identity{Session: "abc-123", Run: "4101"}},
		{"neither", map[string]string{}, session.Identity{}},
		{"session only", map[string]string{session.SessionVar: "abc-123"}, session.Identity{Session: "abc-123"}},
		{"run only", map[string]string{session.RunVar: "4101"}, session.Identity{Run: "4101"}},
		{"empty session", map[string]string{session.SessionVar: "", session.RunVar: "4101"}, session.Identity{Run: "4101"}},
		{"empty run", map[string]string{session.SessionVar: "abc", session.RunVar: ""}, session.Identity{Session: "abc"}},
		{"both empty", map[string]string{session.SessionVar: "", session.RunVar: ""}, session.Identity{}},
		{"newline in session", map[string]string{session.SessionVar: "a\nb", session.RunVar: "4101"}, session.Identity{Run: "4101"}},
		{"nul in run", map[string]string{session.SessionVar: "abc", session.RunVar: "41\x0001"}, session.Identity{Session: "abc"}},
		{"del in session", map[string]string{session.SessionVar: "a\x7fb"}, session.Identity{}},
		{"128 bytes kept", map[string]string{session.SessionVar: strings.Repeat("a", 128)}, session.Identity{Session: strings.Repeat("a", 128)}},
		{"129 bytes dropped", map[string]string{session.SessionVar: strings.Repeat("a", 129), session.RunVar: strings.Repeat("1", 129)}, session.Identity{}},
		{"raw C1 byte", map[string]string{session.SessionVar: "a\x85b"}, session.Identity{}},
		{"invalid UTF-8", map[string]string{session.RunVar: "41\xff"}, session.Identity{}},
		{"right-to-left override", map[string]string{session.SessionVar: "ab\u202ecd"}, session.Identity{}},
		{"zero-width space", map[string]string{session.SessionVar: "ab\u200bcd"}, session.Identity{}},
		{"line separator", map[string]string{session.SessionVar: "ab\u2028cd"}, session.Identity{}},
		{"paragraph separator", map[string]string{session.RunVar: "ab\u2029cd"}, session.Identity{}},
		{"spaces and unicode kept", map[string]string{session.SessionVar: "a b é"}, session.Identity{Session: "a b é"}},
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, session.FromEnv(lookup(tt.env), logger))
		})
	}
}

func TestFromEnvLogsRejectionByNameNotValue(t *testing.T) {
	var buf strings.Builder
	logger := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	session.FromEnv(lookup(map[string]string{session.SessionVar: "secret\nvalue"}), logger)

	assert.Contains(t, buf.String(), session.SessionVar)
	assert.NotContains(t, buf.String(), "secret")
}

func TestFromEnvLogsEveryOmission(t *testing.T) {
	tests := []struct {
		name      string
		env       map[string]string
		wantLines []string
		notLines  []string
	}{
		{
			"absent",
			map[string]string{},
			[]string{"level=DEBUG", "variable=" + session.SessionVar + " reason=absent", "variable=" + session.RunVar + " reason=absent", "run=none session=absent"},
			[]string{"level=WARN"},
		},
		{
			"empty",
			map[string]string{session.SessionVar: "", session.RunVar: ""},
			[]string{"variable=" + session.SessionVar + " reason=empty", "variable=" + session.RunVar + " reason=empty"},
			[]string{"level=WARN"},
		},
		{
			"invalid",
			map[string]string{session.SessionVar: "sec\nret", session.RunVar: "9"},
			[]string{"level=WARN", "variable=" + session.SessionVar + " reason=invalid", "run=9 session=absent"},
			[]string{"sec"},
		},
		{
			"declared",
			map[string]string{session.SessionVar: "uuid-value", session.RunVar: "9"},
			[]string{"run=9 session=present"},
			[]string{"uuid-value", "reason="},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var buf strings.Builder
			logger := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
			session.FromEnv(lookup(tt.env), logger)
			for _, w := range tt.wantLines {
				assert.Contains(t, buf.String(), w)
			}
			for _, n := range tt.notLines {
				assert.NotContains(t, buf.String(), n)
			}
		})
	}
}
