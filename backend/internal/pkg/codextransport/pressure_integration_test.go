//go:build rustintegration && linux

package codextransport

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// These tests use only dedicated streams. Wait for the Rust driver to
// disappear too, since dropping the active ticket can precede socket release.
func rustPressureIdle(t *testing.T, before Status) Status {
	t.Helper()
	expectRustActive(t, 0, 0)
	require.True(t, before.Healthy)
	require.NotNil(t, before.FDCount)
	var after Status
	var minFD *uint64
	var probes, healthy int
	deadline := time.After(rustTestDeadline)
	for {
		after = Snapshot(t.Context())
		probes++
		if after.Healthy {
			healthy++
			if after.FDCount != nil && (minFD == nil || *after.FDCount < *minFD) {
				minFD = after.FDCount
			}
		}
		if after.Healthy && after.FDCount != nil && *after.FDCount <= *before.FDCount &&
			after.ActiveHTTP != nil && *after.ActiveHTTP == 0 && after.ActiveWS != nil && *after.ActiveWS == 0 &&
			after.Queued != nil && *after.Queued == 0 {
			break
		}
		select {
		case <-deadline:
			value := func(v *uint64) any {
				if v == nil {
					return "unknown"
				}
				return *v
			}
			t.Fatalf("worker did not release its sockets: healthy probes %d/%d, last healthy=%t, FD baseline=%d min=%v last=%v, active HTTP=%v WS=%v queued=%v",
				healthy, probes, after.Healthy, *before.FDCount, value(minFD), value(after.FDCount),
				value(after.ActiveHTTP), value(after.ActiveWS), value(after.Queued))
		case <-time.After(10 * time.Millisecond):
		}
	}
	require.Equal(t, before.InFlight, after.InFlight)
	require.Equal(t, before.HTTP.GoAttempts, after.HTTP.GoAttempts)
	require.Equal(t, before.WS.GoAttempts, after.WS.GoAttempts)
	t.Logf("worker idle, descriptors %d -> %d", *before.FDCount, *after.FDCount)
	return after
}

func TestRustIntegrationProxyStall(t *testing.T) {
	var origins atomic.Int32
	srv, root := rustTestServer(t, func(w http.ResponseWriter, _ *http.Request) {
		origins.Add(1)
		w.WriteHeader(http.StatusConflict)
	}, false)
	startRustIntegration(t, root)
	rolloutFile(t, `{"mode":"all"}`)
	for _, mode := range []string{"http-timeout", "ws-cancel"} {
		t.Run(mode, func(t *testing.T) {
			before := Snapshot(t.Context())
			ctx, cancel := context.WithTimeout(t.Context(), rustTestDeadline)
			defer cancel()
			var connects atomic.Int32
			closed := make(chan struct{})
			proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if connects.Add(1) != 1 || r.Method != "CONNECT" || r.Host != srv.Listener.Addr().String() ||
					r.ContentLength != 0 || r.Header.Get("Authorization") != "" || r.Header.Get("Proxy-Authorization") != "Basic dTpw" {
					t.Error("unexpected proxy request or credential scope")
					w.WriteHeader(400)
					return
				}
				if mode == "ws-cancel" {
					cancel()
				}
				select {
				case <-r.Context().Done():
					close(closed)
				case <-time.After(rustTestDeadline):
					t.Error("proxy tunnel left open")
				}
			}))
			defer proxy.Close()
			q := rustTestRequest(srv.URL + "/responses")
			q.Proxy = "http://u:p@" + proxy.Listener.Addr().String()
			headers := http.Header{"Session-Id": {mode}}
			d := Plan(51, headers, false)
			require.True(t, d.Rust)
			if mode == "http-timeout" {
				q.TimeoutMS = 1000
				response, err := d.OpenHTTP(ctx, q, []byte("never-send"), true)
				require.Nil(t, response)
				require.NoError(t, ctx.Err())
				var failure *transportError
				require.ErrorAs(t, err, &failure)
				require.Equal(t, "timeout_before_send", failure.code)
				require.True(t, safeToFallback(err))
				require.True(t, d.Fallback(ctx, err, true))
				require.False(t, d.Fallback(ctx, err, true))
			} else {
				q.URL = "wss" + strings.TrimPrefix(q.URL, "https")
				ws, up, err := d.OpenWS(ctx, q, true)
				require.Nil(t, ws)
				require.Zero(t, up.Status)
				require.ErrorIs(t, err, context.Canceled)
				require.False(t, safeToFallback(err))
				require.False(t, d.Fallback(t.Context(), err, true))
			}
			select {
			case <-closed:
			case <-time.After(rustTestDeadline):
				t.Fatal("proxy did not observe worker disconnect")
			}
			after := rustPressureIdle(t, before)
			require.Equal(t, before.Blocked+1, after.Blocked)
			if mode == "http-timeout" {
				require.Equal(t, before.HTTP.TransportErrors+1, after.HTTP.TransportErrors)
				require.Equal(t, before.Fallback+1, after.Fallback)
			} else {
				require.Equal(t, before.WS.TransportErrors+1, after.WS.TransportErrors)
				require.Equal(t, before.Fallback, after.Fallback)
			}
			require.Equal(t, int32(1), connects.Load())
			require.Zero(t, origins.Load())
			t.Log("one stalled CONNECT, zero origin requests")
		})
	}
}

