package codexwire

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/stretchr/testify/require"
)

const h1TurnFixturePath = "/backend-api/codex/responses"
const h1TurnFixtureKey = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
const h1TurnFixtureChunk = "HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n2\r\nok\r\n"

func requireTurnPool(t *testing.T, p *H1Pool, all, idle, finishing int) {
	t.Helper()
	require.Eventually(t, func() bool {
		p.mu.Lock()
		defer p.mu.Unlock()
		return len(p.all) == all && p.idleCount == idle && p.finishing == finishing
	}, time.Second, time.Millisecond)
}

func TestH1TurnExclusiveScopeAndCredentialIsolation(t *testing.T) {
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)
		_, _ = io.WriteString(w, r.RemoteAddr)
	}))
	defer srv.Close()
	p := NewH1Pool(H1PoolOptions{})
	defer p.CloseAll()
	send := func(ctx context.Context, key, credential, hint string) (string, *http.Response, func()) {
		t.Helper()
		resp, done, err := p.DoTurn(ctx, http.MethodPost, srv.URL+h1TurnFixturePath, []HeaderKV{
			{Name: "authorization", Value: credential},
			{Name: "x-codex-turn-state", Value: hint},
		}, []byte("{}"), "", key, HTTP1Options{})
		require.NoError(t, err)
		data, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		return string(data), resp, done
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	a, first, complete := send(ctx, h1TurnFixtureKey, "synthetic-a", "first")
	complete()
	requireTurnPool(t, p, 1, 0, 0)
	b, next, _ := send(t.Context(), h1TurnFixtureKey, "synthetic-a", "next")
	require.NotEqual(t, a, b)
	require.NoError(t, next.Body.Close()) // no approval
	require.NoError(t, first.Body.Close())
	requireTurnPool(t, p, 1, 1, 0)
	c, again, confirmed := send(t.Context(), h1TurnFixtureKey, "synthetic-a", "rotated")
	require.Equal(t, a, c)
	cancel() // previous owner no longer has cancellation rights
	confirmed()
	require.NoError(t, again.Body.Close())
	d, other, _ := send(t.Context(), h1TurnFixtureKey, "synthetic-b", "rotated")
	require.NotEqual(t, a, d)
	require.NoError(t, other.Body.Close())
	e, otherTurn, _ := send(t.Context(), strings.Repeat("b", 64), "synthetic-a", "rotated")
	require.NotEqual(t, a, e)
	require.NoError(t, otherTurn.Body.Close())
	require.NotEqual(t, a, readH1PooledResponse(t, p, t.Context(), srv.URL+h1TurnFixturePath, h1TurnFixtureKey))
	require.Equal(t, int32(6), attempts.Load())
	requireTurnPool(t, p, 2, 2, 0)
}

type h1TurnPipe struct {
	net.Conn
	secondRead chan struct{}
	reads      atomic.Int32
}

func (c *h1TurnPipe) Read(b []byte) (int, error) {
	if c.reads.Add(1) == 2 {
		close(c.secondRead)
	}
	return c.Conn.Read(b)
}

// One write transfers the response head and the whole test body into the
// transport's buffered reader. A second read can only be the held tail.
func openH1TurnPipe(t *testing.T, p *H1Pool, ctx context.Context, response string) (*http.Response, func(), net.Conn, <-chan struct{}) {
	t.Helper()
	a, b := net.Pipe()
	t.Cleanup(func() { _ = a.Close(); _ = b.Close() })
	require.NoError(t, b.SetDeadline(time.Now().Add(3*time.Second)))
	observed := &h1TurnPipe{Conn: a, secondRead: make(chan struct{})}
	opts := HTTP1Options{BaseDialer: func(context.Context, string, string) (net.Conn, error) { return observed, nil }}
	sent := make(chan error, 1)
	go func() {
		req, err := http.ReadRequest(bufio.NewReader(b))
		if err == nil {
			_, err = io.Copy(io.Discard, req.Body)
			_ = req.Body.Close()
		}
		if err == nil {
			_, err = io.WriteString(b, response)
		}
		sent <- err
	}()
	resp, done, err := p.DoTurn(ctx, http.MethodPost, "http://127.0.0.1"+h1TurnFixturePath, nil, []byte("{}"), "", h1TurnFixtureKey, opts)
	require.NoError(t, err)
	require.NoError(t, <-sent)
	return resp, done, b, observed.secondRead
}

