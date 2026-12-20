// Package streamable bridges one stdio client to one stateful MCP HTTP session.
package streamable

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"unicode/utf8"
)

const maxMessage = 1 << 20

var errFrame = errors.New("invalid or oversized MCP message")

type message struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
	Result  json.RawMessage `json:"result"`
	Error   json.RawMessage `json:"error"`
}

// Distinguish numeric and string IDs, including escaped spellings of strings.
func key(id json.RawMessage) string {
	if len(id) == 0 {
		return ""
	}
	if id[0] == '"' {
		var s string
		if json.Unmarshal(id, &s) == nil {
			return ":" + s
		}
	} else if id[0] == '-' || (id[0] >= '0' && id[0] <= '9') {
		return string(id)
	}
	return ""
}

func parse(data []byte) (message, error) {
	var m message
	if len(data) > maxMessage || !utf8.Valid(data) || json.Unmarshal(data, &m) != nil || m.JSONRPC != "2.0" || (m.ID != nil && key(m.ID) == "") {
		return message{}, errFrame
	}
	if m.Method == "" {
		if m.ID == nil || (m.Result == nil) == (m.Error == nil) {
			return message{}, errFrame
		}
	} else if m.Result != nil || m.Error != nil {
		return message{}, errFrame
	}
	return m, nil
}

type emitFunc func([]byte) error

// readReply forwards intermediate SSE notifications and server requests. A
// matching response ends the POST even if the server keeps its stream open.
func readReply(resp *http.Response, id json.RawMessage, emit emitFunc) ([]byte, error) {
	media, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if err != nil {
		return nil, errFrame
	}
	switch media {
	case "application/json":
		if id == nil {
			return nil, errFrame
		}
		data, err := io.ReadAll(io.LimitReader(resp.Body, maxMessage+1))
		if err != nil {
			return nil, fmt.Errorf("reading MCP response: %w", err)
		}
		m, err := parse(data)
		if err != nil || m.Method != "" || key(m.ID) != key(id) {
			return nil, errFrame
		}
		return data, nil
	case "text/event-stream":
		return readEvents(resp.Body, id, emit)
	default:
		return nil, errFrame
	}
}

func readEvents(r io.Reader, id json.RawMessage, emit emitFunc) ([]byte, error) {
	lines := bufio.NewScanner(r)
	lines.Buffer(nil, maxMessage+10)
	var event []byte
	for lines.Scan() {
		line := lines.Bytes()
		if len(line) > 0 {
			if data, ok := bytes.CutPrefix(line, []byte("data:")); ok {
				data = bytes.TrimPrefix(data, []byte(" "))
				if len(event)+len(data) > maxMessage {
					return nil, errFrame
				}
				event = append(event, data...)
				event = append(event, '\n')
			}
			continue
		}
		if len(event) <= 1 {
			event = nil
			continue
		}
		data := event[:len(event)-1]
		event = nil
		m, err := parse(data)
		if err != nil {
			return nil, err
		}
		if m.Method == "" {
			if id == nil || key(m.ID) != key(id) {
				return nil, errFrame
			}
			return data, nil
		}
		if err := emit(data); err != nil {
			return nil, err
		}
	}
	if errors.Is(lines.Err(), bufio.ErrTooLong) {
		return nil, errFrame
	}
	return nil, io.ErrUnexpectedEOF
}

func writeLine(w io.Writer, data []byte) error {
	// parse has validated the JSON. Only raw CR/LF delimiters conflict with
	// stdio framing; preserve all other bytes, including escaped newlines.
	if bytes.ContainsAny(data, "\r\n") {
		line := make([]byte, 0, len(data)+1)
		for _, b := range data {
			if b != '\r' && b != '\n' {
				line = append(line, b)
			}
		}
		data = line
	}
	if _, err := w.Write(append(data, '\n')); err != nil {
		return fmt.Errorf("writing stdout: %w", err)
	}
	return nil
}
