//go:build linux

package codextransport

import (
	"context"
	"errors"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func TestRustTransportWSPendingWriteCause(t *testing.T) {
	for _, why := range []string{"cancel", "peer_close", "worker_error", "bad_receipt", "concurrent_close"} {
		t.Run(why, func(t *testing.T) {
			previous := stats.inflight.Load()
			ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
			defer cancel()
			sent := make(chan struct{})
			transportSocket(t, func(c *net.UnixConn) {
				_ = writeFrame(c, 'H', []byte(upgradeHead))
				tag, b, err := readFrame(c, maxMessage)
				if err != nil || tag != 'T' || string(b) != "business" {
					t.Error("expected one unacknowledged application frame")
					return
				}
				close(sent)
				switch why {
				case "cancel":
					cancel()
				case "peer_close":
					_ = writeFrame(c, 'C', []byte{3, 240})
				case "worker_error":
					// Even a claimed pre-send failure after an upgrade cannot
					// authorize replay of a pending application frame.
					_ = writeFrame(c, 'E', []byte(`{"code":"connect","unsent":true}`))
				case "bad_receipt":
					_ = writeFrame(c, 'W', []byte("unexpected"))
				}
				if n, err := c.Read(make([]byte, 1)); n != 0 || err == nil {
					t.Error("unexpected second IPC message")
				}
			})
			ws, _, err := OpenWS(ctx, Request{Compress: true})
			if err != nil {
				t.Fatal(err)
			}
			defer ws.CloseNow()
			done := make(chan error, 1)
			go func() { done <- ws.WriteJSON(ctx, "business") }()
			select {
			case <-sent:
			case <-time.After(4 * time.Second):
				t.Fatal("no application frame")
			}
			if why == "concurrent_close" {
				var wg sync.WaitGroup
				for range 8 {
					wg.Go(func() { _ = ws.CloseNow() })
				}
				wg.Wait()
			}
			select {
			case err = <-done:
			case <-time.After(4 * time.Second):
				t.Fatal("pending write did not stop")
			}
			if err == nil || !IsTransportError(err) || safeToFallback(err) {
				t.Fatalf("wrong delivery state: %v", err)
			}
			switch why {
			case "cancel":
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("lost cancellation: %v", err)
				}
			case "peer_close":
				if websocket.CloseStatus(err) != websocket.StatusPolicyViolation {
					t.Fatalf("lost close code: %v", err)
				}
				_, readErr := ws.ReadMessage(ctx)
				if websocket.CloseStatus(readErr) != websocket.StatusPolicyViolation || !IsTransportError(readErr) {
					t.Fatalf("read lost close code: %v", readErr)
				}
			case "bad_receipt":
				if !errors.Is(err, errProtocol) {
					t.Fatalf("lost protocol error: %v", err)
				}
			}
			_ = ws.CloseNow()
			select {
			case <-ws.readDone:
			case <-time.After(4 * time.Second):
				t.Fatal("IPC reader leaked")
			}
			if stats.inflight.Load() != previous {
				t.Fatal("socket counted after closure")
			}
		})
	}
}

func TestRustTransportWSProbeRequiresCompleteRejection(t *testing.T) {
	for _, why := range []string{"complete", "truncated", "oversize", "cancel"} {
		t.Run(why, func(t *testing.T) {
			previous := stats.inflight.Load()
			ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
			defer cancel()
			headSent := make(chan struct{})
			transportSocket(t, func(c *net.UnixConn) {
				_ = writeFrame(c, 'H', []byte(`{"status":403,"v":1,"protocol":"HTTP/1.1","headers":[],"version":"0.177.3","build":"codex-transport/0.1.0"}`))
				_ = writeFrame(c, 'D', []byte("edge"))
				close(headSent)
				switch why {
				case "complete":
					_ = writeFrame(c, 'F', nil)
				case "oversize":
					_ = writeFrame(c, 'D', make([]byte, maxChunk))
				case "cancel":
					_, _ = c.Read(make([]byte, 1))
				}
			})
			localWorker.Lock()
			localWorker.generation++
			localWorker.limit, localWorker.probing, localWorker.successes = 1, 0, 0
			localWorker.next = time.Time{}
			localWorker.Unlock()
			defer func() {
				localWorker.Lock()
				localWorker.generation++
				localWorker.limit, localWorker.probing, localWorker.successes = 0, 0, 0
				localWorker.next = time.Time{}
				localWorker.Unlock()
			}()
			type result struct {
				up  Upgrade
				err error
			}
			done := make(chan result, 1)
			go func() {
				decision := Decision{Rust: true, independent: true}
				conn, up, err := decision.OpenWS(ctx, Request{Compress: true}, true)
				if conn != nil {
					_ = conn.CloseNow()
					t.Error("accepted rejected upgrade")
				}
				done <- result{up, err}
			}()
			select {
			case <-headSent:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			if why == "cancel" {
				// Only cancel after the 403 response head has been parsed.
				deadline := time.Now().Add(2 * time.Second)
				for stats.inflight.Load() == previous && time.Now().Before(deadline) {
					time.Sleep(time.Millisecond)
				}
				if stats.inflight.Load() != previous+1 {
					t.Fatal("missing in-progress rejection body")
				}
				cancel()
			}
			var got result
			select {
			case got = <-done:
			case <-time.After(4 * time.Second):
				t.Fatal("rejected upgrade hung")
			}
			complete := why == "complete"
			if got.err == nil || got.up.Status != 403 || got.up.Incomplete == complete || IsTransportError(got.err) == complete || safeToFallback(got.err) {
				t.Fatalf("wrong upgrade classification: status=%d incomplete=%v err=%v", got.up.Status, got.up.Incomplete, got.err)
			}
			if why == "cancel" && !errors.Is(got.err, context.Canceled) {
				t.Fatal("lost cancellation")
			}
			if stats.inflight.Load() != previous {
				t.Fatal("rejection stream not reclaimed")
			}
			localWorker.Lock()
			limit, probing := localWorker.limit, localWorker.probing
			localWorker.Unlock()
			expected := 1
			if complete {
				expected = 2
			}
			if limit != expected || probing != 0 {
				t.Fatalf("probe limit=%d pending=%d", limit, probing)
			}
		})
	}
}
