//go:build claude

package claudeaccept

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// message is one JSON-RPC message a client sent to the daemon.
type message struct {
	Method string
	ID     json.RawMessage
	Params json.RawMessage
}

// conn is the record of one WebSocket connection the daemon accepted.
type conn struct {
	Kind       string // "mcp" (the /mcp endpoint) or "hook" (the /hook endpoint)
	Query      url.Values
	Offered    string // Sec-WebSocket-Protocol the client asked for
	Negotiated string // subprotocol the daemon selected
	Messages   []message
	Closed     bool

	ws *websocket.Conn
}

// session returns the session_key of the upgrade request, and whether the
// request carried one at all.
func (c conn) session() (string, bool) { return c.Query.Get("session_key"), c.Query.Has("session_key") }

// run returns the run of the upgrade request, and whether it carried one.
func (c conn) run() (string, bool) { return c.Query.Get("run"), c.Query.Has("run") }

// calls counts the tools/call requests the connection carried.
func (c conn) calls() int {
	n := 0
	for _, m := range c.Messages {
		if m.Method == "tools/call" {
			n++
		}
	}
	return n
}

// payload returns the session_id Claude Code put in a hook's payload.
func (c conn) payload() string {
	if len(c.Messages) == 0 {
		return ""
	}
	var p struct {
		SessionID string `json:"session_id"`
	}
	if err := json.Unmarshal(c.Messages[0].Params, &p); err != nil {
		return ""
	}
	return p.SessionID
}

// event returns the hook event name of a hook connection.
func (c conn) event() string {
	if len(c.Messages) == 0 {
		return ""
	}
	return strings.TrimPrefix(c.Messages[0].Method, "hook/")
}

// daemon is a WebSocket server that speaks enough MCP for Claude Code to list
// and call one tool, and records every connection it accepts.
type daemon struct {
	srv   *httptest.Server
	mu    sync.Mutex
	conns []*conn
}

// probeTool is the only tool the daemon offers.
const probeTool = "probe_ping"

// newDaemon starts a daemon, closed when the test ends.
func newDaemon(t *testing.T) *daemon {
	t.Helper()
	d := &daemon{}
	mux := http.NewServeMux()
	mux.HandleFunc("/mcp", d.serve("mcp"))
	mux.HandleFunc("/hook", d.serve("hook"))
	d.srv = httptest.NewServer(mux)
	t.Cleanup(d.close)
	return d
}

// baseURL is the address a hook relay is given; it appends /hook itself.
func (d *daemon) baseURL() string { return "ws" + strings.TrimPrefix(d.srv.URL, "http") }

// mcpURL is the address of the MCP endpoint the proxy bridges to.
func (d *daemon) mcpURL() string { return d.baseURL() + "/mcp" }

// snapshot returns a copy of every connection accepted so far, in arrival order.
func (d *daemon) snapshot() []conn {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]conn, len(d.conns))
	for i, c := range d.conns {
		out[i] = *c
		out[i].Messages = append([]message(nil), c.Messages...)
	}
	return out
}

// kind returns the connections of one kind, in arrival order.
func (d *daemon) kind(k string) []conn {
	var out []conn
	for _, c := range d.snapshot() {
		if c.Kind == k {
			out = append(out, c)
		}
	}
	return out
}

// totalCalls counts the tools/call requests received on every connection.
func (d *daemon) totalCalls() int {
	n := 0
	for _, c := range d.snapshot() {
		n += c.calls()
	}
	return n
}

