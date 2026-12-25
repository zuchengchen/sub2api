//go:build rustintegration && linux

package codextransport

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/coder/websocket"
)

const rustTestDeadline = 8 * time.Second

// The integration target deliberately fails without an explicit release binary.
// It never contacts a system service or inherits a proxy, credential or CA path.
func startRustIntegration(t *testing.T, ca []byte) func() {
	t.Helper()
	return startRustIntegrationWithTrust(t, ca, false)
}

func startRustIntegrationWithTrust(t *testing.T, ca []byte, nativeCA bool) func() {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "cdx-ipc-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	t.Setenv(RolloutEnv, "")
	return launchRustIntegration(t, dir, ca, nativeCA)
}

// Only the child created here can be signaled. A restart uses the same private
// socket path so that the real Rust stale-socket cleanup is exercised.
func launchRustIntegration(t *testing.T, dir string, ca []byte, nativeCA bool) func() {
	t.Helper()
	bin := os.Getenv("SUB2API_CODEX_RUST_TEST_BIN")
	if !filepath.IsAbs(bin) {
		t.Fatal("set SUB2API_CODEX_RUST_TEST_BIN to the absolute path of the built Rust executable")
	}
	socket := filepath.Join(dir, "s")
	_, statErr := os.Lstat(socket)
	t.Setenv("SUB2API_CODEX_RUST_SOCKET", socket)
	cmd := exec.Command(bin)
	cmd.Dir = dir
	cmd.Env = []string{"SUB2API_CODEX_RUST_SOCKET=" + socket, "SUB2API_CODEX_RUST_LOOPBACK_ONLY=1"}
	if ca != nil {
		path := filepath.Join(dir, "test.pem")
		if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ca}), 0o600); err != nil {
			t.Fatal(err)
		}
		if nativeCA {
			// Exercise the native root loader without modifying host trust.
			cmd.Env = append(cmd.Env, "SSL_CERT_DIR="+dir)
		} else {
			cmd.Env = append(cmd.Env, "CODEX_CA_CERTIFICATE="+path)
		}
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait(); close(exited) }()
	reaped := false
	kill := func() {
		t.Helper()
		if err := cmd.Process.Kill(); err != nil {
			t.Fatal(err)
		}
		select {
		case err := <-exited:
			reaped = true
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ProcessState.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
				t.Fatalf("expected SIGKILL for the test worker: %v", err)
			}
		case <-time.After(rustTestDeadline):
			t.Fatal("worker was not reaped after SIGKILL")
		}
	}
	t.Cleanup(func() {
		if reaped {
			return
		}
		_ = cmd.Process.Signal(syscall.SIGTERM)
		select {
		case err := <-exited:
			if err != nil {
				t.Errorf("worker exit: %v", err)
			}
		case <-time.After(rustTestDeadline):
			_ = cmd.Process.Kill()
			<-exited
			t.Error("worker did not drain")
		}
	})
	deadline := time.After(rustTestDeadline)
	for {
		select {
		case <-deadline:
			t.Fatal("worker socket not ready")
		case err := <-exited:
			t.Fatalf("worker exited during startup: %v", err)
		case <-time.After(10 * time.Millisecond):
			if info, err := os.Stat(socket); err == nil && info.Mode()&os.ModeSocket != 0 && info.Mode().Perm() == 0o600 {
				ctx, cancel := context.WithTimeout(t.Context(), rustTestDeadline)
				_, h, err := send(ctx, Request{Op: "health", TimeoutMS: 2000}, nil)
				cancel()
				if err == errUnavailable && statErr == nil {
					// A killed worker leaves a socket until the replacement binds.
					continue
				}
				if err != nil || h.V != ipcVersion || h.Status != 200 || h.Protocol != "ipc/1" || h.Version != "0.180.0" || h.Build == "" {
					t.Fatalf("health handshake mismatch: %v", err)
				}
				return kill
			}
		}
	}
}

type rustHealth struct {
	HTTP   *uint64 `json:"active_http"`
	WS     *uint64 `json:"active_ws"`
	Queued *uint64 `json:"queued"`
	RSS    *uint64 `json:"resident_bytes"`
	FDs    *uint64 `json:"fd_count"`
}

