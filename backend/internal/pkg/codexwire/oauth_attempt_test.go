package codexwire

import (
	"context"
	"errors"
	"io"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/net/http2"
)

type oauthFailedWrite struct {
	net.Conn
	flag   *atomic.Bool
	writes atomic.Int32
}

func (c *oauthFailedWrite) Write([]byte) (int, error) {
	if !c.flag.Load() {
		return 0, errors.New("OAuth write began without marker")
	}
	c.writes.Add(1)
	return 1, io.ErrShortWrite
}

func TestCodexOAuthH1AttemptBoundary(t *testing.T) {
	for _, mode := range []string{"direct", "pool"} {
		t.Run(mode, func(t *testing.T) {
			var flag atomic.Bool
			ctx := WithOAuthAttempt(t.Context(), &flag)
			client, server := net.Pipe()
			defer server.Close()
			conn := &oauthFailedWrite{Conn: client, flag: &flag}
			opts := HTTP1Options{BaseDialer: func(context.Context, string, string) (net.Conn, error) {
				require.False(t, flag.Load())
				return conn, nil
			}}
			var err error
			if mode == "pool" {
				pool := NewH1Pool(H1PoolOptions{})
				defer pool.CloseAll()
				_, err = pool.Do(ctx, "POST", "http://example.invalid/oauth/token", nil, []byte("once"), "", "oauth", opts)
			} else {
				_, err = DoHTTP1(ctx, "POST", "http://example.invalid/oauth/token", nil, []byte("once"), "", opts)
			}
			require.ErrorIs(t, err, io.ErrShortWrite)
			require.True(t, flag.Load())
			require.Equal(t, int32(1), conn.writes.Load())
		})
	}
}

func TestCodexOAuthH2AttemptBoundary(t *testing.T) {
	client, server := net.Pipe()
	defer server.Close()
	c := newH2ConnForTest(client)
	defer c.Close()
	var flag atomic.Bool
	ctx, cancel := context.WithTimeout(WithOAuthAttempt(t.Context(), &flag), 3*time.Second)
	defer cancel()
	// The first stream fails admission, without authorizing a write.
	c.peer.maxConcurrentSet = true
	_, err := c.RoundTrip(ctx, "POST", "https", "example.invalid", "/oauth/token", nil, []byte("once"))
	require.ErrorIs(t, err, errH2StreamsFull)
	require.False(t, flag.Load())
	c.peer.maxConcurrentSet = false
	var headers, data, redials atomic.Int32
	c.framer = http2.NewFramer(h2ResponseWriteFunc(func(frame []byte) (int, error) {
		if !flag.Load() {
			return 0, errors.New("unmarked token write")
		}
		switch http2.FrameType(frame[3]) {
		case http2.FrameHeaders:
			headers.Add(1)
		case http2.FrameData:
			data.Add(1)
			c.mu.Lock()
			c.goaway = true
			for _, st := range c.streams {
				c.failStreamLocked(st, errH2GoAway)
			}
			c.mu.Unlock()
		}
		return len(frame), nil
	}), nil)
	pool := NewH2Pool(H2Options{BaseDialer: func(context.Context, string, string) (net.Conn, error) {
		redials.Add(1)
		return nil, errors.New("unexpected second attempt")
	}})
	pool.conns["owner||example.invalid"] = c
	_, err = pool.Do(ctx, "POST", "https://example.invalid/oauth/token", nil, []byte("once"), "", "owner", nil)
	require.ErrorIs(t, err, errH2GoAway)
	require.True(t, flag.Load())
	require.Equal(t, int32(1), headers.Load())
	require.Equal(t, int32(1), data.Load())
	require.Zero(t, redials.Load())
}
