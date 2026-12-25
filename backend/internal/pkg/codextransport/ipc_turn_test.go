//go:build linux

package codextransport

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

const turnData = "data: {\"type\":\"response.completed\"}\n\n"
const turnFinal = "F\x00\x00\x00\x00"

func turnRequest() Request {
	return Request{Op: "http", Method: http.MethodPost, URL: "https://chatgpt.com/backend-api/codex/responses", Scope: "turn-h1-v1:" + strings.Repeat("ab12", 16)}
}

func TestTurnIPCEligibility(t *testing.T) {
	req := turnRequest()
	head := response{Status: 200, Protocol: "HTTP/1.1"}
	headers := http.Header{"Content-Type": {"text/event-stream; charset=utf-8"}}
	if !turnEligible(req, head, headers) || TurnCompletion(nil) != nil || TurnCompletion(&http.Response{Body: http.NoBody}) != nil {
		t.Fatal("incorrect turn eligibility")
	}
	for name, change := range map[string]func(*Request, *response, http.Header){
		"wrong op":       func(r *Request, _ *response, _ http.Header) { r.Op = "ws" },
		"no scope":       func(r *Request, _ *response, _ http.Header) { r.Scope = "" },
		"ordinary scope": func(r *Request, _ *response, _ http.Header) { r.Scope = strings.Repeat("0", 64) },
		"upper hex":      func(r *Request, _ *response, _ http.Header) { r.Scope = "turn-h1-v1:" + strings.Repeat("A", 64) },
		"invalid hex":    func(r *Request, _ *response, _ http.Header) { r.Scope = "turn-h1-v1:" + strings.Repeat("g", 64) },
		"scope prefix":   func(r *Request, _ *response, _ http.Header) { r.Scope = "user" + r.Scope },
		"short scope":    func(r *Request, _ *response, _ http.Header) { r.Scope = r.Scope[:len(r.Scope)-1] },
		"long scope":     func(r *Request, _ *response, _ http.Header) { r.Scope += "0" },
		"query":          func(r *Request, _ *response, _ http.Header) { r.URL += "?x=y" },
		"compact":        func(r *Request, _ *response, _ http.Header) { r.URL += "/compact" },
		"method":         func(r *Request, _ *response, _ http.Header) { r.Method = "GET" },
		"request close": func(r *Request, _ *response, _ http.Header) {
			r.Headers = [][2]string{{"connection", "keep-alive, CLOSE"}}
		},
		"response close": func(_ *Request, _ *response, h http.Header) {
			h.Add("Connection", "keep-alive")
			h.Add("Connection", "Close")
		},
		"trailer":           func(_ *Request, _ *response, h http.Header) { h.Add("Trailer", "X-Extra") },
		"upgrade":           func(_ *Request, _ *response, h http.Header) { h.Add("Upgrade", "h2c") },
		"unknown keepalive": func(_ *Request, _ *response, h http.Header) { h.Add("Connection", "other") },
		"response gzip":     func(_ *Request, _ *response, h http.Header) { h.Add("Content-Encoding", "gzip") },
		"response identity": func(_ *Request, _ *response, h http.Header) { h.Add("Content-Encoding", "identity") },
		"missing media":     func(_ *Request, _ *response, h http.Header) { h.Del("Content-Type") },
		"not SSE":           func(_ *Request, _ *response, h http.Header) { h.Set("Content-Type", "text/event-streams") },
		"duplicate media":   func(_ *Request, _ *response, h http.Header) { h.Add("Content-Type", "text/event-stream") },
		"malformed media":   func(_ *Request, _ *response, h http.Header) { h.Set("Content-Type", "text/event-stream; charset") },
		"401":               func(_ *Request, h *response, _ http.Header) { h.Status = 401 },
		"partial":           func(_ *Request, h *response, _ http.Header) { h.Status = 206 },
		"h2":                func(_ *Request, h *response, _ http.Header) { h.Protocol = "HTTP/2.0" },
	} {
		r, h, hdr := req, head, headers.Clone()
		change(&r, &h, hdr)
		if turnEligible(r, h, hdr) {
			t.Errorf("unexpected eligible response: %s", name)
		}
	}
}

