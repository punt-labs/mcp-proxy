package reconnect

import (
	"bytes"
	"context"
	"io"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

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
