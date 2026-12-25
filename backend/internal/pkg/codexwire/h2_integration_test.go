package codexwire

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
)

// TestH2PoolEndToEndTLS runs the whole path — rustls-h2 ClientHello, h2
// negotiation, frames — against a real TLS+h2 server.
func TestH2PoolEndToEndTLS(t *testing.T) {
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor != 2 || r.TLS == nil || r.TLS.Version != tls.VersionTLS13 || r.TLS.NegotiatedProtocol != "h2" {
			t.Error("expected TLS 1.3 with h2 ALPN")
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		fmt.Fprint(w, "data: {\"type\":\"response.completed\"}\n\n")
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()

	profile := tlsfingerprint.BuiltinProfile("rustls-h2")
	p := *profile
	p.RootCAs = x509.NewCertPool()
	p.RootCAs.AddCert(srv.Certificate())
	pool := NewH2Pool(H2Options{Timeout: 10 * time.Second})
	defer pool.CloseAll()

	ordered := []HeaderKV{
		{Name: "chatgpt-account-id", Value: "acct-1"},
		{Name: "authorization", Value: "Bearer tok"},
		{Name: "content-type", Value: "application/json"},
		{Name: "accept", Value: "text/event-stream"},
	}
	resp, err := pool.Do(context.Background(), "POST", srv.URL+"/backend-api/codex/responses",
		ordered, []byte(`{"model":"gpt-5.2-codex","stream":true}`), "", "acct-test", &p)
	if err != nil {
		t.Fatalf("pool.Do: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	if resp.StatusCode != 200 {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	if string(data) != "data: {\"type\":\"response.completed\"}\n\n" {
		t.Fatalf("body = %q", data)
	}

	// Second request must reuse the same h2 connection (stream 3+).
	resp2, err := pool.Do(context.Background(), "POST", srv.URL+"/backend-api/codex/responses",
		ordered, []byte(`{}`), "", "acct-test", &p)
	if err != nil {
		t.Fatalf("second request: %v", err)
	}
	_ = resp2.Body.Close()
	pool.mu.Lock()
	n := len(pool.conns)
	pool.mu.Unlock()
	if n != 1 {
		t.Fatalf("conns = %d, want 1 (multiplexed)", n)
	}
}

func TestCodexTLSRejectsUntrustedAndWrongHostname(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("request reached server after rejected TLS authentication")
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	roots := x509.NewCertPool()
	roots.AddCert(srv.Certificate())
	dial := func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, srv.Listener.Addr().String())
	}
	for _, name := range []string{"openssl36", "rustls-h2", "rustls"} {
		t.Run(name, func(t *testing.T) {
			profile := tlsfingerprint.BuiltinProfile(name)
			profile.RootCAs = x509.NewCertPool()
			conn, err := tlsConn(t.Context(), srv.Listener.Addr().String(), "", profile, dial)
			if conn != nil {
				_ = conn.Close()
			}
			var untrusted x509.UnknownAuthorityError
			if !errors.As(err, &untrusted) {
				t.Fatalf("expected untrusted certificate error, got %v", err)
			}

			profile.RootCAs = roots
			conn, err = tlsConn(t.Context(), "wrong-host.invalid:443", "", profile, dial)
			if conn != nil {
				_ = conn.Close()
			}
			var wrongHost x509.HostnameError
			if !errors.As(err, &wrongHost) {
				t.Fatalf("expected hostname verification error, got %v", err)
			}
		})
	}
}

// TestNativeHTTP1WithSystemRoots exercises the default root loader in a fresh
// process so the suite's cached roots and the host trust store are not involved.
func TestNativeHTTP1WithSystemRoots(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the system roots fixture uses Go's Linux certificate environment")
	}
	const fixtureURL = "CODEXWIRE_TEST_NATIVE_HTTP1_ROOTS_URL"
	const expectTrust = "CODEXWIRE_TEST_NATIVE_HTTP1_ROOTS_TRUSTED"
	if target := os.Getenv(fixtureURL); target != "" {
		fixture, err := url.Parse(target)
		if err != nil || fixture.Scheme != "https" || !net.ParseIP(fixture.Hostname()).IsLoopback() {
			t.Fatalf("invalid local TLS fixture URL: %q", target)
		}
		resp, err := DoHTTP1(t.Context(), http.MethodGet, target, nil, nil, "", HTTP1Options{TLSProfile: NativeHTTPProfile()})
		if resp != nil {
			defer resp.Body.Close()
		}
		if os.Getenv(expectTrust) == "false" {
			var untrusted x509.UnknownAuthorityError
			if resp != nil || !errors.As(err, &untrusted) {
				t.Fatalf("expected the default root loader to reject the fixture certificate, got %v", err)
			}
			return
		}
		if err != nil {
			t.Fatalf("native HTTP request with default roots: %v", err)
		}
		data, err := io.ReadAll(resp.Body)
		if err != nil || resp.StatusCode != http.StatusOK || string(data) != "ok-h1-system-roots" {
			t.Fatalf("native HTTP response: status = %d, body = %q, read error = %v", resp.StatusCode, data, err)
		}
		return
	}

	var requests atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Proto != "HTTP/1.1" || r.TLS == nil || r.TLS.Version != tls.VersionTLS13 || r.TLS.NegotiatedProtocol != "" {
			t.Error("expected native HTTP/1.1 over TLS 1.3 with no ALPN")
		}
		fmt.Fprint(w, "ok-h1-system-roots")
	}))
	defer srv.Close()

	certFile := filepath.Join(t.TempDir(), "roots.pem")
	emptyDir := t.TempDir()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name    string
		trusted string
		pem     []byte
	}{
		{"untrusted", "false", nil},
		{"trusted", "true", pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.WriteFile(certFile, tc.pem, 0o600); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, executable, "-test.run=^TestNativeHTTP1WithSystemRoots$")
			cmd.Env = append(os.Environ(), fixtureURL+"="+srv.URL, expectTrust+"="+tc.trusted,
				"SSL_CERT_FILE="+certFile, "SSL_CERT_DIR="+emptyDir, NativeTLSProfileEnvironment+"=")
			if output, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("native HTTP subprocess: %v\n%s", err, output)
			}
		})
	}
	if got := requests.Load(); got != 1 {
		t.Fatalf("server received %d HTTP requests, want only the trusted request", got)
	}
}

