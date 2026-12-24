package reconnect

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/coder/websocket"
	"github.com/punt-labs/mcp-proxy/internal/transport"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRun_NoProbeOfUnverifiedPeer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
		defer cancel()
		stdin, writer := io.Pipe()
		defer writer.Close()
		dials := 0
		err := Run(ctx, stdin, io.Discard, func(context.Context) (Conn, error) {
			dials++
			return nil, transport.ErrPeerMismatch
		}, discardLogger())
		require.ErrorIs(t, err, context.DeadlineExceeded)
		assert.Equal(t, 1, dials)
	})
}

func TestRun_RotatedDenialsDoNotCompoundProbeDelay(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 16*time.Second)
		defer cancel()
		stdin, writer := io.Pipe()
		defer writer.Close()
		start := time.Now()
		var attempts []int64
		dial := func(context.Context) (Conn, error) {
			attempts = append(attempts, time.Since(start).Milliseconds())
			return nil, &transport.AuthorizationError{Err: errors.New("denied")}
		}
		cfg := Config{OnDenied: func() DialFunc {
			return func(ctx context.Context) (Conn, error) {
				if len(attempts) < 3 {
					return dial(ctx)
				}
				return nil, errors.New("unchanged")
			}
		}}
		err := RunWithConfig(ctx, stdin, io.Discard, dial, cfg, discardLogger())
		require.ErrorIs(t, err, context.DeadlineExceeded)
		assert.Equal(t, []int64{0, 250, 750, 5750, 15750}, attempts)
	})
}

func TestRun_RetryAfterBlocksEarlyRotation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 131*time.Second)
		defer cancel()
		stdin, writer := io.Pipe()
		defer writer.Close()
		start := time.Now()
		var attempts []time.Duration
		dial := func(context.Context) (Conn, error) {
			attempts = append(attempts, time.Since(start))
			denied := &transport.AuthorizationError{Err: errors.New("denied")}
			return nil, transport.WithRetryAfter(denied, time.Now().UTC().Add(65*time.Second).Format(http.TimeFormat))
		}
		err := RunWithConfig(ctx, stdin, io.Discard, dial, Config{OnDenied: func() DialFunc { return dial }}, discardLogger())
		require.ErrorIs(t, err, context.DeadlineExceeded)
		assert.Equal(t, []time.Duration{0, 65 * time.Second, 130 * time.Second}, attempts)
	})
}

type refusedProbe struct{ *feedConn }

func (c *refusedProbe) Ping(ctx context.Context) error {
	<-ctx.Done()
	return ctx.Err()
}

func (c *refusedProbe) Read(ctx context.Context) (websocket.MessageType, []byte, error) {
	select {
	case <-c.fail:
		return 0, nil, websocket.CloseError{Code: websocket.StatusPolicyViolation}
	case <-ctx.Done():
		return 0, nil, ctx.Err()
	}
}

func TestRun_PolicyProbeNeverUsesQueuedCall(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		refused := &refusedProbe{newFeedConn()}
		restored := newFeedConn()
		dials := 0
		o := startOutage(t, time.Minute, func(context.Context) (Conn, error) {
			dials++
			switch dials {
			case 1:
				return nil, &transport.AuthorizationError{Err: errors.New("denied")}
			case 2:
				return refused, nil
			default:
				return restored, nil
			}
		})
		const call = `{"id":2,"method":"tools/call"}`
		o.send(t, call)
		time.Sleep(5 * time.Second)
		synctest.Wait()
		assert.Empty(t, refused.messages())
		close(refused.fail)
		time.Sleep(10 * time.Second)
		synctest.Wait()
		assert.Empty(t, refused.messages())
		assert.Equal(t, []string{call}, restored.messages())
		require.NoError(t, o.stdin.Close())
		require.NoError(t, <-o.done)
	})
}

func TestRun_SlowAuthorizationProbesUntilCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 196*time.Second)
		defer cancel()
		stdin, writer := io.Pipe()
		defer writer.Close()
		var diagnostics bytes.Buffer
		var probes []int64
		start := time.Now()
		err := RunWithConfig(ctx, stdin, io.Discard, func(context.Context) (Conn, error) {
			probes = append(probes, time.Since(start).Milliseconds())
			return nil, &transport.AuthorizationError{Err: errors.New("private-marker")}
		}, Config{Stderr: &diagnostics}, discardLogger())
		require.ErrorIs(t, err, context.DeadlineExceeded)
		assert.Equal(t, []int64{0, 5000, 15000, 35000, 75000, 135000, 195000}, probes)
		assert.Equal(t, 1, bytes.Count(diagnostics.Bytes(), []byte("action required")))
	})
}

func TestRun_DenialChecksEligibilityUntilCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		stdin, writer := io.Pipe()
		defer writer.Close()
		var diagnostics bytes.Buffer
		var checks []int64
		var dials int
		start := time.Now()
		cfg := Config{Stderr: &diagnostics, OnDenied: func() DialFunc {
			return func(context.Context) (Conn, error) {
				checks = append(checks, time.Since(start).Milliseconds())
				if len(checks) == 8 {
					cancel()
				}
				return nil, errors.New("unchanged credential")
			}
		}}
		err := RunWithConfig(ctx, stdin, io.Discard, func(context.Context) (Conn, error) {
			dials++
			return nil, &transport.AuthorizationError{Err: errors.New("private-marker")}
		}, cfg, discardLogger())
		require.ErrorIs(t, err, context.Canceled)
		assert.Equal(t, 3, dials)
		// The full probes at 5s and 15s also resolve current credentials.
		assert.Equal(t, []int64{250, 750, 1750, 3750, 10000, 20000, 25000, 30000}, checks)
		assert.Equal(t, 1, bytes.Count(diagnostics.Bytes(), []byte("action required")))
		assert.NotContains(t, diagnostics.String(), "private-marker")
	})
}

func TestRun_DropsAndDialFailuresShareBackoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		stdin, writer := io.Pipe()
		defer writer.Close()
		var times []int64
		start := time.Now()
		dial := func(context.Context) (Conn, error) {
			times = append(times, time.Since(start).Milliseconds())
			if len(times) == 9 {
				cancel()
			}
			if len(times)%2 == 0 {
				return nil, errDialDown
			}
			c := newFeedConn()
			close(c.fail)
			return c, nil
		}
		err := RunWithConfig(ctx, stdin, io.Discard, dial, Config{}, discardLogger())
		require.ErrorIs(t, err, context.Canceled)
		assert.Equal(t, []int64{0, 250, 750, 1750, 3750, 7750, 12750, 17750, 22750}, times)
	})
}

func TestRun_ResetOnlyAfterInitializeResult(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		stdin, writer := io.Pipe()
		defer writer.Close()
		var times []int64
		start := time.Now()
		var c *feedConn
		dial := func(context.Context) (Conn, error) {
			times = append(times, time.Since(start).Milliseconds())
			c = newFeedConn()
			return c, nil
		}
		done := make(chan error, 1)
		var stdout bytes.Buffer
		go func() { done <- Run(ctx, stdin, &stdout, dial, discardLogger()) }()
		_, err := io.WriteString(writer, `{"jsonrpc":"2.0","method":"initialize","id":1}`+"\n")
		require.NoError(t, err)
		synctest.Wait()
		for _, step := range []struct {
			response string
			wait     time.Duration
			drop     bool
		}{
			{"", 250 * time.Millisecond, true},
			{`{"id":1,"error":{"code":-32603}}`, 500 * time.Millisecond, false},
			{`{"id":2,"result":{}}`, time.Second, true},
			{`{"id":1,"result":{}}`, 250 * time.Millisecond, true},
		} {
			if step.response != "" {
				c.in <- []byte(step.response)
				synctest.Wait()
			}
			if step.drop {
				close(c.fail)
			}
			time.Sleep(step.wait)
			synctest.Wait()
			require.Equal(t, time.Since(start).Milliseconds(), times[len(times)-1])
		}
		cancel()
		require.ErrorIs(t, <-done, context.Canceled)
		assert.Equal(t, []int64{0, 250, 750, 1750, 2000}, times)
		assert.Equal(t, "{\"id\":2,\"result\":{}}\n{\"id\":1,\"result\":{}}\n", stdout.String())
	})
}

func TestRun_ReplayTimeoutPreservesRequestDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		conns := make(chan *feedConn, 4)
		dial := func(context.Context) (Conn, error) {
			c := newFeedConn()
			conns <- c
			return c, nil
		}
		o := startOutage(t, time.Second, dial)
		const init = `{"id":1,"method":"initialize"}`
		o.send(t, init)
		synctest.Wait()
		require.Len(t, conns, 1)
		close((<-conns).fail)
		synctest.Wait()
		o.send(t, `{"id":2,"method":"tools/call"}`)
		time.Sleep(time.Second)
		synctest.Wait()
		require.Len(t, conns, 1)
		assert.Equal(t, []string{init}, (<-conns).messages())
		assert.Contains(t, o.stdout.String(), `"id":2,"error":{"code":-32000,"message":"mcp-proxy: daemon unreachable for 1s"}`)
		time.Sleep(750 * time.Millisecond)
		synctest.Wait()
		require.Len(t, conns, 1)
		assert.Equal(t, []string{init}, (<-conns).messages())
		require.NoError(t, o.stdin.Close())
		require.NoError(t, <-o.done)
	})
}