// Read only a prefix before cancellation. With HTTP/2 flow control the
// sender cannot put the entire body on the wire while that read is held.
func TestRustIntegrationInterruptedLargeUpload(t *testing.T) {
	payload := bytes.Repeat([]byte("0123456789abcdef"), 1<<20)
	const prefix = 64 << 10
	partialCtx, abort := context.WithTimeout(t.Context(), rustTestDeadline)
	defer abort()
	var partialCalls, fullCalls atomic.Int32
	observed := make(chan int, 1)
	srv, root := rustTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor != 2 || r.Method != "POST" || r.ContentLength != int64(len(payload)) {
			t.Error("unexpected protocol or declared upload size")
			w.WriteHeader(400)
			return
		}
		switch r.URL.Path {
		case "/partial":
			if partialCalls.Add(1) != 1 {
				t.Error("replayed partial upload")
				return
			}
			chunk := make([]byte, prefix)
			if _, err := io.ReadFull(r.Body, chunk); err != nil || !bytes.Equal(chunk, payload[:prefix]) {
				t.Error("missing upload prefix")
				return
			}
			abort()
			select {
			case <-r.Context().Done():
			case <-time.After(rustTestDeadline):
				t.Error("upstream upload was not canceled")
				return
			}
			rest, err := io.ReadAll(r.Body)
			n := prefix + len(rest)
			if err == nil || n >= len(payload) || !bytes.Equal(rest, payload[prefix:n]) {
				t.Error("expected an interrupted upload after the verified prefix")
			}
			observed <- n
		case "/full":
			body, err := io.ReadAll(r.Body)
			if fullCalls.Add(1) != 1 || err != nil || !bytes.Equal(body, payload) {
				t.Error("incomplete or duplicate recovery upload")
				return
			}
			_, _ = io.WriteString(w, "received")
		default:
			t.Error("unexpected upload endpoint")
		}
	}, true)
	startRustIntegration(t, root)
	rolloutFile(t, `{"mode":"all"}`)
	before := Snapshot(t.Context())
	d := Plan(52, http.Header{"Session-Id": {"partial"}}, false)
	require.True(t, d.Rust)
	r, err := d.OpenHTTP(partialCtx, rustTestRequest(srv.URL+"/partial"), payload, true)
	require.Nil(t, r)
	require.ErrorIs(t, err, context.Canceled)
	require.True(t, IsTransportError(err))
	require.False(t, safeToFallback(err))
	require.False(t, d.Fallback(t.Context(), err, true))
	select {
	case n := <-observed:
		require.GreaterOrEqual(t, n, prefix)
		require.Less(t, n, len(payload))
		t.Logf("upstream observed %d/%d bytes before interruption", n, len(payload))
	case <-time.After(rustTestDeadline):
		t.Fatal("missing partial receipt")
	}
	rustPressureIdle(t, before)
	ctx, cancel := context.WithTimeout(t.Context(), rustTestDeadline)
	defer cancel()
	fresh := Plan(52, http.Header{"Session-Id": {"full"}}, false)
	require.True(t, fresh.Rust)
	r, err = fresh.OpenHTTP(ctx, rustTestRequest(srv.URL+"/full"), payload, true)
	require.NoError(t, err)
	defer r.Body.Close()
	received, err := io.ReadAll(r.Body)
	require.NoError(t, err)
	require.Equal(t, "received", string(received))
	require.NoError(t, r.Body.Close())
	after := rustPressureIdle(t, before)
	require.Equal(t, before.HTTP.RustAttempts+2, after.HTTP.RustAttempts)
	require.Equal(t, before.HTTP.TransportErrors+1, after.HTTP.TransportErrors)
	require.Equal(t, before.HTTP.RustResponses+1, after.HTTP.RustResponses)
	require.Equal(t, before.Blocked+1, after.Blocked)
	require.Equal(t, before.Fallback, after.Fallback)
	require.Equal(t, int32(1), partialCalls.Load())
	require.Equal(t, int32(1), fullCalls.Load())
}

