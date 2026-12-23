//go:build rustintegration && linux

package codextransport

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// Once a write is receipted it must arrive once, even when multiple owners
// concurrently ask to tear down the connection. Live uses a close handshake.
func TestRustIntegrationWSCommittedWriteTeardown(t *testing.T) {
	for _, mode := range []string{"live_close", "abort"} {
		t.Run(mode, func(t *testing.T) {
			before := stats.inflight.Load()
			var calls atomic.Int32
			accepted := make(chan struct{})
			stopped := make(chan error, 1)
			ctx, cancel := context.WithTimeout(t.Context(), 2*rustTestDeadline)
			defer cancel()
			srv, root := rustTestServer(t, func(w http.ResponseWriter, r *http.Request) {
				if calls.Add(1) != 1 {
					t.Error("unexpected second WS handshake")
					w.WriteHeader(http.StatusConflict)
					return
				}
				c, err := websocket.Accept(w, r, nil)
				if err != nil {
					t.Error(err)
					return
				}
				defer c.CloseNow()
				typ, payload, err := c.Read(ctx)
				if err != nil || typ != websocket.MessageText || string(payload) != "business" {
					t.Errorf("expected one committed write: %v", err)
					return
				}
				close(accepted)
				_, _, err = c.Read(ctx)
				stopped <- err
			}, false)
			startRustIntegration(t, root)
			q := rustTestRequest("wss" + strings.TrimPrefix(srv.URL, "https") + "/responses")
			q.Compress = mode == "abort"
			ws, up, err := OpenWS(ctx, q)
			if err != nil || up.Status != 101 {
				t.Fatalf("upgrade: %v", err)
			}
			defer ws.CloseNow()
			if err = ws.WriteJSON(ctx, "business"); err != nil {
				t.Fatal(err)
			}
			select {
			case <-accepted:
			case <-time.After(rustTestDeadline):
				t.Fatal("peer did not receive committed write")
			}
			expectRustActive(t, 0, 1)
			if stats.inflight.Load() != before+1 {
				t.Fatal("incorrect open connection count")
			}
			if mode == "live_close" {
				if err = ws.Close(); err != nil {
					t.Fatal(err)
				}
			} else {
				var wg sync.WaitGroup
				for range 8 {
					wg.Go(func() { _ = ws.CloseNow() })
				}
				wg.Wait()
			}
			select {
			case err = <-stopped:
				if err == nil || ctx.Err() != nil {
					t.Fatal("duplicate business frame or delayed teardown")
				}
				if mode == "live_close" && websocket.CloseStatus(err) != websocket.StatusNormalClosure {
					t.Fatalf("live socket did not receive graceful close: %v", err)
				}
			case <-time.After(rustTestDeadline):
				t.Fatal("peer socket remained open")
			}
			expectRustActive(t, 0, 0)
			if calls.Load() != 1 || stats.inflight.Load() != before {
				t.Fatal("unexpected replay or leaked counter")
			}
		})
	}
}
