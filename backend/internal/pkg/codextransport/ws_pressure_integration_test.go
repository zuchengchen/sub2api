//go:build rustintegration && linux

package codextransport

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/require"
)

// Constrain only this synthetic peer before it receives application data.
// The client and worker keep their normal buffers and deadlines.
type pressureWSWriter struct{ http.ResponseWriter }

func (w pressureWSWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, rw, err := w.ResponseWriter.(http.Hijacker).Hijack()
	if err != nil {
		return nil, nil, err
	}
	if err = conn.(*tls.Conn).NetConn().(*net.TCPConn).SetReadBuffer(128 << 10); err != nil {
		_ = conn.Close()
		return nil, nil, err
	}
	return conn, rw, nil
}

func TestRustIntegrationWSCancelBackpressuredWrite(t *testing.T) {
	const prefix = 64 << 10
	payload := bytes.Repeat([]byte("0123456789abcdef"), 1<<21)
	var calls atomic.Int32
	arrived, release := make(chan struct{}), make(chan struct{})
	resume := sync.OnceFunc(func() { close(release) })
	defer resume()
	received := make(chan int, 1)
	srv, ca := rustTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) != 1 || r.URL.Path != "/responses" || r.TLS == nil {
			t.Error("unexpected or replayed upstream handshake")
			w.WriteHeader(400)
			return
		}
		// Decline compression so the large payload cannot collapse on the wire.
		peer, err := websocket.Accept(pressureWSWriter{w}, r, nil)
		if err != nil {
			t.Error("upstream upgrade failed")
			return
		}
		defer peer.CloseNow()
		peer.SetReadLimit(int64(len(payload)))
		ctx, cancel := context.WithTimeout(t.Context(), 2*rustTestDeadline)
		defer cancel()
		typ, reader, err := peer.Reader(ctx)
		if err != nil || typ != websocket.MessageText {
			t.Error("missing upstream text message")
			return
		}
		buf := make([]byte, prefix)
		if _, err = io.ReadFull(reader, buf); err != nil || !bytes.Equal(buf, payload[:prefix]) {
			t.Error("missing upstream text prefix")
			return
		}
		close(arrived)
		select {
		case <-release:
		case <-ctx.Done():
			t.Error("blocked writer did not release its transport")
			return
		}
		// The worker has already relinquished its FD. Drain only bytes that
		// actually reached the independent peer, with no concurrent producer.
		n, err := io.Copy(io.Discard, reader)
		if err == nil || ctx.Err() != nil || int(n)+prefix >= len(payload) {
			t.Error("expected an interrupted message before FIN")
		}
		received <- int(n) + prefix
	}, false)
	startRustIntegration(t, ca)
	rolloutFile(t, `{"mode":"all"}`)
	before := Snapshot(t.Context())
	ctx, cancel := context.WithTimeout(t.Context(), 2*rustTestDeadline)
	defer cancel()
	d := Plan(54, http.Header{"Session-Id": {"ws-pressure"}}, false)
	require.True(t, d.Rust)
	q := rustTestRequest("wss" + strings.TrimPrefix(srv.URL, "https") + "/responses")
	q.Compress = true
	ws, upgrade, err := d.OpenWS(ctx, q, true)
	require.NoError(t, err)
	defer ws.CloseNow()
	require.Equal(t, http.StatusSwitchingProtocols, upgrade.Status)
	require.Empty(t, upgrade.Headers.Get("Sec-WebSocket-Extensions"))
	writeCtx, stopWrite := context.WithCancel(ctx)
	defer stopWrite()
	result := make(chan error, 1)
	go func() { result <- ws.WriteFrame(writeCtx, websocket.MessageText, payload) }()
	select {
	case <-arrived:
	case <-result:
		t.Fatal("write ended before upstream prefix confirmation")
	case <-ctx.Done():
		t.Fatal("upstream did not receive the prefix")
	}
	expectRustActive(t, 0, 1)
	require.True(t, ws.pending.Load())
	require.Empty(t, ws.ack)
	stopWrite()
	select {
	case err = <-result:
		require.ErrorIs(t, err, context.Canceled)
		require.True(t, IsTransportError(err))
		require.False(t, safeToFallback(err))
		require.False(t, d.Fallback(ctx, err, true))
	case <-ctx.Done():
		t.Fatal("canceled IPC write stayed blocked")
	}
	select {
	case <-ws.readDone:
	case <-ctx.Done():
		t.Fatal("IPC reader stayed blocked")
	}
	require.Empty(t, ws.ack)
	// No explicit CloseNow or peer assistance before the resource checks.
	after := rustPressureIdle(t, before)
	require.Equal(t, before.WS.RustAttempts+1, after.WS.RustAttempts)
	require.Equal(t, before.WS.RustResponses+1, after.WS.RustResponses)
	require.Equal(t, before.Blocked+1, after.Blocked)
	require.Equal(t, before.Fallback, after.Fallback)
	resume()
	select {
	case n := <-received:
		require.GreaterOrEqual(t, n, prefix)
		require.Less(t, n, len(payload))
		t.Logf("upstream observed %d/%d bytes of one canceled WS write", n, len(payload))
	case <-ctx.Done():
		t.Fatal("upstream never observed disconnect")
	}
	require.NoError(t, ctx.Err())
	require.Equal(t, int32(1), calls.Load())
}