func expectRustActive(t *testing.T, httpCount, wsCount uint64) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), rustTestDeadline)
	defer cancel()
	// Probe the wire separately from send, so an absent zero-valued field
	// cannot be mistaken for proof of resource reclamation.
	for {
		c, err := localDial(ctx)
		if err != nil {
			t.Fatal(err)
		}
		end, _ := ctx.Deadline()
		_ = c.SetDeadline(end)
		if err = writeFrame(c, 'Q', []byte(`{"v":1,"op":"health"}`)); err != nil {
			c.Close()
			t.Fatal(err)
		}
		tag, b, err := readFrame(c, maxHeaders)
		c.Close()
		var h rustHealth
		if err != nil || tag != 'H' || json.Unmarshal(b, &h) != nil || h.HTTP == nil || h.WS == nil || h.Queued == nil ||
			h.RSS == nil || *h.RSS == 0 || h.FDs == nil || *h.FDs == 0 {
			t.Fatal("missing worker resource fields")
		}
		if *h.HTTP == httpCount && *h.WS == wsCount && *h.Queued == 0 {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("worker active HTTP=%d WS=%d queued=%d", *h.HTTP, *h.WS, *h.Queued)
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func rustTestServer(t *testing.T, h http.HandlerFunc, h2 bool) (*httptest.Server, []byte) {
	t.Helper()
	// httptest's default certificate has CA=true, so rustls correctly
	// refuses it as an end entity. Build a short-lived CA and server pair.
	key := func() *ecdsa.PrivateKey {
		k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		return k
	}
	caKey, serverKey := key(), key()
	ca := &x509.Certificate{
		SerialNumber: big.NewInt(1), NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		BasicConstraintsValid: true, IsCA: true, KeyUsage: x509.KeyUsageCertSign,
	}
	ca.Subject.CommonName = "ephemeral test CA"
	leaf := &x509.Certificate{
		SerialNumber: big.NewInt(2), NotBefore: ca.NotBefore, NotAfter: ca.NotAfter,
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1), net.IPv6loopback},
	}
	rootDER, err := x509.CreateCertificate(rand.Reader, ca, ca, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leaf, ca, &serverKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(h)
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{leafDER}, PrivateKey: serverKey}}, MinVersion: tls.VersionTLS12}
	srv.EnableHTTP2 = h2
	srv.Config.ErrorLog = log.New(io.Discard, "", 0)
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv, rootDER
}

const rustIntegrationMacUserAgent = "codex-tui/0.180.0 (Mac OS 15.1.0; arm64) unknown (codex-tui; 0.180.0)"

func rustTestRequest(url string) Request {
	return Request{URL: url, Method: http.MethodPost, TimeoutMS: 5000, Headers: [][2]string{
		{"version", Version}, {"authorization", "Bearer synthetic-test"},
		{"user-agent", rustIntegrationMacUserAgent},
	}}
}

