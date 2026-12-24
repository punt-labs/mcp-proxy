package reconnect

import (
	"encoding/json"
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync"
)

// outstanding tracks only application request IDs, never bodies. The writer
// registers before Write because a reply can arrive before Write returns.
type outstanding struct {
	mu      sync.Mutex
	ids     map[string]json.RawMessage
	idBytes int
}

// Bound both the number of outstanding calls and the size of their IDs.
const (
	maxOutstanding = 4096
	maxIDBytes     = 4 << 20
)

// Normalize string escapes and decimal notation without rounding large IDs
// through float64 or expanding a potentially huge exponent.
func requestKey(id json.RawMessage) string {
	if len(id) != 0 && id[0] == '"' {
		var value string
		if json.Unmarshal(id, &value) == nil {
			return "s:" + value
		}
	}
	raw := string(id)
	if len(raw) == 0 || (raw[0] != '-' && (raw[0] < '0' || raw[0] > '9')) {
		return raw
	}
	number, negative := strings.CutPrefix(raw, "-")
	var exponent int64
	if i := strings.IndexAny(number, "eE"); i >= 0 {
		n, err := strconv.ParseInt(number[i+1:], 10, 32)
		if err != nil {
			return raw
		}
		exponent = n
		number = number[:i]
	}
	whole, fraction, _ := strings.Cut(number, ".")
	digits := strings.TrimLeft(whole+fraction, "0")
	if digits == "" {
		return "0"
	}
	coefficient := strings.TrimRight(digits, "0")
	exponent += int64(len(digits) - len(coefficient) - len(fraction))
	if negative {
		coefficient = "-" + coefficient
	}
	return coefficient + "e" + strconv.FormatInt(exponent, 10)
}

func (o *outstanding) add(id json.RawMessage) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	key := requestKey(id)
	delta := len(id) - len(o.ids[key])
	if len(o.ids) >= maxOutstanding || o.idBytes+delta > maxIDBytes {
		return false
	}
	if o.ids == nil {
		o.ids = make(map[string]json.RawMessage)
	}
	o.ids[key] = id
	o.idBytes += delta
	return true
}

func (o *outstanding) answered(id json.RawMessage) {
	o.mu.Lock()
	defer o.mu.Unlock()
	key := requestKey(id)
	o.idBytes -= len(o.ids[key])
	delete(o.ids, key)
}

// report runs after the reader has stopped. A policy close can leave several
// successfully written requests unanswered. None can safely be sent again.
func (o *outstanding) report(stdout io.Writer, key string) error {
	id, ok := o.ids[key]
	if !ok {
		return nil
	}
	delete(o.ids, key)
	o.idBytes -= len(id)
	if _, err := fmt.Fprintf(stdout, `{"jsonrpc":"2.0","id":%s,"error":{"code":-32000,"message":"mcp-proxy: delivery uncertain; request not retried"}}`+"\n", id); err != nil {
		return &stdoutError{err: err}
	}
	return nil
}
