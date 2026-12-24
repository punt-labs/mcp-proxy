package reconnect

import "encoding/json"

// handshake caches the MCP lifecycle frames so they can be replayed on reconnect.
// Daemons that open a fresh ServerSession per WebSocket connection require an
// initialize/notifications/initialized exchange before accepting tool calls.
type handshake struct {
	answeredID  json.RawMessage // initialize response already forwarded to the client
	confirmed   bool            // current connection received a successful initialize result
	initRequest []byte          // verbatim "initialize" request from client
	initID      json.RawMessage // the "id" field from the initialize request
	initialized []byte          // verbatim "notifications/initialized" notification
}

// sniff inspects a JSON-RPC line and caches it if it is part of the MCP handshake.
// It returns the request ID, or nil for a response or notification.
func (h *handshake) sniff(line []byte) json.RawMessage {
	var env struct {
		Method string          `json:"method"`
		ID     json.RawMessage `json:"id"`
	}
	if json.Unmarshal(line, &env) != nil {
		return nil
	}

	switch env.Method {
	case "initialize":
		if len(env.ID) == 0 || string(env.ID) == "null" {
			return nil // malformed — don't cache
		}
		cp := make([]byte, len(line))
		copy(cp, line)
		h.initRequest = cp
		h.initID = env.ID
	case "notifications/initialized":
		cp := make([]byte, len(line))
		copy(cp, line)
		h.initialized = cp
	}
	if env.Method == "" || string(env.ID) == "null" {
		return nil
	}
	return env.ID
}

// cached reports whether at least the initialize request has been cached.
func (h *handshake) cached() bool {
	return h.initRequest != nil
}