func TestRustIntegrationHTTPStreamingAndCancellation(t *testing.T) {
	for _, tc := range []struct {
		name     string
		alpn     string
		nativeCA bool
	}{
		{name: "http1_custom_ca", alpn: "http/1.1"},
		{name: "http2_custom_ca", alpn: "h2"},
		{name: "http1_native_ca_directory", nativeCA: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h2 := tc.alpn == "h2"
			var calls atomic.Int32
			allowFinal := make(chan struct{})
			canceled := make(chan struct{})
			srv, root := rustTestServer(t, func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if r.TLS == nil || r.TLS.Version != tls.VersionTLS13 || r.TLS.NegotiatedProtocol != tc.alpn {
					t.Errorf("expected TLS 1.3 with ALPN %q", tc.alpn)
				}
				data, err := io.ReadAll(r.Body)
				if err != nil || r.Method != "POST" || r.Header.Get("Version") != "0.180.0" || r.Header.Get("Authorization") != "Bearer synthetic-test" ||
					r.UserAgent() != rustIntegrationMacUserAgent ||
					string(data) != "body" || r.ContentLength != 4 || (r.ProtoMajor == 2) != h2 {
					t.Error("HTTP request metadata or body changed")
					w.WriteHeader(400)
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				w.Header().Add("X-Fixture", "one")
				w.Header().Add("X-Fixture", "two")
				_, _ = io.WriteString(w, "data: first\n\n")
				w.(http.Flusher).Flush()
				if r.URL.Path == "/cancel" {
					select {
					case <-r.Context().Done():
						close(canceled)
					case <-time.After(rustTestDeadline):
						t.Error("upstream request was not canceled")
					}
					return
				}
				select {
				case <-allowFinal:
					_, _ = io.WriteString(w, "data: [DONE]\n\n")
				case <-r.Context().Done():
				case <-time.After(rustTestDeadline):
					t.Error("first SSE chunk was buffered")
				}
			}, h2)
			startRustIntegrationWithTrust(t, root, tc.nativeCA)
			expectRustActive(t, 0, 0)
			for _, path := range []string{"/complete", "/cancel"} {
				ctx, cancel := context.WithTimeout(t.Context(), rustTestDeadline)
				defer cancel()
				q := rustTestRequest(srv.URL + path)
				if h2 {
					q.Scope = Scope(10, http.Header{})
				}
				resp, err := OpenHTTP(ctx, q, []byte("body"))
				if err != nil {
					t.Fatal(err)
				}
				defer resp.Body.Close()
				if resp.StatusCode != 200 || (resp.ProtoMajor == 2) != h2 || resp.Header.Get("Content-Type") != "text/event-stream" ||
					strings.Join(resp.Header.Values("X-Fixture"), ",") != "one,two" {
					t.Fatal("bad response metadata")
				}
				first := make([]byte, len("data: first\n\n"))
				if _, err := io.ReadFull(resp.Body, first); err != nil || string(first) != "data: first\n\n" {
					t.Fatalf("first SSE event: %v", err)
				}
				expectRustActive(t, 1, 0)
				if path == "/complete" {
					close(allowFinal)
					tail, err := io.ReadAll(resp.Body)
					if err != nil || string(tail) != "data: [DONE]\n\n" {
						t.Fatalf("SSE completion: %v", err)
					}
				} else {
					cancel()
					if _, err := io.ReadAll(resp.Body); !errors.Is(err, context.Canceled) {
						t.Fatalf("canceled read: %v", err)
					}
					select {
					case <-canceled:
					case <-time.After(rustTestDeadline):
						t.Fatal("upstream still active after cancel")
					}
				}
				expectRustActive(t, 0, 0)
			}
			if calls.Load() != 2 {
				t.Fatalf("request count %d", calls.Load())
			}
		})
	}
}