// An EOF proof comes from the worker's half-close. Reject an incomplete or
// duplicate ACK, any trailing byte, and any timeout waiting for client close.
func turnExchange(t *testing.T, ctx context.Context, req Request, tail string, halfClose bool, release <-chan struct{}) (*http.Response, <-chan []byte) {
	t.Helper()
	result := make(chan []byte, 1)
	transportSocket(t, func(c *net.UnixConn) {
		defer close(result)
		head := strings.Replace(goodHead, `"headers":[]`, `"headers":[["content-type","text/event-stream; charset=utf-8"]]`, 1)
		if writeFrame(c, 'H', []byte(head)) != nil || writeFrame(c, 'D', []byte(turnData)) != nil {
			t.Error("missing turn response")
			return
		}
		if release != nil {
			select {
			case <-release:
			case <-t.Context().Done():
				return
			}
		}
		if tail != "" {
			_, _ = c.Write([]byte(tail))
		}
		if halfClose {
			_ = c.CloseWrite()
		}
		data, err := io.ReadAll(io.LimitReader(c, 6))
		var ne net.Error
		if errors.As(err, &ne) && ne.Timeout() {
			t.Error("worker did not see IPC close")
		}
		result <- data
	})
	resp, err := OpenHTTP(ctx, req, []byte("{}"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	return resp, result
}

func readTurnData(t *testing.T, resp *http.Response) {
	t.Helper()
	buf := make([]byte, len(turnData))
	if _, err := io.ReadFull(resp.Body, buf); err != nil || string(buf) != turnData {
		t.Fatalf("turn payload changed: %v", err)
	}
}

func expectTurnAck(t *testing.T, result <-chan []byte, ok bool, before int64) {
	t.Helper()
	var want []byte
	if ok {
		want = []byte{'K', 0, 0, 0, 0}
	}
	select {
	case got, open := <-result:
		if !open || !bytes.Equal(got, want) {
			t.Fatalf("unexpected worker receipt length %d, want %d", len(got), len(want))
		}
	case <-time.After(2 * time.Second):
		t.Fatal("turn socket not released")
	}
	deadline := time.Now().Add(time.Second)
	for stats.inflight.Load() != before && time.Now().Before(deadline) {
		runtime.Gosched()
	}
	if stats.inflight.Load() != before {
		t.Fatal("turn transaction not released")
	}
}

func TestTurnIPCConfirmation(t *testing.T) {
	for _, tc := range []struct {
		name, tail              string
		full, signal, half, ack bool
	}{
		{"explicit F before callback", turnFinal, true, true, true, true},
		{"Close confirms final frame", turnFinal, false, true, true, true},
		{"no application completion", turnFinal, true, false, true, false},
		{"early Close", turnFinal, false, false, true, false},
		{"bare EOF", "", false, true, true, false},
		{"short final frame", "F\x00", false, true, true, false},
		{"nonempty F", "F\x00\x00\x00\x01z", false, true, true, false},
		{"oversized declaration", "D\xff\xff\xff\xff", false, true, true, false},
		{"extra data frame", "D\x00\x00\x00\x01x" + turnFinal, false, true, true, false},
		{"late transport failure", "E\x00\x00\x00\x02{}", false, true, true, false},
		{"extra after F", turnFinal + "!", false, true, true, false},
		{"extra after read F", turnFinal + turnFinal, true, true, true, false},
		{"no half-close", turnFinal, true, true, false, false},
		{"worker stalls before F", "", false, true, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			before := stats.inflight.Load()
			resp, result := turnExchange(t, ctx, turnRequest(), tc.tail, tc.half, nil)
			confirm := TurnCompletion(resp)
			if confirm == nil {
				t.Fatal("missing callback")
			}
			readTurnData(t, resp)
			if tc.full {
				if n, err := resp.Body.Read(make([]byte, 1)); n != 0 || err != io.EOF {
					t.Fatalf("missing F: %v", err)
				}
			}
			if tc.signal {
				confirm()
				confirm()
			}
			if err := resp.Body.Close(); err != nil {
				t.Fatal(err)
			}
			cancel()
			confirm()
			_ = resp.Body.Close()
			expectTurnAck(t, result, tc.ack, before)
		})
	}
}

func TestTurnIPCRejectsBufferedOrLateData(t *testing.T) {
	for _, scenario := range []string{"buffered", "more data", "cancelled", "read error", "no scope", "premature callback"} {
		t.Run(scenario, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			before := stats.inflight.Load()
			req, tail := turnRequest(), turnFinal
			switch scenario {
			case "no scope":
				req.Scope = ""
			case "more data":
				tail = "D\x00\x00\x00\x01!" + tail
			case "read error":
				tail = ""
			}
			resp, result := turnExchange(t, ctx, req, tail, true, nil)
			confirm := TurnCompletion(resp)
			if (confirm == nil) != (scenario == "no scope") {
				t.Fatal("unexpected completion capability")
			}
			if scenario == "premature callback" {
				confirm()
			}
			if scenario == "buffered" {
				if _, err := io.ReadFull(resp.Body, make([]byte, 1)); err != nil {
					t.Fatal(err)
				}
			} else {
				readTurnData(t, resp)
			}
			if scenario != "premature callback" && confirm != nil {
				confirm()
			}
			switch scenario {
			case "cancelled":
				cancel()
			case "read error":
				_, err := io.ReadAll(resp.Body)
				if !IsTransportError(err) || safeToFallback(err) {
					t.Fatalf("unexpected retry classification: %v", err)
				}
			case "more data":
				b, err := io.ReadAll(resp.Body)
				if string(b) != "!" || err != nil {
					t.Fatal("changed caller-visible data")
				}
			}
			_ = resp.Body.Close()
			expectTurnAck(t, result, false, before)
		})
	}
}

