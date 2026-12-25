//go:build rustintegration && linux

package codextransport

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/require"
)

// Crash a single worker with three requests in different delivery phases.
// No response timeout, mocked IPC error or synthetic fallback permission
// stands in for process death. Every assertion uses loopback dependencies.
func TestRustIntegrationWorkerCrashRecovery(t *testing.T) {
	const (
		account = int64(41)
		partial = "data: first\n\n"
	)
	var mu sync.Mutex
	observed := map[string]int{}
	reached := make(chan string, 3)
	ended := make(chan string, 3)
	record := func(id string) bool {
		mu.Lock()
		defer mu.Unlock()
		observed[id]++
		return observed[id] == 1
	}
	count := func() map[string]int {
		mu.Lock()
		defer mu.Unlock()
		out := map[string]int{}
		for k, v := range observed {
			out[k] = v
		}
		return out
	}
	srv, ca := rustTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		session := r.Header.Get("Session-Id")
		if r.TLS == nil || r.Header.Get("Authorization") != "Bearer synthetic-test" || r.Header.Get("version") != Version || session == "" {
			t.Error("missing TLS or synthetic identity")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if r.URL.Path == "/ws" {
			conn, err := websocket.Accept(w, r, nil)
			if err != nil {
				t.Error("WS upgrade failed")
				return
			}
			defer conn.CloseNow()
			ctx, cancel := context.WithTimeout(t.Context(), rustTestDeadline)
			defer cancel()
			typ, body, err := conn.Read(ctx)
			if err != nil || typ != websocket.MessageText || session != "ws" || string(body) != "ws" || !record("ws") {
				t.Error("missing or duplicate upstream WS request")
				return
			}
			reached <- "ws"
			_, _, err = conn.Read(ctx)
			if err == nil || ctx.Err() != nil || websocket.CloseStatus(err) == websocket.StatusNormalClosure {
				t.Error("worker did not abort its upstream WS after the single business message")
			}
			ended <- "ws"
			return
		}
		body, err := io.ReadAll(r.Body)
		id := string(body)
		if err != nil || r.ProtoMajor != 2 || r.Method != "POST" || r.URL.Path != "/responses" || !record(id) {
			t.Error("unexpected, incomplete or duplicate upstream HTTP request")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if id == "headers" || id == "sse" {
			if session != id {
				t.Error("wrong interrupted session")
			}
			if id == "sse" {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, partial)
				w.(http.Flusher).Flush()
			}
			reached <- id
			select {
			case <-r.Context().Done():
			case <-time.After(rustTestDeadline):
				t.Error("upstream HTTP stream remained open after worker exit")
			}
			ended <- id
			return
		}
		if id != "next-"+session {
			t.Error("wrong session on recovery request")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		_, _ = io.WriteString(w, "ok-"+id)
	}, true)
	kill := startRustIntegration(t, ca)
	path := socketPath()
	_, reconnectStore, publish := redisPins(t)
	publish(`{"mode":"all"}`)
	before := Snapshot(t.Context())
	require.True(t, before.Healthy)
	require.False(t, before.Degraded)
	headers := func(id string) http.Header { return http.Header{"Session-Id": {id}} }
	request := func(id string) Request {
		q := rustTestRequest(srv.URL + "/responses")
		q.Headers = append(q.Headers, [2]string{"session-id", id})
		return q
	}
	first := func(id string) Decision {
		t.Helper()
		d := Plan(account, headers(id), false)
		require.NoError(t, d.Check())
		require.True(t, d.Rust && d.first)
		return d
	}
	ctx, cancel := context.WithTimeout(t.Context(), rustTestDeadline)
	defer cancel()
	unknown := first("headers")
	waiting := make(chan error, 1)
	go func() {
		response, err := unknown.OpenHTTP(ctx, request("headers"), []byte("headers"), true)
		if response != nil {
			_ = response.Body.Close()
			err = nil
		}
		waiting <- err
	}()
	stream := first("sse")
	response, err := stream.OpenHTTP(ctx, request("sse"), []byte("sse"), true)
	require.NoError(t, err)
	defer response.Body.Close()
	buf := make([]byte, len(partial))
	_, err = io.ReadFull(response.Body, buf)
	require.NoError(t, err)
	require.Equal(t, partial, string(buf))
	dialog := first("ws")
	q := request("ws")
	q.URL = "wss" + strings.TrimPrefix(srv.URL, "https") + "/ws"
	q.Compress = true
	ws, up, err := dialog.OpenWS(ctx, q, true)
	require.NoError(t, err)
	defer ws.CloseNow()
	require.Equal(t, 101, up.Status)
	require.NoError(t, ws.WriteJSON(ctx, "ws"), "expected upstream flush receipt before kill")
	collect := func(ch <-chan string) {
		t.Helper()
		got := []string{}
		for range 3 {
			select {
			case id := <-ch:
				got = append(got, id)
			case <-ctx.Done():
				t.Fatal("failed to synchronize all three upstream requests")
			}
		}
		require.ElementsMatch(t, []string{"headers", "sse", "ws"}, got)
	}
	collect(reached)
	expectRustActive(t, 2, 1)
	t.Log("upstream confirmed three pending calls, a forwarded SSE chunk and a flushed WS write")
	require.NoError(t, ctx.Err())
	kill()
	collect(ended)
	reject := func(decision Decision, err error) {
		t.Helper()
		require.NoError(t, ctx.Err())
		require.ErrorIs(t, err, errInterrupted)
		require.False(t, safeToFallback(err))
		require.False(t, decision.Fallback(ctx, err, true), "must refuse even a purportedly fresh request")
	}
	select {
	case err := <-waiting:
		reject(unknown, err)
	case <-ctx.Done():
		t.Fatal("missing interrupted HTTP header read")
	}
	tail, err := io.ReadAll(response.Body)
	require.Empty(t, tail)
	reject(stream, err)
	_, err = ws.ReadMessage(ctx)
	reject(dialog, err)
	require.NoError(t, ws.CloseNow())
	calls := map[string]int{"headers": 1, "sse": 1, "ws": 1}
	require.Equal(t, calls, count())
	require.False(t, Snapshot(ctx).Healthy)
	st, err := os.Lstat(path)
	require.NoError(t, err)
	require.NotZero(t, st.Mode()&os.ModeSocket)
	// While down, a later attempt is definitely unsent but this existing
	// session already has a Rust owner. Never hand that session to Go.
	later := Plan(account, headers("headers"), false)
	require.NoError(t, later.Check())
	require.True(t, later.Rust && !later.first)
	res, err := later.OpenHTTP(ctx, request("headers"), []byte("unavailable"), true)
	require.Nil(t, res)
	require.ErrorIs(t, err, errUnavailable)
	require.False(t, later.Fallback(ctx, err, true))
	require.True(t, Snapshot(ctx).Degraded)
	cancel()

	publish(`{"mode":"off"}`)
	reconnectStore()
	launchRustIntegration(t, filepath.Dir(path), ca, false)
	require.Equal(t, path, socketPath())
	expectRustActive(t, 0, 0)
	for id := range calls {
		target, err := LookupTarget(account, headers(id))
		require.NoError(t, err)
		require.True(t, target, "an existing route moved after restart")
	}
	target, err := LookupTarget(account, headers("fresh"))
	require.NoError(t, err)
	require.False(t, target, "new requests should respect the disabled rollout")
	publish(`{"mode":"all"}`)
	localWorker.Lock()
	next := localWorker.next
	localWorker.Unlock()
	// Respect the real backoff and 1/2/4/8 admission recovery. No clearing
	// the production circuit to force a successful first post-restart call.
	recoveryCtx, stop := context.WithTimeout(t.Context(), rustTestDeadline)
	defer stop()
	select {
	case <-time.After(time.Until(next)):
	case <-recoveryCtx.Done():
		t.Fatal("recovery backoff did not expire")
	}
	for i := range 16 {
		id := fmt.Sprintf("fresh-%d", i)
		if i == 0 {
			id = "headers"
		}
		d := Plan(account, headers(id), false)
		require.NoError(t, d.Check())
		require.True(t, d.Rust)
		require.Equal(t, i != 0, d.first)
		body := "next-" + id
		calls[body] = 1
		r, err := d.OpenHTTP(recoveryCtx, request(id), []byte(body), i != 0)
		require.NoError(t, err)
		answer, err := io.ReadAll(r.Body)
		require.NoError(t, r.Body.Close())
		require.NoError(t, err)
		require.Equal(t, "ok-"+body, string(answer))
	}
	expectRustActive(t, 0, 0)
	after := Snapshot(recoveryCtx)
	require.True(t, after.Healthy)
	require.False(t, after.Degraded)
	require.Equal(t, before.Build, after.Build)
	require.Equal(t, before.Recoveries+1, after.Recoveries)
	require.Equal(t, before.HTTP.RustAttempts+19, after.HTTP.RustAttempts)
	require.Equal(t, before.HTTP.TransportErrors+2, after.HTTP.TransportErrors)
	require.Equal(t, before.StreamErrors+1, after.StreamErrors)
	require.Equal(t, before.WS.RustAttempts+1, after.WS.RustAttempts)
	require.Equal(t, before.Blocked+4, after.Blocked)
	require.Equal(t, before.Fallback, after.Fallback)
	require.Equal(t, before.HTTP.GoAttempts, after.HTTP.GoAttempts)
	require.Equal(t, before.WS.GoAttempts, after.WS.GoAttempts)
	require.Equal(t, before.WS.GoWrites, after.WS.GoWrites)
	require.Equal(t, before.InFlight, after.InFlight)
	t.Log("SIGKILL verified, 4 denied replays, original sessions retained, 16 successful HTTP calls after restart")
	require.Equal(t, calls, count())
}