func TestRustIntegrationWSMessagesAndClose(t *testing.T) {
	for _, compress := range []bool{false, true} {
		t.Run(fmt.Sprintf("compress=%t", compress), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), rustTestDeadline)
			defer cancel()
			outgoing := append(bytes.Repeat([]byte{'x'}, (1<<20)-1), []byte("界")...)
			srv, root := rustTestServer(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.Header.Get("Authorization") != "Bearer synthetic-test" ||
					r.Header.Get("version") != "0.180.0" || r.UserAgent() != rustIntegrationMacUserAgent ||
					strings.Contains(r.Header.Get("Sec-WebSocket-Extensions"), "permessage-deflate") != compress {
					t.Error("wrong upgrade metadata")
					w.WriteHeader(400)
					return
				}
				if r.TLS == nil || r.TLS.Version != tls.VersionTLS13 || r.TLS.NegotiatedProtocol != "" {
					t.Error("expected WebSocket TLS 1.3 with no ALPN")
				}
				opts := &websocket.AcceptOptions{}
				if compress {
					opts.CompressionMode = websocket.CompressionNoContextTakeover
				}
				c, err := websocket.Accept(w, r, opts)
				if err != nil {
					t.Error(err)
					return
				}
				defer c.CloseNow()
				c.SetReadLimit(2 << 20)
				for _, want := range []websocket.MessageType{websocket.MessageText, websocket.MessageBinary} {
					typ, data, err := c.Read(ctx)
					if err != nil || typ != want || (typ == websocket.MessageText && !bytes.Equal(data, outgoing)) ||
						(typ == websocket.MessageBinary && !bytes.Equal(data, []byte{0, 1, 255})) {
						t.Errorf("bad forwarded WS frame: %v", err)
						return
					}
					if err = c.Write(ctx, typ, []byte("ack")); err != nil {
						t.Error(err)
						return
					}
				}
				_ = c.Close(websocket.StatusNormalClosure, "fixture")
			}, false)
			startRustIntegration(t, root)
			q := rustTestRequest("wss" + strings.TrimPrefix(srv.URL, "https") + "/responses")
			q.Compress = compress
			ws, up, err := OpenWS(ctx, q)
			if err != nil {
				t.Fatal(err)
			}
			defer ws.CloseNow()
			if up.Status != 101 || up.Incomplete || strings.Contains(up.Headers.Get("Sec-WebSocket-Extensions"), "permessage-deflate") != compress {
				t.Fatal("WS upgrade mismatch")
			}
			expectRustActive(t, 0, 1)
			if err := ws.Ping(ctx); err != nil {
				t.Fatal(err)
			}
			for _, typ := range []websocket.MessageType{websocket.MessageText, websocket.MessageBinary} {
				body := outgoing
				if typ == websocket.MessageBinary {
					body = []byte{0, 1, 255}
				}
				if err = ws.WriteFrame(ctx, typ, body); err != nil {
					t.Fatal(err)
				}
				got, data, err := ws.ReadFrame(ctx)
				if err != nil || got != typ || string(data) != "ack" {
					t.Fatalf("WS read: %v", err)
				}
			}
			_, err = ws.ReadMessage(ctx)
			if websocket.CloseStatus(err) != websocket.StatusNormalClosure {
				t.Fatalf("WS termination: %v", err)
			}
			expectRustActive(t, 0, 0)
		})
	}
}

func TestRustIntegrationHTTPAndWSFailures(t *testing.T) {
	var calls atomic.Int32
	srv, root := rustTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("X-Trace-Id", "fixture")
		if r.URL.Path == "/truncated" {
			w.Header().Set("Content-Length", "100")
		}
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, "edge")
		w.(http.Flusher).Flush()
		_, _ = io.WriteString(w, " blocked")
	}, false)
	startRustIntegration(t, root)
	for _, truncated := range []bool{false, true} {
		path := "/denied"
		if truncated {
			path = "/truncated"
		}
		ctx, cancel := context.WithTimeout(t.Context(), rustTestDeadline)
		defer cancel()
		q := rustTestRequest(srv.URL + path)
		res, err := OpenHTTP(ctx, q, nil)
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(res.Body)
		res.Body.Close()
		if res.StatusCode != 403 || res.Header.Get("X-Trace-ID") != "fixture" || string(body) != "edge blocked" ||
			(err != nil) != truncated || safeToFallback(err) {
			t.Fatalf("incorrect HTTP rejection, truncated=%t, err=%v", truncated, err)
		}
		q.URL = "wss" + strings.TrimPrefix(q.URL, "https")
		ws, up, err := OpenWS(ctx, q)
		if ws != nil || err == nil || safeToFallback(err) || up.Status != 403 || up.Headers.Get("X-Trace-ID") != "fixture" ||
			up.Incomplete != truncated || (!truncated && string(up.Body) != "edge blocked") {
			t.Fatalf("incorrect WS rejection, truncated=%t, err=%v", truncated, err)
		}
	}
	expectRustActive(t, 0, 0)
	if calls.Load() != 4 {
		t.Fatalf("unexpected retry, calls=%d", calls.Load())
	}
}

func TestRustIntegrationUntrustedCertificate(t *testing.T) {
	var calls atomic.Int32
	srv, _ := rustTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(204)
	}, false)
	startRustIntegration(t, nil)
	ctx, cancel := context.WithTimeout(t.Context(), rustTestDeadline)
	defer cancel()
	_, httpErr := OpenHTTP(ctx, rustTestRequest(srv.URL), nil)
	_, _, wsErr := OpenWS(ctx, rustTestRequest("wss"+strings.TrimPrefix(srv.URL, "https")))
	for _, err := range []error{httpErr, wsErr} {
		var failure *transportError
		if !errors.As(err, &failure) || failure.code != "tls" || safeToFallback(err) {
			t.Fatalf("expected terminal TLS error, got %v", err)
		}
	}
	if calls.Load() != 0 {
		t.Fatal("credentials reached untrusted peer")
	}
	expectRustActive(t, 0, 0)
}

