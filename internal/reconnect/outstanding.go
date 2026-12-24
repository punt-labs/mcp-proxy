package reconnect

import (
	"encoding/json"
	"fmt"
	"io"
	"sync"
)

// outstanding tracks only application request IDs, never bodies. The writer
// registers before Write because a reply can arrive before Write returns.
type outstanding struct {
	mu  sync.Mutex
	ids map[string]json.RawMessage
}

// Equivalent JSON string escapes denote the same ID. Keep numbers verbatim
// so large integers never pass through a float.
func requestKey(id json.RawMessage) string {
	if len(id) != 0 && id[0] == '"' {
		var value string
		if json.Unmarshal(id, &value) == nil {
			return "s:" + value
		}
	}
	return string(id)
}

func (o *outstanding) add(id json.RawMessage) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.ids == nil {
		o.ids = make(map[string]json.RawMessage)
	}
	o.ids[requestKey(id)] = id
}

func (o *outstanding) answered(id json.RawMessage) {
	o.mu.Lock()
	defer o.mu.Unlock()
	delete(o.ids, requestKey(id))
}

// report runs after the reader has stopped. A policy close can leave several
// successfully written requests unanswered. None can safely be sent again.
func (o *outstanding) report(stdout io.Writer, key string) error {
	id, ok := o.ids[key]
	if !ok {
		return nil
	}
	delete(o.ids, key)
	if _, err := fmt.Fprintf(stdout, `{"jsonrpc":"2.0","id":%s,"error":{"code":-32000,"message":"mcp-proxy: delivery uncertain; request not retried"}}`+"\n", id); err != nil {
		return &stdoutError{err: err}
	}
	return nil
}