// A real TLS writer reaching its deadline independently proves the paused
// consumer has backpressured the upstream. No sleep is used as evidence.
func TestRustIntegrationSlowConsumerBackpressure(t *testing.T) {
	const preamble = ": ready\n\n"
	const limit = 64 << 20
	var calls atomic.Int32
	start, release := make(chan struct{}), make(chan struct{})
	blocked := make(chan int, 1)
	finished := make(chan struct{})
	srv, root := rustTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		data, err := io.ReadAll(r.Body)
		if calls.Add(1) != 1 {
			t.Error("duplicate slow-consumer request")
			return
		}
		defer close(finished)
		if err != nil || string(data) != "once" || r.ProtoMajor != 1 {
			t.Error("unexpected or duplicate slow-consumer request")
			return
		}
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		tcp := conn.(*tls.Conn).NetConn().(*net.TCPConn)
		if err = tcp.SetWriteBuffer(32 << 10); err != nil {
			t.Error(err)
			return
		}
		if _, err = io.WriteString(conn, "HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\nConnection: close\r\n\r\n"+preamble); err != nil {
			t.Error(err)
			return
		}
		select {
		case <-start:
		case <-release:
			return
		}
		chunk := bytes.Repeat([]byte(": ping\n\n"), 8192)
		for sent := 0; sent < limit; {
			// A single write must stall, not merely the sum of many writes.
			if err = conn.SetWriteDeadline(time.Now().Add(time.Second)); err != nil {
				t.Error(err)
				return
			}
			n, err := conn.Write(chunk)
			sent += n
			if err != nil {
				var ne net.Error
				if !errors.As(err, &ne) || !ne.Timeout() {
					t.Error("upstream closed before backpressure")
					return
				}
				blocked <- sent
				<-release
				return
			}
		}
		t.Error("worker consumed the entire response with no reader")
	}, false)
	defer func() {
		close(release)
		if calls.Load() == 1 {
			select {
			case <-finished:
			case <-time.After(rustTestDeadline):
				t.Error("hijacked peer still active")
			}
		}
	}()
	startRustIntegration(t, root)
	rolloutFile(t, `{"mode":"all"}`)
	before := Snapshot(t.Context())
	ctx, cancel := context.WithTimeout(t.Context(), rustTestDeadline)
	defer cancel()
	d := Plan(53, http.Header{"Session-Id": {"backpressure"}}, false)
	require.True(t, d.Rust)
	response, err := d.OpenHTTP(ctx, rustTestRequest(srv.URL+"/responses"), []byte("once"), true)
	require.NoError(t, err)
	defer response.Body.Close()
	first := make([]byte, len(preamble))
	_, err = io.ReadFull(response.Body, first)
	require.NoError(t, err)
	require.Equal(t, preamble, string(first))
	close(start)
	select {
	case sent := <-blocked:
		require.Positive(t, sent)
		require.Less(t, sent, limit)
		t.Logf("TLS writer blocked after %d bytes", sent)
	case <-time.After(rustTestDeadline):
		t.Fatal("absent upstream backpressure observation")
	}
	expectRustActive(t, 1, 0)
	require.Equal(t, before.InFlight+1, stats.inflight.Load())
	cancel()
	_, err = io.ReadAll(response.Body)
	require.ErrorIs(t, err, context.Canceled)
	require.True(t, IsTransportError(err))
	require.False(t, d.Fallback(t.Context(), err, true))
	require.NoError(t, response.Body.Close())
	after := rustPressureIdle(t, before)
	require.Equal(t, before.HTTP.RustAttempts+1, after.HTTP.RustAttempts)
	require.Equal(t, before.HTTP.RustResponses+1, after.HTTP.RustResponses)
	require.Equal(t, before.Blocked+1, after.Blocked)
	require.Equal(t, before.Fallback, after.Fallback)
	require.Equal(t, int32(1), calls.Load())
}