func TestTurnIPCCloseDoesNotWaitForWorker(t *testing.T) {
	for _, readF := range []bool{true, false} {
		name := "waiting for F"
		if readF {
			name = "waiting for worker half close"
		}
		t.Run(name, func(t *testing.T) {
			before := stats.inflight.Load()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			release := make(chan struct{})
			done := make(chan []byte, 1)
			transportSocket(t, func(c *net.UnixConn) {
				head := strings.Replace(goodHead, `"headers":[]`, `"headers":[["content-type","text/event-stream"]]`, 1)
				if writeFrame(c, 'H', []byte(head)) != nil || writeFrame(c, 'D', []byte(turnData)) != nil {
					t.Error("response")
					return
				}
				if readF {
					_ = writeFrame(c, 'F', nil)
				}
				select {
				case <-release:
				case <-t.Context().Done():
					return
				}
				if !readF {
					_ = writeFrame(c, 'F', nil)
				}
				_ = c.CloseWrite()
				ack, _ := io.ReadAll(io.LimitReader(c, 6))
				done <- ack
			})
			resp, err := OpenHTTP(ctx, turnRequest(), nil)
			if err != nil {
				t.Fatal(err)
			}
			readTurnData(t, resp)
			if readF {
				if _, err := resp.Body.Read(make([]byte, 1)); err != io.EOF {
					t.Fatalf("F: %v", err)
				}
			}
			confirm := TurnCompletion(resp)
			if confirm == nil {
				t.Fatal("missing turn completion")
			}
			confirm()
			// The worker withholds its last bytes until Close and cancel return.
			if err := resp.Body.Close(); err != nil {
				t.Fatal(err)
			}
			cancel()
			close(release)
			expectTurnAck(t, done, true, before)
		})
	}
}

func TestTurnIPCConcurrentReadAndCloseNeverAcks(t *testing.T) {
	before := stats.inflight.Load()
	release := make(chan struct{})
	resp, result := turnExchange(t, t.Context(), turnRequest(), turnFinal, true, release)
	readTurnData(t, resp)
	confirm := TurnCompletion(resp)
	if confirm == nil {
		t.Fatal("missing completion")
	}
	confirm()
	reader := make(chan error, 1)
	go func() { _, err := resp.Body.Read(make([]byte, 1)); reader <- err }()
	s := resp.Body.(*turnStream)
	deadline := time.Now().Add(2 * time.Second)
	for {
		s.mu.Lock()
		reading := s.reading
		s.mu.Unlock()
		if reading {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("reader did not block")
		}
		runtime.Gosched()
	}
	var wg sync.WaitGroup
	for i := 0; i < 5; i++ {
		wg.Go(func() { confirm(); _ = resp.Body.Close() })
	}
	wg.Wait()
	close(release)
	select {
	case err := <-reader:
		if !IsTransportError(err) || safeToFallback(err) {
			t.Fatalf("read classification: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Close failed to unblock reader")
	}
	expectTurnAck(t, result, false, before)
}

func TestTurnIPCAckFailureKeepsBusinessEOF(t *testing.T) {
	before, streamErrors := stats.inflight.Load(), stats.streamErrors.Load()
	transportSocket(t, func(c *net.UnixConn) {
		head := strings.Replace(goodHead, `"headers":[]`, `"headers":[["content-type","text/event-stream"]]`, 1)
		if err := c.CloseRead(); err != nil {
			t.Error(err)
			return
		}
		if writeFrame(c, 'H', []byte(head)) != nil || writeFrame(c, 'D', []byte(turnData)) != nil || writeFrame(c, 'F', nil) != nil {
			t.Error("response")
		}
	})
	resp, err := OpenHTTP(t.Context(), turnRequest(), nil)
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(resp.Body)
	if err != nil || string(data) != turnData {
		t.Fatal("business data lost")
	}
	confirm := TurnCompletion(resp)
	if confirm == nil {
		t.Fatal("missing completion")
	}
	confirm()
	if err = resp.Body.Close(); err != nil {
		t.Fatal("ack changed closed response")
	}
	deadline := time.Now().Add(time.Second)
	for stats.inflight.Load() != before && time.Now().Before(deadline) {
		runtime.Gosched()
	}
	if stats.inflight.Load() != before || stats.streamErrors.Load() != streamErrors {
		t.Fatal("ack failed to release or changed business outcome")
	}
	if _, err = resp.Body.Read(make([]byte, 1)); err != io.EOF || safeToFallback(err) {
		t.Fatalf("lost terminal result: %v", err)
	}
}
