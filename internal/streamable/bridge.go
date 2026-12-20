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
	if _, err := c.post(ctx, data, m, c.initialEvents(ctx, nil, nil)); err != nil {
		return err
	}
	if c.headers.Get(versionHeader) == "" {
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

// Before negotiation, ping is the only server request allowed. Handle one
// at a time under the original initialize deadline. Health has no stdio peer.
func (c *client) initialEvents(ctx context.Context, lines <-chan frame, emit emitFunc) emitFunc {
	return func(data []byte) error {
		m, err := parse(data)
		if err != nil || (m.ID != nil && m.Method != "ping") {
			return errFrame
		}
		if lines == nil {
			if m.ID == nil {
				return nil
			}
			return c.acknowledge(ctx, fmt.Appendf(nil, `{"jsonrpc":"2.0","id":%s,"result":{}}`, m.ID))
		}
		if err := emit(data); err != nil || m.ID == nil {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case line, ok := <-lines:
			if !ok {
				return io.ErrUnexpectedEOF
			}
			reply, err := parse(line.data)
			if err != nil || reply.Method != "" || key(reply.ID) != key(m.ID) {
				return errors.New("expected matching initialization ping response")
			}
			return c.acknowledge(ctx, line.data)
		}
	}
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
			reply, err := c.post(child, line.data, m, c.initialEvents(child, lines, emit))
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
				if c.headers.Get(versionHeader) == "" {
					return errors.New("MCP initialization rejected")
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

// A notification has no response ID. Failures must reach the bridge, but
// successful HTTP 202 acknowledgements need no entry in the pending map.
func (c *client) controlQueue(ctx context.Context, workers *sync.WaitGroup, events chan<- completion, slots, capacity int) chan<- []byte {
	queue := make(chan []byte, capacity)
	for range slots {
		workers.Go(func() {
			for {
				select {
				case <-ctx.Done():
					return
				case data := <-queue:
					child, stop := context.WithTimeout(ctx, c.timeout)
					err := c.acknowledge(child, data)
					stop()
					if err != nil {
						select {
						case events <- completion{frame: frame{err: err}}:
						case <-ctx.Done():
						}
						return
					}
				}
			}
		})
	}
	return queue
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
	const maxCalls = 64
	notices := c.controlQueue(ctx, &workers, events, 8, 64)
	cancellations := c.controlQueue(ctx, &workers, events, 4, 8)
	replies := c.controlQueue(ctx, &workers, events, 4, 8)
	var destination chan<- []byte
	var waiting []byte
	for {
		// Continue consuming stdin while ordinary POSTs are blocked. Only a
		// full queue applies backpressure; keep draining worker events then.
		input := lines
		if destination != nil {
			input = nil
		}
		select {
		case <-ctx.Done():
			return nil
		case destination <- waiting:
			destination, waiting = nil, nil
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
			if m.Method == "" {
				destination, waiting = replies, line.data
				continue
			}
			if m.ID == nil && m.Method == "notifications/cancelled" {
				var params struct {
					ID json.RawMessage `json:"requestId"`
				}
				if json.Unmarshal(m.Params, &params) == nil {
					if call := calls[key(params.ID)]; call != nil {
						call.canceled = true
						call.stop()
					}
				}
				destination, waiting = cancellations, line.data
				continue
			}
			id := m.ID
			if id == nil {
				destination, waiting = notices, line.data
				continue
			}
			if calls[key(id)] != nil {
				return errors.New("duplicate active MCP request ID")
			}
			if len(calls) >= maxCalls {
				if err := emit(failure(id)); err != nil {
					return err
				}
				continue
			}
			child, stop := context.WithTimeout(ctx, c.timeout)
			call := &pending{id: id, stop: stop}
			calls[key(id)] = call
			workers.Go(func() {
				defer stop()
				data, err := c.post(child, line.data, m, stream)
				_ = send(completion{call, frame{data, err}})
			})
		case event := <-events:
			if event.pending != nil {
				delete(calls, key(event.id))
				if event.canceled && !errors.Is(event.err, errLost) {
					continue
				}
				if event.err != nil && !errors.Is(event.err, errLost) {
					event.frame = frame{data: failure(event.id)}
				}
			}
			if event.err != nil {
				if event.pending != nil && !event.canceled {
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