func TestH1TurnOnlySuccessfulCompleteResponseMayReturn(t *testing.T) {
	const ok = "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n"
	for _, tc := range []struct{ name, wire string }{
		{"no-signal", ok + "\r\nok"},
		{"late-signal", ok + "\r\nok"},
		{"canceled-after-eof", ok + "\r\nok"},
		{"401", "HTTP/1.1 401 Unauthorized\r\nContent-Length: 2\r\n\r\nno"},
		{"remaining-body", "HTTP/1.1 200 OK\r\nContent-Length: 5\r\n\r\nok..."},
		{"read-past-completion", "HTTP/1.1 200 OK\r\nContent-Length: 5\r\n\r\nok..."},
		{"buffered-surplus", ok + "\r\nokHTTP/1.1 200 OK\r\n"},
		{"upgrade", ok + "Connection: Upgrade\r\n\r\nok"},
		{"close", ok + "Connection: close\r\n\r\nok"},
		{"compressed", ok + "Content-Encoding: gzip\r\n\r\nok"},
		{"empty", "HTTP/1.1 200 OK\r\nContent-Length: 0\r\n\r\n"},
		{"trailer", h1TurnFixtureChunk + "0\r\nX-Synthetic: yes\r\n\r\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := NewH1Pool(H1PoolOptions{})
			defer p.CloseAll()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			r, done, _, _ := openH1TurnPipe(t, p, ctx, tc.wire)
			_, err := io.ReadAll(io.LimitReader(r.Body, 2))
			require.NoError(t, err)
			if tc.name != "no-signal" && tc.name != "late-signal" {
				done()
			}
			if tc.name == "canceled-after-eof" {
				cancel()
			}
			if tc.name == "read-past-completion" || tc.name == "trailer" {
				_, err = io.ReadAll(r.Body)
				require.NoError(t, err)
			}
			require.NoError(t, r.Body.Close())
			if tc.name == "late-signal" {
				done()
			}
			require.NoError(t, r.Body.Close())
			requireTurnPool(t, p, 0, 0, 0)
		})
	}
}

func TestH1TurnAsyncTerminatorRequiresEmptyEOF(t *testing.T) {
	for _, tc := range []struct {
		name, tail string
		idle       int
	}{
		{"ok", "0\r\n\r\n", 1},
		{"payload", "1\r\nx\r\n0\r\n\r\n", 0},
		{"trailer", "0\r\nX-Synthetic: value\r\n\r\n", 0},
		{"surplus", "0\r\n\r\nHTTP/1.1 200 OK\r\n", 0},
		{"malformed", "z\r\n", 0},
		{"timeout", "", 0},
		{"saturated", "", 0},
		{"closed-during-check", "", 0},
		{"canceled-before-close", "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := NewH1Pool(H1PoolOptions{})
			defer p.CloseAll()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			r, done, server, _ := openH1TurnPipe(t, p, ctx, h1TurnFixtureChunk)
			n, err := io.ReadFull(r.Body, make([]byte, 2))
			require.NoError(t, err)
			require.Equal(t, 2, n)
			done()
			if tc.name == "canceled-before-close" {
				cancel()
			}
			if tc.name == "saturated" {
				p.mu.Lock()
				p.finishing = p.opts.MaxIdleConns
				p.mu.Unlock()
			}
			// Withhold any terminator until Close returns. A synchronous
			// drain would time out and prevent the positive case from passing.
			require.NoError(t, r.Body.Close())
			cancel()
			if tc.name == "saturated" {
				p.mu.Lock()
				remaining, workers := len(p.all), p.finishing
				p.finishing = 0
				p.mu.Unlock()
				require.Zero(t, remaining)
				require.Equal(t, p.opts.MaxIdleConns, workers)
			}
			if tc.name == "closed-during-check" {
				p.CloseAll()
			}
			if tc.tail != "" {
				_, err = io.WriteString(server, tc.tail)
				require.NoError(t, err)
			}
			_, err = r.Body.Read(make([]byte, 1))
			require.ErrorIs(t, err, http.ErrBodyReadAfterClose)
			requireTurnPool(t, p, tc.idle, tc.idle, 0)
			require.Empty(t, r.Trailer)
		})
	}
}

func TestH1TurnConcurrentCloseInterruptsBusyRead(t *testing.T) {
	p := NewH1Pool(H1PoolOptions{})
	defer p.CloseAll()
	r, done, _, readStarted := openH1TurnPipe(t, p, t.Context(), h1TurnFixtureChunk)
	read := make(chan error, 1)
	go func() { _, err := io.ReadAll(r.Body); read <- err }()
	select {
	case <-readStarted:
	case <-time.After(time.Second):
		t.Fatal("not reading the tail")
	}
	done()
	closed := make(chan error, 2)
	for range 2 {
		go func() { closed <- r.Body.Close() }()
	}
	for range 2 {
		select {
		case err := <-closed:
			require.NoError(t, err)
		case <-time.After(time.Second):
			t.Fatal("close waited on a blocked read")
		}
	}
	require.True(t, IsTurnDeliveryUncertain(<-read))
	requireTurnPool(t, p, 0, 0, 0)
}

