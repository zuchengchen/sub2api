//go:build linux

package codextransport

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func transportSocket(t *testing.T, serve func(*net.UnixConn)) {
	t.Helper()
	root, err := os.MkdirTemp("/tmp", "cdx-fixture-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	path := filepath.Join(root, "worker")
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	if err = os.Chmod(path, 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SUB2API_CODEX_RUST_SOCKET", path)
	done := make(chan struct{})
	go func() {
		defer close(done)
		c, err := ln.AcceptUnix()
		if err != nil {
			if !errors.Is(err, net.ErrClosed) {
				t.Error(err)
			}
			return
		}
		defer c.Close()
		_ = c.SetDeadline(time.Now().Add(5 * time.Second))
		tag, data, err := readFrame(c, maxHeaders)
		var q Request
		if err != nil || tag != 'Q' || json.Unmarshal(data, &q) != nil || q.V != 1 {
			t.Error("missing v1 request")
			return
		}
		if q.Op == "http" {
			tag, b, err := readFrame(c, maxBody)
			if err != nil || tag != 'B' || len(b) != q.BodyLen {
				t.Error("wrong body framing")
				return
			}
		}
		serve(c)
	}()
	t.Cleanup(func() { _ = ln.Close(); <-done })
}

const goodHead = `{"status":200,"v":1,"protocol":"HTTP/1.1","headers":[],"version":"0.180.0","build":"codex-transport/0.1.0"}`
const upgradeHead = `{"status":101,"v":1,"protocol":"HTTP/1.1","headers":[],"version":"0.180.0","build":"codex-transport/0.1.0"}`

func TestRustTransportHandshakeFailures(t *testing.T) {
	for name, frame := range map[string]string{
		"worker exit after handoff": "",
		"wrong protocol":            `{"v":2,"status":200,"protocol":"HTTP/1.1","version":"0.180.0","build":"codex-transport/0.1.0"}`,
		"duplicate":                 `{"v":9,"v":1,"status":200,"protocol":"HTTP/1.1","version":"0.180.0","build":"codex-transport/0.1.0"}`,
		"mismatched version":        `{"v":1,"status":200,"protocol":"HTTP/1.1","version":"0.0.0","build":"codex-transport/0.1.0"}`,
		"untrusted build":           `{"v":1,"status":200,"protocol":"HTTP/1.1","version":"0.180.0","build":"secret"}`,
	} {
		t.Run(name, func(t *testing.T) {
			transportSocket(t, func(c *net.UnixConn) {
				if frame != "" {
					_ = writeFrame(c, 'H', []byte(frame))
				}
			})
			r, err := OpenHTTP(t.Context(), Request{Method: http.MethodPost}, []byte("fixture"))
			if r != nil || !IsTransportError(err) || safeToFallback(err) {
				t.Fatal("allowed unknown delivery")
			}
		})
	}
}

func TestRustTransportAfterHeaders(t *testing.T) {
	for name, end := range map[string]byte{"connection loss": 0, "complete": 'F', "late error": 'E'} {
		t.Run(name, func(t *testing.T) {
			transportSocket(t, func(c *net.UnixConn) {
				_ = writeFrame(c, 'H', []byte(goodHead))
				_ = writeFrame(c, 'D', []byte("data: partial\n\n"))
				switch end {
				case 'F':
					_ = writeFrame(c, end, nil)
				case 'E':
					_ = writeFrame(c, end, []byte(`{"code":"connect","unsent":true}`))
				}
			})
			before := stats.inflight.Load()
			r, err := OpenHTTP(t.Context(), Request{Method: http.MethodPost}, nil)
			if err != nil {
				t.Fatal(err)
			}
			data, err := io.ReadAll(r.Body)
			_ = r.Body.Close()
			if string(data) != "data: partial\n\n" || (err == nil) != (end == 'F') || safeToFallback(err) || stats.inflight.Load() != before {
				t.Fatalf("stream end %q, %v", end, err)
			}
		})
	}
}

func TestRustTransportWSWriteNeedsReceipt(t *testing.T) {
	for _, outcome := range []string{"ack", "exit", "partial", "cancel"} {
		t.Run(outcome, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
			defer cancel()
			sent := make(chan struct{})
			release := make(chan struct{})
			transportSocket(t, func(c *net.UnixConn) {
				_ = writeFrame(c, 'H', []byte(upgradeHead))
				tag, b, err := readFrame(c, 1024)
				if err != nil || tag != 'T' || string(b) != "message" {
					t.Error("wrong application frame")
					return
				}
				close(sent)
				select {
				case <-release:
				case <-ctx.Done():
					return
				}
				switch outcome {
				case "ack":
					_ = writeFrame(c, 'W', nil)
					_ = writeFrame(c, 'C', []byte{3, 232})
				case "partial":
					_, _ = c.Write([]byte{'W', 0, 0})
				case "cancel":
					cancel()
					_, _ = c.Read(make([]byte, 1))
				}
			})
			w, _, err := OpenWS(ctx, Request{Compress: true})
			if err != nil {
				t.Fatal(err)
			}
			defer w.CloseNow()
			result := make(chan error, 1)
			go func() { result <- w.WriteJSON(ctx, "message") }()
			select {
			case <-sent:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			select {
			case <-result:
				t.Fatal("local send counted before receipt")
			default:
			}
			close(release)
			err = <-result
			if (err == nil) != (outcome == "ack") || (err != nil && !IsTransportError(err)) || safeToFallback(err) {
				t.Fatalf("wrong receipt verdict: %v", err)
			}
			if outcome == "ack" {
				_, readErr := w.ReadMessage(ctx)
				if websocket.CloseStatus(readErr) != websocket.StatusNormalClosure || !IsTransportError(readErr) {
					t.Fatalf("lost close status: %v", readErr)
				}
			}
		})
	}
}

func TestRustTransportInsecureSocketNeverReceivesRequest(t *testing.T) {
	transportSocket(t, func(*net.UnixConn) { t.Error("untrusted IPC used") })
	if err := os.Chmod(socketPath(), 0666); err != nil {
		t.Fatal(err)
	}
	if _, err := localDial(t.Context()); err != errPeer || safeToFallback(err) {
		t.Fatal("insecure IPC")
	}
}