// TestH2PoolH1Fallback verifies that selecting HTTP/1.1 via ALPN causes
// fallback to raw HTTP/1.1 on the same TLS connection.
func TestH2PoolH1Fallback(t *testing.T) {
	var connections atomic.Int32
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Proto != "HTTP/1.1" || r.TLS == nil || r.TLS.Version != tls.VersionTLS12 || r.TLS.NegotiatedProtocol != "http/1.1" {
			t.Error("expected TLS 1.2 with HTTP/1.1 ALPN on fallback")
		}
		fmt.Fprint(w, "ok-h1")
	}))
	srv.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			connections.Add(1)
		}
	}
	srv.TLS = &tls.Config{
		MinVersion: tls.VersionTLS12,
		MaxVersion: tls.VersionTLS12,
		NextProtos: []string{"http/1.1"},
	}
	srv.StartTLS()
	defer srv.Close()

	profile := tlsfingerprint.BuiltinProfile("rustls-h2")
	p := *profile
	p.RootCAs = x509.NewCertPool()
	p.RootCAs.AddCert(srv.Certificate())
	pool := NewH2Pool(H2Options{Timeout: 10 * time.Second})
	defer pool.CloseAll()

	resp, err := pool.Do(t.Context(), "POST", srv.URL+"/responses",
		nil, []byte(`{}`), "", "acct-h1", &p)
	if err != nil {
		t.Fatalf("pool.Do h1 fallback: %v", err)
	}
	data, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil || resp.StatusCode != http.StatusOK || string(data) != "ok-h1" {
		t.Fatalf("fallback response: status = %d, body = %q, read error = %v", resp.StatusCode, data, err)
	}
	if got := connections.Load(); got != 1 {
		t.Fatalf("fallback used %d TCP connections, want one", got)
	}
}
