package transport_test

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/punt-labs/mcp-proxy/internal/session"
	"github.com/punt-labs/mcp-proxy/internal/testutil"
	"github.com/punt-labs/mcp-proxy/internal/transport"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestDial_SessionParameters checks, for the proxy and the hook relay alike,
// that each field of the identity reaches the daemon as its query parameter
// and that an empty field is omitted rather than sent blank.
func TestDial_SessionParameters(t *testing.T) {
	dials := []struct {
		name string
		url  func(*testutil.MockDaemon) string
		dial func(context.Context, string, session.Identity) (*websocket.Conn, error)
	}{
		{
			"Dial",
			(*testutil.MockDaemon).URL,
			func(ctx context.Context, u string, id session.Identity) (*websocket.Conn, error) {
				return transport.Dial(ctx, u, id, nil, "", slog.New(slog.NewTextHandler(io.Discard, nil)))
			},
		},
		{
			"DialHook",
			(*testutil.MockDaemon).HookURL,
			func(ctx context.Context, u string, id session.Identity) (*websocket.Conn, error) {
				return transport.DialHook(ctx, u, id, nil, "", slog.New(slog.NewTextHandler(io.Discard, nil)))
			},
		},
	}
	ids := []struct {
		name        string
		id          session.Identity
		wantSession string
		wantRun     string
		hasSession  bool
		hasRun      bool
	}{
		{"both", session.Identity{Session: "abc-123", Run: "4101"}, "abc-123", "4101", true, true},
		{"session only", session.Identity{Session: "abc-123"}, "abc-123", "", true, false},
		{"run only", session.Identity{Run: "4101"}, "", "4101", false, true},
		{"neither", session.Identity{}, "", "", false, false},
		{"encoded", session.Identity{Session: "a b&c=d", Run: "1"}, "a b&c=d", "1", true, true},
	}
	for _, dl := range dials {
		for _, tt := range ids {
			t.Run(dl.name+"/"+tt.name, func(t *testing.T) {
				d := testutil.NewMockDaemon()
				defer d.Close()
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()

				conn, err := dl.dial(ctx, dl.url(d), tt.id)
				require.NoError(t, err)
				defer func() { _ = conn.CloseNow() }()

				qs := d.Queries()
				require.Len(t, qs, 1)
				assert.Equal(t, tt.hasSession, qs[0].Has("session_key"), "query: %v", qs[0])
				assert.Equal(t, tt.hasRun, qs[0].Has("run"), "query: %v", qs[0])
				assert.Equal(t, tt.wantSession, qs[0].Get("session_key"))
				assert.Equal(t, tt.wantRun, qs[0].Get("run"))
			})
		}
	}
}

// TestDial_URLQueryCannotForgeIdentity checks that session_key and run in the
// daemon URL never reach the daemon: only the declared identity does.
func TestDial_URLQueryCannotForgeIdentity(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	dials := []struct {
		name string
		url  func(*testutil.MockDaemon) string
		dial func(context.Context, string, session.Identity) (*websocket.Conn, error)
	}{
		{"Dial", (*testutil.MockDaemon).URL, func(ctx context.Context, u string, id session.Identity) (*websocket.Conn, error) {
			return transport.Dial(ctx, u, id, nil, "", logger)
		}},
		{"DialHook", (*testutil.MockDaemon).HookURL, func(ctx context.Context, u string, id session.Identity) (*websocket.Conn, error) {
			return transport.DialHook(ctx, u, id, nil, "", logger)
		}},
	}
	ids := []struct {
		name        string
		id          session.Identity
		wantSession string
		wantRun     string
	}{
		{"empty identity", session.Identity{}, "", ""},
		{"declared identity", session.Identity{Session: "real", Run: "7"}, "real", "7"},
		{"session only", session.Identity{Session: "real"}, "real", ""},
	}
	for _, dl := range dials {
		for _, tt := range ids {
			t.Run(dl.name+"/"+tt.name, func(t *testing.T) {
				d := testutil.NewMockDaemon()
				defer d.Close()
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()

				conn, err := dl.dial(ctx, dl.url(d)+"?session_key=forged&run=999&keep=1", tt.id)
				require.NoError(t, err)
				defer func() { _ = conn.CloseNow() }()

				qs := d.Queries()
				require.Len(t, qs, 1)
				assert.Equal(t, tt.wantSession != "", qs[0].Has("session_key"), "query: %v", qs[0])
				assert.Equal(t, tt.wantRun != "", qs[0].Has("run"), "query: %v", qs[0])
				assert.Equal(t, tt.wantSession, qs[0].Get("session_key"))
				assert.Equal(t, tt.wantRun, qs[0].Get("run"))
				assert.Equal(t, "1", qs[0].Get("keep"))
			})
		}
	}
}

// TestDial_RedirectIsNotFollowed checks that a redirected upgrade is reported
// as an HTTP status and the redirect target never receives a request.
func TestDial_RedirectIsNotFollowed(t *testing.T) {
	var targetHits int
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		targetHits++
		w.WriteHeader(http.StatusOK)
	}))
	defer target.Close()
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/?session_key=forged", http.StatusFound)
	}))
	defer redirect.Close()

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	_, err := transport.Dial(t.Context(), "ws"+strings.TrimPrefix(redirect.URL, "http"), session.Identity{Session: "real"}, nil, "", logger)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "HTTP status 302")
	assert.Zero(t, targetHits)
}

func TestDial_UpgradeFailureReportsStatus(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()
	var logs strings.Builder
	logger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))

	_, err := transport.Dial(t.Context(), "ws"+strings.TrimPrefix(srv.URL, "http"), session.Identity{}, nil, "", logger)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "HTTP status 500")
	assert.Contains(t, logs.String(), "status=500")
}