func TestH1TurnPartitionSeparatesConnectionSettings(t *testing.T) {
	digest := func(host, proxy, root string) string {
		t.Helper()
		u, err := url.Parse("https://" + host + h1TurnFixturePath)
		require.NoError(t, err)
		scope, err := h1TurnPartition(h1TurnFixtureKey, http.MethodPost, u, []HeaderKV{{Name: "session-id", Value: "synthetic-session"}}, proxy, HTTP1Options{
			TLSProfile: &tlsfingerprint.Profile{Name: "test", RootCAID: root},
		})
		require.NoError(t, err)
		return scope
	}
	scope := digest("chatgpt.com", "synthetic-proxy", "root-a")
	require.NotContains(t, scope, "synthetic")
	require.NotContains(t, scope, h1TurnFixtureKey)
	require.NotContains(t, scope, "|")
	require.NotEqual(t, scope, digest("chatgpt.com:443", "synthetic-proxy", "root-a"))
	require.NotEqual(t, scope, digest("chatgpt.com", "other", "root-a"))
	require.NotEqual(t, scope, digest("chatgpt.com", "synthetic-proxy", "root-b"))
}

func TestH1TurnRejectedBeforeDial(t *testing.T) {
	p := NewH1Pool(H1PoolOptions{})
	defer p.CloseAll()
	opts := HTTP1Options{BaseDialer: func(context.Context, string, string) (net.Conn, error) {
		t.Fatal("unexpected dial")
		return nil, io.ErrClosedPipe
	}}
	for _, tc := range []struct {
		method, key, path string
		h                 []HeaderKV
	}{
		{"GET", h1TurnFixtureKey, h1TurnFixturePath, nil},
		{"POST", "", h1TurnFixturePath, nil},
		{"POST", strings.Repeat("z", 64), h1TurnFixturePath, nil},
		{"POST", h1TurnFixtureKey, h1TurnFixturePath + "/compact", nil},
		{"POST", h1TurnFixtureKey, h1TurnFixturePath + "?opaque", nil},
		{"POST", h1TurnFixtureKey, h1TurnFixturePath, []HeaderKV{{Name: "Transfer-Encoding", Value: "chunked"}}},
	} {
		r, done, err := p.DoTurn(t.Context(), tc.method, "http://127.0.0.1"+tc.path, tc.h, nil, "", tc.key, opts)
		require.Error(t, err)
		require.Nil(t, r)
		require.Nil(t, done)
		require.False(t, IsTurnDeliveryUncertain(err))
	}
}

type h1TurnFaultConn struct {
	net.Conn
	writes int
}

func (c *h1TurnFaultConn) Write(buf []byte) (int, error) { c.writes++; return len(buf) / 2, nil }

func TestH1TurnNeverReplayUncertainWrites(t *testing.T) {
	for _, mode := range []string{"short-write", "remote-close", "truncated", "reused-close", "dial-failure"} {
		t.Run(mode, func(t *testing.T) {
			p := NewH1Pool(H1PoolOptions{})
			defer p.CloseAll()
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				n := calls.Add(1)
				_, _ = io.Copy(io.Discard, r.Body)
				if mode == "reused-close" && n == 1 {
					_, _ = io.WriteString(w, "complete")
					return
				}
				nc, _, _ := w.(http.Hijacker).Hijack()
				if mode == "truncated" {
					_, _ = io.WriteString(nc, "HTTP/1.1 200 OK\r\nContent-Length: 3\r\n\r\nok")
				}
				_ = nc.Close()
			}))
			defer srv.Close()
			a, b := net.Pipe()
			defer a.Close()
			defer b.Close()
			fault := &h1TurnFaultConn{Conn: a}
			dials := 0
			opts := HTTP1Options{BaseDialer: func(ctx context.Context, network, addr string) (net.Conn, error) {
				dials++
				switch mode {
				case "dial-failure":
					return nil, io.ErrClosedPipe
				case "short-write":
					return fault, nil
				}
				return (&net.Dialer{}).DialContext(ctx, network, addr)
			}}
			send := func() (*http.Response, func(), error) {
				return p.DoTurn(t.Context(), http.MethodPost, srv.URL+h1TurnFixturePath, nil, []byte("{}"), "", h1TurnFixtureKey, opts)
			}
			if mode == "reused-close" {
				r, done, err := send()
				require.NoError(t, err)
				_, err = io.ReadAll(r.Body)
				require.NoError(t, err)
				done()
				require.NoError(t, r.Body.Close())
			}
			r, done, err := send()
			if mode == "truncated" {
				require.NoError(t, err)
				_, err = io.ReadAll(r.Body)
				require.ErrorIs(t, err, io.ErrUnexpectedEOF)
				done()
				require.NoError(t, r.Body.Close())
			} else {
				require.Nil(t, r)
				require.Nil(t, done)
			}
			require.Error(t, err)
			require.Equal(t, mode != "dial-failure", IsTurnDeliveryUncertain(fmt.Errorf("attempt: %w", err)))
			require.Equal(t, 1, dials)
			if mode == "short-write" {
				require.ErrorIs(t, err, io.ErrShortWrite)
				require.Equal(t, 1, fault.writes)
			}
			require.Equal(t, map[string]int32{"reused-close": 2, "remote-close": 1, "truncated": 1}[mode], calls.Load())
			requireTurnPool(t, p, 0, 0, 0)
		})
	}
}
