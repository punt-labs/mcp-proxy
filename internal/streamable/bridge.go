package streamable

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
)

type frame struct {
	data []byte
	err  error
}

// Health negotiates a temporary session without borrowing a harness identity.
func (e Endpoint) Health(ctx context.Context) error {
	c, err := e.connect()
	if err != nil {
		return err
	}
	defer c.close()
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	data := []byte(`{"jsonrpc":"2.0","method":"initialize","id":1,"params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"mcp-proxy","version":"1"}}}`)
	m, err := parse(data)
	if err != nil {
		return err
	}
	if _, err := c.post(ctx, data, m, func([]byte) error { return nil }); err != nil {
		return err
	}
	if c.headers.Get(sessionHeader) == "" {
		return errors.New("MCP initialization rejected")
	}
	return nil
}

func scan(ctx context.Context, r io.Reader) <-chan frame {
	lines := make(chan frame)
	go func() {
		defer close(lines)
		s := bufio.NewScanner(r)
		s.Buffer(nil, maxMessage+2)
		for s.Scan() {
			select {
			case lines <- frame{data: []byte(s.Text())}:
			case <-ctx.Done():
				return
			}
		}
		if s.Err() != nil {
			select {
			case lines <- frame{err: errFrame}:
			case <-ctx.Done():
			}
		}
	}()
	return lines
}

func failure(id json.RawMessage) []byte {
	return fmt.Appendf(nil, `{"jsonrpc":"2.0","id":%s,"error":{"code":-32000,"message":"MCP transport failed; request not retried"}}`, id)
}

// Run serializes the handshake before starting the independent GET and POSTs.
func (e Endpoint) Run(ctx context.Context, in io.Reader, out io.Writer) error {
	c, err := e.connect()
	if err != nil {
		return err
	}
	defer c.close()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	lines := scan(ctx, in)
	emit := func(data []byte) error { return writeLine(out, data) }
	for _, method := range []string{"initialize", "notifications/initialized"} {
		select {
		case <-ctx.Done():
			return nil
		case line, ok := <-lines:
			if !ok {
				return nil
			}
			m, err := parse(line.data)
			if err != nil || m.Method != method || (m.ID != nil) != (method == "initialize") {
				return fmt.Errorf("expected MCP %s", method)
			}
			child, stop := context.WithTimeout(ctx, c.timeout)
			reply, err := c.post(child, line.data, m, emit)
			stop()
			if err != nil {
				if m.ID != nil {
					_ = emit(failure(m.ID))
				}
				return fmt.Errorf("MCP %s: %w", method, err)
			}
			if reply != nil {
				if err := emit(reply); err != nil {
					return err
				}
				if c.headers.Get(sessionHeader) == "" {
					return nil
				}
			}
		}
	}
	return c.serve(ctx, lines, emit)
}

type pending struct {
	id       json.RawMessage
	stop     context.CancelFunc
	canceled bool
}

type completion struct {
	*pending
	frame
}

// Only this loop accesses the pending map or writes stdout. Workers cannot
// block one another on the network, even while a tool streams progress.
func (c *client) serve(parent context.Context, lines <-chan frame, emit emitFunc) error {
	ctx, cancel := context.WithCancel(parent)
	var workers sync.WaitGroup
	defer func() { cancel(); workers.Wait() }()
	events := make(chan completion)
	send := func(event completion) error {
		select {
		case events <- event:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	stream := func(data []byte) error { return send(completion{frame: frame{data: data}}) }
	workers.Go(func() {
		if err := c.listen(ctx, stream); err != nil {
			_ = send(completion{frame: frame{err: err}})
		}
	})
	calls := make(map[string]*pending)
	const maxCalls, maxControls = 64, 8
	controls := 0
	for {
		// Replies and notifications can unblock outstanding calls. Reserve
		// separate capacity and pause stdin while those slots are full.
		input := lines
		if controls >= maxControls {
			input = nil
		}
		select {
		case <-ctx.Done():
			return nil
		case line, ok := <-input:
			if !ok {
				return nil
			}
			if line.err != nil {
				return line.err
			}
			m, err := parse(line.data)
			if err != nil {
				return err
			}
			if m.Method == "initialize" || m.Method == "notifications/initialized" {
				return errors.New("duplicate MCP handshake")
			}
			var id json.RawMessage
			if m.Method != "" {
				id = m.ID
			}
			if calls[key(id)] != nil {
				return errors.New("duplicate active MCP request ID")
			}
			if m.Method == "notifications/cancelled" {
				var params struct {
					ID json.RawMessage `json:"requestId"`
				}
				if json.Unmarshal(m.Params, &params) == nil {
					if call := calls[key(params.ID)]; call != nil {
						call.canceled = true
						call.stop()
					}
				}
			}
			if id != nil && len(calls) >= maxCalls {
				if err := emit(failure(id)); err != nil {
					return err
				}
				continue
			}
			child, stop := context.WithTimeout(ctx, c.timeout)
			call := &pending{id: id, stop: stop}
			if id != nil {
				calls[key(id)] = call
			} else {
				controls++
			}
			workers.Go(func() {
				defer stop()
				data, err := c.post(child, line.data, m, stream)
				_ = send(completion{call, frame{data, err}})
			})
		case event := <-events:
			if event.pending != nil {
				if event.id != nil {
					delete(calls, key(event.id))
				} else {
					controls--
				}
				if event.canceled && !errors.Is(event.err, errLost) {
					continue
				}
				if event.err != nil && event.id != nil && !errors.Is(event.err, errLost) {
					event.frame = frame{data: failure(event.id)}
				}
			}
			if event.err != nil {
				if event.pending != nil && event.id != nil && !event.canceled {
					_ = emit(failure(event.id))
				}
				for _, call := range calls {
					if !call.canceled {
						_ = emit(failure(call.id))
					}
				}
				return event.err
			}
			if event.data != nil {
				if err := emit(event.data); err != nil {
					return err
				}
			}
		}
	}
}
