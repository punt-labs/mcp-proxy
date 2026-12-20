//go:build e2e

package e2e_test

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestStreamableHandshake(t *testing.T) {
	bin := binaryPath(t)
	const ping = `{"jsonrpc":"2.0","id":"server","method":"ping"}`
	const pong = `{"jsonrpc":"2.0", "id":"server", "result":{}}`
	const rejected = `{"jsonrpc":"2.0","id":"hi","error":{"code":-32602,"message":"unsupported"}}`
	t.Run("ping", func(t *testing.T) {
		got := make(chan struct{})
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			data, _ := io.ReadAll(r.Body)
			switch string(data) {
			case initialize:
				w.Header().Set("Content-Type", "text/event-stream")
				w.Header().Set("Mcp-Session-Id", "pending")
				fmt.Fprintf(w, "data: %s\n\n", ping)
				w.(http.Flusher).Flush()
				select {
				case <-got:
					fmt.Fprintf(w, "data: %s\n\n", negotiated)
				case <-r.Context().Done():
				}
			case pong:
				assert.Equal(t, "pending", r.Header.Get("Mcp-Session-Id"))
				assert.Empty(t, r.Header.Get("Mcp-Protocol-Version"))
				close(got)
				w.WriteHeader(202)
			case initialized:
				assert.Equal(t, "2025-06-18", r.Header.Get("Mcp-Protocol-Version"))
				w.WriteHeader(202)
			default:
				w.WriteHeader(405)
			}
		}))
		t.Cleanup(server.Close)
		cmd := streamCommand(t, bin, fmt.Sprintf(streamProfile, server.URL+"/mcp"), "", "--request-timeout", "2s")
		p := beginStream(t, cmd)
		require.Equal(t, ping, p.read(t))
		p.send(t, pong)
		require.Equal(t, negotiated, p.read(t))
		p.send(t, initialized)
		require.NoError(t, p.in.Close())
		require.NoError(t, cmd.Wait())
	})
	t.Run("rejected", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, rejected)
		}))
		defer server.Close()
		cmd := streamCommand(t, bin, fmt.Sprintf(streamProfile, server.URL+"/mcp"), "")
		cmd.Stdin = strings.NewReader(initialize + "\n")
		out, err := cmd.Output()
		require.Equal(t, rejected+"\n", string(out))
		require.Error(t, err)
	})
}

func TestStreamableBusyNotifications(t *testing.T) {
	bin := binaryPath(t)
	const ping = `{"jsonrpc":"2.0","id":42,"method":"ping"}`
	const pong = `{"jsonrpc":"2.0","id":42,"result":{}}`
	const cancel = `{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":1}}`
	const notice = `{"jsonrpc":"2.0","method":"notifications/roots/list_changed"}`
	var count atomic.Int32
	full, release := make(chan struct{}), make(chan struct{})
	urgent := make(chan string, 2)
	drained := make(chan struct{}, 16)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		switch string(data) {
		case initialize:
			w.Header().Set("Mcp-Session-Id", "busy")
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, negotiated)
		case initialized:
			w.WriteHeader(202)
		case notice:
			if count.Add(1) == 8 {
				close(full)
			}
			select {
			case <-release:
				drained <- struct{}{}
				w.WriteHeader(202)
			case <-r.Context().Done():
			}
		case cancel, pong:
			urgent <- string(data)
			w.WriteHeader(202)
		case "":
			if r.Method != "GET" {
				w.WriteHeader(204)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			select {
			case <-full:
				fmt.Fprintf(w, "data: %s\n\n", ping)
				w.(http.Flusher).Flush()
				<-r.Context().Done()
			case <-r.Context().Done():
			}
		default:
			<-r.Context().Done()
		}
	}))
	t.Cleanup(server.Close)
	p := startStream(t, streamCommand(t, bin, fmt.Sprintf(streamProfile, server.URL+"/mcp"), ""))
	p.send(t, `{"jsonrpc":"2.0","id":1,"method":"tools/call"}`)
	for range 16 {
		p.send(t, notice)
	}
	require.Equal(t, ping, p.read(t))
	p.send(t, cancel)
	p.send(t, pong)
	var got []string
	for range 2 {
		select {
		case value := <-urgent:
			got = append(got, value)
		case <-time.After(2 * time.Second):
			require.FailNow(t, "urgent POST stalled behind ordinary notifications")
		}
	}
	require.ElementsMatch(t, []string{cancel, pong}, got)
	require.EqualValues(t, 8, count.Load())
	close(release)
	for range 16 {
		select {
		case <-drained:
		case <-time.After(2 * time.Second):
			require.FailNow(t, "queued notification lost")
		}
	}
	require.NoError(t, p.in.Close())
	require.NoError(t, p.cmd.Wait())
}

func TestStreamableIsolatedHTTPFailure(t *testing.T) {
	bin := binaryPath(t)
	const blocked = `{"jsonrpc":"2.0","id":1,"method":"tools/call"}`
	const failed = `{"jsonrpc":"2.0","id":2,"method":"tools/call"}`
	const ping = `{"jsonrpc":"2.0","id":3,"method":"ping"}`
	started, release := make(chan struct{}), make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		switch string(data) {
		case initialize:
			w.Header().Set("Mcp-Session-Id", "one")
			fmt.Fprint(w, negotiated)
		case initialized:
			w.WriteHeader(202)
		case blocked:
			close(started)
			select {
			case <-release:
				fmt.Fprint(w, `{"jsonrpc":"2.0","id":1,"result":{}}`)
			case <-r.Context().Done():
			}
		case failed:
			w.WriteHeader(500)
		case ping:
			fmt.Fprint(w, `{"jsonrpc":"2.0","id":3,"result":{}}`)
		default:
			w.WriteHeader(405)
		}
	}))
	t.Cleanup(server.Close)
	p := startStream(t, streamCommand(t, bin, fmt.Sprintf(streamProfile, server.URL+"/mcp"), ""))
	p.send(t, blocked)
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		require.FailNow(t, "missing blocked request")
	}
	p.send(t, failed)
	line := p.read(t)
	require.Contains(t, line, `"id":2`)
	require.Contains(t, line, `"error"`)
	p.send(t, ping)
	require.JSONEq(t, `{"jsonrpc":"2.0","id":3,"result":{}}`, p.read(t))
	close(release)
	require.JSONEq(t, `{"jsonrpc":"2.0","id":1,"result":{}}`, p.read(t))
	require.NoError(t, p.in.Close())
	require.NoError(t, p.cmd.Wait())
}
