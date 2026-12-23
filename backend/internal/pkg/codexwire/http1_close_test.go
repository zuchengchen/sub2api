package codexwire

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

type http1CloseProbe struct {
	net.Conn
	count  atomic.Int32
	closed chan struct{}
	err    error
}

func (c *http1CloseProbe) Close() error {
	if c.count.Add(1) != 1 {
		return net.ErrClosed
	}
	defer close(c.closed)
	if err := c.Conn.Close(); err != nil {
		return err
	}
	return c.err
}

func TestHTTP1SocketCloseOwnership(t *testing.T) {
	for _, tc := range []struct {
		name        string
		cancelFirst bool
		closeErr    error
	}{
		{"cancel after EOF", true, nil},
		{"cancel retains first error", true, errors.New("first close failed")},
		{"body before cancel", false, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, server := net.Pipe()
			defer client.Close()
			defer server.Close()
			conn := &http1CloseProbe{Conn: client, closed: make(chan struct{}), err: tc.closeErr}
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			sent := make(chan error, 1)
			go func() {
				_, err := http.ReadRequest(bufio.NewReader(server))
				if err == nil {
					_, err = io.WriteString(server, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok")
				}
				sent <- err
			}()
			resp, err := writeHTTP1Request(ctx, conn, "GET", "/", "example.test", nil, nil, 0)
			require.NoError(t, err)
			got, err := io.ReadAll(resp.Body)
			require.NoError(t, err)
			require.Equal(t, "ok", string(got))
			require.NoError(t, <-sent)
			if tc.cancelFirst {
				// Force the same order as repository.cancelOnCloseBody when
				// the cancellation callback runs before the explicit close.
				cancel()
				select {
				case <-conn.closed:
				case <-time.After(time.Second):
					t.Fatal("cancellation did not close the socket")
				}
			}
			require.ErrorIs(t, resp.Body.Close(), tc.closeErr)
			cancel()
			require.ErrorIs(t, resp.Body.Close(), tc.closeErr)
			require.Equal(t, int32(1), conn.count.Load())
		})
	}
}

func TestHTTP1SocketCloseOnCanceledHeaderWait(t *testing.T) {
	client, server := net.Pipe()
	defer client.Close()
	defer server.Close()
	conn := &http1CloseProbe{Conn: client, closed: make(chan struct{})}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	read := make(chan error, 1)
	go func() {
		_, err := http.ReadRequest(bufio.NewReader(server))
		read <- err
		cancel()
	}()
	_, err := writeHTTP1Request(ctx, conn, "GET", "/", "example.test", nil, nil, 0)
	require.NoError(t, <-read)
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, int32(1), conn.count.Load())
}

func TestHTTP1SocketCloseInterruptsStreamingRead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client, server := net.Pipe()
		defer client.Close()
		defer server.Close()
		conn := &http1CloseProbe{Conn: client, closed: make(chan struct{})}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go func() {
			if _, err := http.ReadRequest(bufio.NewReader(server)); err != nil {
				t.Error(err)
				_ = server.Close()
				return
			}
			_, err := io.WriteString(server, "HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\nTransfer-Encoding: chunked\r\n\r\n")
			if err != nil {
				t.Error(err)
			}
		}()
		resp, err := writeHTTP1Request(ctx, conn, "GET", "/", "example.test", nil, nil, 0)
		require.NoError(t, err)
		read := make(chan error, 1)
		go func() {
			_, err := resp.Body.Read(make([]byte, 1))
			read <- err
		}()
		synctest.Wait()
		require.Empty(t, read)
		cancel()
		synctest.Wait()
		require.Len(t, read, 1, "cancellation must interrupt a blocked read before Body.Close")
		require.Error(t, <-read)
		require.NoError(t, resp.Body.Close())
		require.Equal(t, int32(1), conn.count.Load())
	})
}