// waitFor polls cond every 50ms until it holds or the deadline passes, and
// reports whether it held.
func waitFor(deadline time.Duration, cond func() bool) bool {
	end := time.Now().Add(deadline)
	for {
		if cond() {
			return true
		}
		if time.Now().After(end) {
			return false
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func (d *daemon) close() {
	d.mu.Lock()
	for _, c := range d.conns {
		if c.ws != nil {
			_ = c.ws.CloseNow()
		}
	}
	d.mu.Unlock()
	d.srv.Close()
}

func (d *daemon) serve(kind string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		c := &conn{Kind: kind, Query: r.URL.Query(), Offered: r.Header.Get("Sec-WebSocket-Protocol")}
		opts := &websocket.AcceptOptions{}
		if kind == "mcp" {
			opts.Subprotocols = []string{"mcp"}
		}
		ws, err := websocket.Accept(w, r, opts)
		if err != nil {
			return
		}
		ws.SetReadLimit(1 << 20)
		c.ws = ws
		c.Negotiated = ws.Subprotocol()
		d.mu.Lock()
		d.conns = append(d.conns, c)
		d.mu.Unlock()

		ctx := r.Context()
		for {
			_, data, err := ws.Read(ctx)
			if err != nil {
				break
			}
			m := parse(data)
			d.mu.Lock()
			c.Messages = append(c.Messages, m)
			d.mu.Unlock()
			if resp := answer(m); resp != nil {
				if err := ws.Write(ctx, websocket.MessageText, resp); err != nil {
					break
				}
			}
		}
		d.mu.Lock()
		c.Closed = true
		d.mu.Unlock()
		_ = ws.CloseNow()
	}
}

func parse(data []byte) message {
	var m message
	var env struct {
		Method string          `json:"method"`
		ID     json.RawMessage `json:"id"`
		Params json.RawMessage `json:"params"`
	}
	if err := json.Unmarshal(data, &env); err != nil {
		return message{Method: "unparseable", Params: data}
	}
	m.Method, m.ID, m.Params = env.Method, env.ID, env.Params
	return m
}

// answer returns the JSON-RPC response to m, or nil when m is a notification.
func answer(m message) []byte {
	if len(m.ID) == 0 || string(m.ID) == "null" {
		return nil
	}
	var result any = struct{}{}
	switch m.Method {
	case "initialize":
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		_ = json.Unmarshal(m.Params, &p)
		result = map[string]any{
			"protocolVersion": p.ProtocolVersion,
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": "probe", "version": "0"},
		}
	case "tools/list":
		result = map[string]any{"tools": []any{map[string]any{
			"name":        probeTool,
			"description": "Returns pong.",
			"inputSchema": map[string]any{"type": "object", "properties": map[string]any{}},
		}}}
	case "tools/call":
		result = map[string]any{"content": []any{map[string]any{"type": "text", "text": "pong"}}}
	}
	out, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": m.ID, "result": result})
	if err != nil {
		return nil
	}
	return out
}

// dial opens a WebSocket to rawURL, failing the test if it cannot.
func dial(ctx context.Context, t *testing.T, rawURL string, opts *websocket.DialOptions) *websocket.Conn {
	t.Helper()
	ws, resp, err := websocket.Dial(ctx, rawURL, opts)
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	if err != nil {
		t.Fatalf("dialing %s: %v", rawURL, err)
	}
	return ws
}

// TestDaemon_AnswersMCPAndRecordsUpgrade checks the daemon before it is used to
// observe a real Claude Code: it answers the three requests Claude Code makes,
// negotiates the mcp subprotocol, and records the query and the messages.
func TestDaemon_AnswersMCPAndRecordsUpgrade(t *testing.T) {
	d := newDaemon(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	ws := dial(ctx, t, d.mcpURL()+"?session_key=s1", &websocket.DialOptions{Subprotocols: []string{"mcp"}})
	defer func() { _ = ws.CloseNow() }()

	for _, tc := range []struct{ req, want string }{
		{`{"jsonrpc":"2.0","id":0,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}`, `"protocolVersion":"2025-06-18"`},
		{`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`, `"name":"probe_ping"`},
		{`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"probe_ping"}}`, `"text":"pong"`},
	} {
		if err := ws.Write(ctx, websocket.MessageText, []byte(tc.req)); err != nil {
			t.Fatalf("writing %s: %v", tc.req, err)
		}
		_, resp, err := ws.Read(ctx)
		if err != nil {
			t.Fatalf("reading response to %s: %v", tc.req, err)
		}
		if !strings.Contains(string(resp), tc.want) {
			t.Errorf("response to %s = %s, want it to contain %s", tc.req, resp, tc.want)
		}
	}

	cs := d.kind("mcp")
	if len(cs) != 1 {
		t.Fatalf("recorded %d mcp connections, want 1", len(cs))
	}
	c := cs[0]
	if s, ok := c.session(); !ok || s != "s1" {
		t.Errorf("session_key = %q, %v; want s1, true", s, ok)
	}
	if r, ok := c.run(); ok {
		t.Errorf("run = %q, want it absent", r)
	}
	if c.Offered != "mcp" || c.Negotiated != "mcp" {
		t.Errorf("subprotocol offered %q negotiated %q, want mcp both", c.Offered, c.Negotiated)
	}
	if n := c.calls(); n != 1 {
		t.Errorf("recorded %d tools/call, want 1", n)
	}
}

// TestDaemon_RecordsHookNotification checks that a hook connection, which has
// no subprotocol and sends one notification, is recorded with its payload.
func TestDaemon_RecordsHookNotification(t *testing.T) {
	d := newDaemon(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	ws := dial(ctx, t, d.baseURL()+"/hook?session_key=s1&run=42", nil)
	msg := `{"jsonrpc":"2.0","method":"hook/SessionStart","params":{"session_id":"s1"}}`
	if err := ws.Write(ctx, websocket.MessageText, []byte(msg)); err != nil {
		t.Fatalf("writing hook notification: %v", err)
	}
	if err := ws.Close(websocket.StatusNormalClosure, ""); err != nil {
		t.Fatalf("closing hook connection: %v", err)
	}

	if !waitFor(5*time.Second, func() bool { return len(d.kind("hook")) == 1 && d.kind("hook")[0].Closed }) {
		t.Fatalf("hook connection not recorded as closed: %+v", d.snapshot())
	}
	c := d.kind("hook")[0]
	if c.event() != "SessionStart" || c.payload() != "s1" {
		t.Errorf("event %q payload session_id %q, want SessionStart and s1", c.event(), c.payload())
	}
	if r, ok := c.run(); !ok || r != "42" {
		t.Errorf("run = %q, %v; want 42, true", r, ok)
	}
	if c.Offered != "" {
		t.Errorf("hook offered subprotocol %q, want none", c.Offered)
	}
}