func TestRustIntegrationProxyTunnelAndRefusal(t *testing.T) {
	var calls, connects atomic.Int32
	srv, root := rustTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Header.Get("Proxy-Authorization") != "" || r.Header.Get("Authorization") != "Bearer synthetic-test" {
			t.Error("credential scope mismatch at origin")
		}
		w.WriteHeader(204)
	}, false)
	startRustIntegration(t, root)
	target := srv.Listener.Addr().String()
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "CONNECT" || r.Host != target || r.Header.Get("Authorization") != "" || r.Header.Get("Proxy-Authorization") != "Basic dTpw" {
			t.Error("wrong CONNECT authority or credentials")
			w.WriteHeader(400)
			return
		}
		if connects.Add(1) > 1 {
			w.WriteHeader(407)
			return
		}
		upstream, err := net.DialTimeout("tcp", target, rustTestDeadline)
		if err != nil {
			t.Error(err)
			return
		}
		defer upstream.Close()
		client, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer client.Close()
		_ = client.SetDeadline(time.Now().Add(rustTestDeadline))
		_ = upstream.SetDeadline(time.Now().Add(rustTestDeadline))
		if _, err = io.WriteString(client, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
			t.Error(err)
			return
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			_, _ = io.Copy(upstream, client)
			_ = upstream.Close()
		}()
		_, _ = io.Copy(client, upstream)
		_ = client.Close()
		<-done
	}))
	defer proxy.Close()
	ctx, cancel := context.WithTimeout(t.Context(), rustTestDeadline)
	defer cancel()
	q := rustTestRequest(srv.URL)
	q.Proxy = "http://u:p@" + proxy.Listener.Addr().String()
	res, err := OpenHTTP(ctx, q, nil)
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(res.Body)
	res.Body.Close()
	if err != nil || res.StatusCode != 204 || len(data) != 0 {
		t.Fatal("tunneled response mismatch")
	}
	_, err = OpenHTTP(ctx, q, nil)
	var failure *transportError
	if !errors.As(err, &failure) || failure.code != "proxy" || safeToFallback(err) || calls.Load() != 1 || connects.Load() != 2 {
		t.Fatalf("proxy refusal triggered unexpected routing, err=%v", err)
	}
	expectRustActive(t, 0, 0)
}

func TestRustIntegrationCancelPendingWSUpgrade(t *testing.T) {
	var calls atomic.Int32
	arrived := make(chan struct{})
	canceled := make(chan struct{})
	srv, root := rustTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) != 1 {
			t.Error("canceled WS request replayed")
			return
		}
		close(arrived)
		select {
		case <-r.Context().Done():
			close(canceled)
		case <-time.After(rustTestDeadline):
			t.Error("abandoned upgrade left upstream socket open")
		}
	}, false)
	startRustIntegration(t, root)
	ctx, cancel := context.WithTimeout(t.Context(), rustTestDeadline)
	defer cancel()
	result := make(chan error, 1)
	go func() {
		ws, _, err := OpenWS(ctx, rustTestRequest("wss"+strings.TrimPrefix(srv.URL, "https")))
		if ws != nil {
			_ = ws.CloseNow()
		}
		result <- err
	}()
	select {
	case <-arrived:
	case err := <-result:
		t.Fatalf("unexpected early WS exit: %v", err)
	case <-ctx.Done():
		t.Fatal("upstream WS upgrade missing")
	}
	expectRustActive(t, 0, 1)
	cancel()
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) || safeToFallback(err) {
			t.Fatalf("canceled upgrade: %v", err)
		}
	case <-time.After(rustTestDeadline):
		t.Fatal("Go request did not cancel")
	}
	select {
	case <-canceled:
	case <-time.After(rustTestDeadline):
		t.Fatal("Rust request did not cancel")
	}
	expectRustActive(t, 0, 0)
}
