//go:build rustintegration && linux

package repository

import (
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
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/codextransport"
	"github.com/Wei-Shaw/sub2api/internal/pkg/codexwire"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/coder/websocket"
	"github.com/gin-gonic/gin"
	"github.com/imroc/req/v3"
	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

const auxRustDeadline = 8 * time.Second

// The integration target deliberately fails without an explicit release binary.
// It never contacts a system service or inherits a proxy, credential or CA path.
func startAuxRustWorker(t *testing.T, ca []byte) func() {
	t.Helper()
	bin := os.Getenv("SUB2API_CODEX_RUST_TEST_BIN")
	if !filepath.IsAbs(bin) {
		t.Fatal("set SUB2API_CODEX_RUST_TEST_BIN to the absolute path of the built Rust executable")
	}
	dir, err := os.MkdirTemp("/tmp", "cdx-ipc-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socket := filepath.Join(dir, "s")
	t.Setenv("SUB2API_CODEX_RUST_SOCKET", socket)
	auxRustPolicy(t, `{"mode":"all"}`)
	cmd := exec.Command(bin)
	cmd.Dir = dir
	cmd.Env = []string{"SUB2API_CODEX_RUST_SOCKET=" + socket, "SUB2API_CODEX_RUST_LOOPBACK_ONLY=1"}
	if ca != nil {
		path := filepath.Join(dir, "test.pem")
		if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ca}), 0o600); err != nil {
			t.Fatal(err)
		}
		cmd.Env = append(cmd.Env, "CODEX_CA_CERTIFICATE="+path)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait(); close(exited) }()
	reaped := false
	kill := func() {
		t.Helper()
		require.NoError(t, cmd.Process.Kill())
		select {
		case err := <-exited:
			reaped = true
			var exit *exec.ExitError
			require.ErrorAs(t, err, &exit)
			require.Equal(t, syscall.SIGKILL, exit.ProcessState.Sys().(syscall.WaitStatus).Signal())
		case <-time.After(auxRustDeadline):
			t.Fatal("worker did not exit on SIGKILL")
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
		case <-time.After(auxRustDeadline):
			_ = cmd.Process.Kill()
			<-exited
			t.Error("worker did not drain")
		}
	})
	deadline := time.After(auxRustDeadline)
	for {
		select {
		case <-deadline:
			t.Fatal("worker socket not ready")
		case err := <-exited:
			t.Fatalf("worker exited during startup: %v", err)
		case <-time.After(10 * time.Millisecond):
			if info, err := os.Stat(socket); err == nil && info.Mode()&os.ModeSocket != 0 && info.Mode().Perm() == 0o600 {
				ctx, cancel := context.WithTimeout(t.Context(), auxRustDeadline)
				defer cancel()
				s := codextransport.Snapshot(ctx)
				require.True(t, s.Healthy)
				require.NotEmpty(t, s.Build)
				require.Equal(t, "0.180.0", s.Version)
				require.Equal(t, "0.180.0", s.Protocol)
				return kill
			}
		}
	}
}

func auxRustTestServer(t *testing.T, h http.HandlerFunc) (*httptest.Server, []byte) {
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
	srv.EnableHTTP2 = false // Hijack supplies the precise post-receipt failure point.
	srv.Config.ErrorLog = log.New(io.Discard, "", 0)
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv, rootDER
}

func auxRustPolicy(t *testing.T, policy string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "policy")
	require.NoError(t, os.WriteFile(path, []byte(policy), 0600))
	t.Setenv(codextransport.RolloutEnv, path)
}

const (
	auxUsage      = "/backend-api/wham/usage"
	auxCredits    = "/backend-api/wham/rate-limit-reset-credits"
	auxModels     = "/backend-api/codex/models"
	auxProbe      = "/backend-api/codex/responses"
	auxGrant      = "/oauth/token"
	auxImage      = "/backend-api/codex/images/generations"
	auxLive       = "/backend-api/codex/realtime/calls"
	auxLiveOld    = "/backend-api/codex/live/rtc_synthetic"
	auxLiveV1     = "/v1/live/rtc_synthetic"
	auxLiveReject = "/v1/live/rtc_declined"
	auxSelected   = `{"mode":"selected","accounts":[11]}`
)

type auxRustCall struct {
	method, path, query, grant string
	header                     http.Header
	tls                        bool
	payload                    []byte
}

type auxRustTrace struct {
	mu    sync.Mutex
	calls []auxRustCall
}

func (tr *auxRustTrace) handle(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "read failed", http.StatusBadRequest)
		return
	}
	call := auxRustCall{method: r.Method, path: r.URL.Path, query: r.URL.RawQuery, header: r.Header.Clone(), tls: r.TLS != nil}
	if call.path == auxProbe || call.path == auxImage || call.path == auxLive {
		call.payload = body
	}
	if call.path == auxGrant {
		call.grant = string(body)
	}
	tr.mu.Lock()
	tr.calls = append(tr.calls, call)
	tr.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	switch call.path {
	case auxGrant:
		// Break the connection only after the entire non-idempotent grant
		// has arrived. A second attempt on either transport must fail the test.
		switch {
		case strings.Contains(call.grant, "drop-synthetic"):
			c, _, err := w.(http.Hijacker).Hijack()
			if err == nil {
				_ = c.Close()
			}
			return
		case strings.Contains(call.grant, "short-synthetic"):
			w.Header().Set("Content-Length", "512")
			_, _ = io.WriteString(w, `{"access_token":"incomplete"`)
			return
		case strings.Contains(call.grant, "denied-synthetic"):
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"error":"invalid_grant"}`)
			return
		}
		var grant map[string]string
		token := "synthetic"
		if json.Unmarshal(body, &grant) == nil {
			token = grant["refresh_token"]
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"access_token": "ok-" + token, "refresh_token": "renewed"})
	case auxUsage:
		_, _ = io.WriteString(w, `{"plan_type":"plus","account_id":"workspace"}`)
	case auxCredits:
		_, _ = io.WriteString(w, `{"available_count":2}`)
	case auxModels:
		_, _ = io.WriteString(w, `{"models":[{"slug":"gpt-6-luna"}]}`)
	case auxImage:
		_, _ = io.WriteString(w, `{"data":[{"b64_json":"aGVsbG8="}]}`)
	case auxLive:
		w.Header().Set("Location", "/v1/live/rtc_synthetic")
		w.Header().Set("Content-Type", "application/sdp")
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, "v=0\r\n")
	case auxLiveReject:
		http.Error(w, "synthetic rejection", http.StatusForbidden)
	case auxLiveOld, auxLiveV1:
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer c.CloseNow()
		ctx, cancel := context.WithTimeout(r.Context(), auxRustDeadline)
		defer cancel()
		for range 2 {
			typ, data, err := c.Read(ctx)
			if err != nil || c.Write(ctx, typ, data) != nil {
				return
			}
		}
		_ = c.Close(websocket.StatusNormalClosure, "fixture")
	case auxProbe:
		w.Header().Set("Content-Type", "text/event-stream")
		if call.header.Get("Content-Encoding") == "zstd" {
			decoder, err := zstd.NewReader(nil, zstd.WithDecoderConcurrency(1))
			if err != nil {
				http.Error(w, "decoder", 500)
				return
			}
			defer decoder.Close()
			body, err = decoder.DecodeAll(body, nil)
			if err != nil {
				http.Error(w, "invalid body", 400)
				return
			}
		}
		if gjson.GetBytes(body, `input.#(type=="compaction_trigger")`).Exists() {
			_, _ = io.WriteString(w, `data: {"type":"response.completed","response":{"id":"resp_test","status":"completed","output":[{"type":"compaction","encrypted_content":"synthetic"}]}}

`)
			return
		}
		_, _ = io.WriteString(w, `data: {"type":"response.output_text.delta","delta":"ok"}

data: {"type":"response.completed","response":{"id":"resp_test","status":"completed","output":[{"role":"assistant","type":"message","content":[{"type":"output_text","text":"ok"}]}]}}

`)
	case auxCredits + "/consume", "/backend-api/accounts/check":
		_, _ = io.WriteString(w, "{}")
	default:
		http.NotFound(w, r)
	}
}

// Compare both ends. RustAttempts alone would also count a failed IPC
// exchange, and a successful mock response could have come from Go.
func (tr *auxRustTrace) check(t *testing.T, before codextransport.Status, rust, goCalls, transportErrors uint64, paths ...string) []auxRustCall {
	t.Helper()
	after := codextransport.Snapshot(t.Context())
	require.True(t, after.Healthy)
	require.Equal(t, before.HTTP.RustAttempts+rust, after.HTTP.RustAttempts)
	require.Equal(t, before.HTTP.RustResponses+rust-transportErrors, after.HTTP.RustResponses)
	require.Equal(t, before.HTTP.TransportErrors+transportErrors, after.HTTP.TransportErrors)
	require.Equal(t, before.HTTP.GoAttempts+goCalls, after.HTTP.GoAttempts)
	require.Equal(t, before.Fallback, after.Fallback)
	require.Equal(t, before.InFlight, after.InFlight)
	tr.mu.Lock()
	defer tr.mu.Unlock()
	calls := tr.calls
	tr.calls = nil
	require.Equal(t, len(paths), len(calls), "unexpected number of auxiliary requests")
	for i, p := range paths {
		require.Equal(t, p, calls[i].path)
		require.Equal(t, rust > 0, calls[i].tls)
	}
	return calls
}

func auxRustAccount(id int64) *service.Account {
	return &service.Account{ID: id, Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth, Status: service.StatusActive, Concurrency: 2,
		Credentials: map[string]any{"access_token": "synthetic", "chatgpt_account_id": "workspace", "expires_at": time.Now().Add(24 * time.Hour).Format(time.RFC3339)},
		Extra:       map[string]any{}}
}

func auxRustRefreshContext(ctx context.Context, id int64) context.Context {
	ctx = service.WithCodexAuxiliaryAccount(ctx, auxRustAccount(id))
	ctx = openai.WithCodexClientUserAgent(ctx, "codex-tui/0.0.0 (Linux; x86_64) xterm (codex-tui; 0.0.0)")
	return openai.WithCodexRefreshReason(ctx, "scheduled")
}

func auxRustCheckUA(t *testing.T, h http.Header) {
	t.Helper()
	require.Contains(t, h.Get("User-Agent"), "0.180.0")
	require.NotContains(t, h.Get("User-Agent"), "0.0.0")
}

func TestRustRepositoryAuxiliary(t *testing.T) {
	for _, name := range []string{codexDeviceClientDisabledEnv, "CODEX_CA_CERTIFICATE", "SSL_CERT_FILE", "HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "http_proxy", "https_proxy", "all_proxy"} {
		t.Setenv(name, "")
	}
	tr := &auxRustTrace{}
	tlsUp, ca := auxRustTestServer(t, tr.handle)
	old := httptest.NewServer(http.HandlerFunc(tr.handle))
	t.Cleanup(old.Close)
	startAuxRustWorker(t, ca)
	oauth := &openaiOAuthService{tokenURL: tlsUp.URL + auxGrant}
	legacy := &openaiOAuthService{tokenURL: old.URL + auxGrant}
	t.Run("authorization-code", func(t *testing.T) {
		before := codextransport.Snapshot(t.Context())
		token, err := oauth.ExchangeCode(t.Context(), "synthetic ~*", "proof", "", "", "")
		require.NoError(t, err)
		require.Equal(t, "ok-synthetic", token.AccessToken)
		c := tr.check(t, before, 1, 0, 0, auxGrant)[0]
		require.Equal(t, "POST", c.method)
		require.Equal(t, "grant_type=authorization_code&client_id="+openai.ClientID+"&code=synthetic+%7E*&redirect_uri="+url.QueryEscape(openai.DefaultRedirectURI)+"&code_verifier=proof", c.grant)
		require.Equal(t, "application/x-www-form-urlencoded", c.header.Get("Content-Type"))
		require.Equal(t, []string{"zstd,gzip"}, c.header.Values("Accept-Encoding"))
		for _, name := range []string{"User-Agent", "Originator", "Version"} {
			require.Empty(t, c.header.Values(name), name)
		}
	})
	t.Run("import", func(t *testing.T) {
		before := codextransport.Snapshot(t.Context())
		token, err := oauth.RefreshToken(service.WithCodexRefreshImport(t.Context(), openai.ClientID), "import-synthetic", "")
		require.NoError(t, err)
		require.Equal(t, "ok-import-synthetic", token.AccessToken)
		c := tr.check(t, before, 1, 0, 0, auxGrant)[0]
		require.Equal(t, "codex-tui/0.180.0 (Mac OS 15.1.0; arm64) unknown (codex-tui; 0.180.0)", c.header.Get("User-Agent"))
		require.Equal(t, "codex-tui", c.header.Get("Originator"))
		require.Empty(t, c.header.Values("Version"))
		require.Equal(t, []string{"zstd,gzip"}, c.header.Values("Accept-Encoding"))
	})
	t.Run("parallel-refresh", func(t *testing.T) {
		auxRustPolicy(t, auxSelected)
		before := codextransport.Snapshot(t.Context())
		ctx := auxRustRefreshContext(t.Context(), 11)
		const n = 4
		var wg sync.WaitGroup
		results := make([]*openai.TokenResponse, n)
		errs := make([]error, n)
		paths := make([]string, n)
		for i := range n {
			paths[i] = auxGrant
			wg.Add(1)
			go func() {
				defer wg.Done()
				results[i], errs[i] = oauth.RefreshToken(ctx, fmt.Sprintf("synthetic-%d", i), "")
			}()
		}
		wg.Wait()
		calls := tr.check(t, before, n, 0, 0, paths...)
		seen := map[string]int{}
		for _, c := range calls {
			require.Equal(t, "POST", c.method)
			auxRustCheckUA(t, c.header)
			require.NotEmpty(t, c.header.Get("Originator"))
			require.Empty(t, c.header.Values("Version"))
			require.Equal(t, []string{"zstd,gzip"}, c.header.Values("Accept-Encoding"))
			var grant map[string]string
			require.NoError(t, json.Unmarshal([]byte(c.grant), &grant))
			require.Equal(t, openai.ClientID, grant["client_id"])
			require.Equal(t, "refresh_token", grant["grant_type"])
			require.Equal(t, "scheduled", grant["refresh_reason"])
			seen[grant["refresh_token"]]++
		}
		for i := range n {
			require.NoError(t, errs[i])
			grant := fmt.Sprintf("synthetic-%d", i)
			require.Equal(t, 1, seen[grant])
			require.Equal(t, "ok-"+grant, results[i].AccessToken)
		}
	})
	for _, grant := range []string{"login", "refresh"} {
		for _, failure := range []string{"drop", "short", "denied"} {
			t.Run(grant+"-"+failure, func(t *testing.T) {
				before := codextransport.Snapshot(t.Context())
				var token *openai.TokenResponse
				var err error
				if grant == "login" {
					token, err = oauth.ExchangeCode(t.Context(), failure+"-synthetic", "proof", "", "", "")
				} else {
					token, err = oauth.RefreshToken(auxRustRefreshContext(t.Context(), 11), failure+"-synthetic", "")
				}
				require.Nil(t, token)
				var transportErrors uint64
				if failure == "denied" {
					require.Error(t, err)
					require.NotErrorIs(t, err, service.ErrCodexOAuthDeliveryUnknown)
					if grant == "refresh" {
						var rejected *openai.RefreshTokenError
						require.ErrorAs(t, err, &rejected)
					}
				} else {
					require.ErrorIs(t, err, service.ErrCodexOAuthDeliveryUnknown)
					if failure == "drop" {
						transportErrors = 1
					}
				}
				tr.check(t, before, 1, 0, transportErrors, auxGrant)
			})
		}
	}

	t.Run("usage-and-reset-credits", func(t *testing.T) {
		auxRustPolicy(t, auxSelected)
		before := codextransport.Snapshot(t.Context())
		store := &auxRustStore{account: auxRustAccount(11)}
		factory := func(proxy string) (*req.Client, error) {
			if proxy != "" {
				return nil, errors.New("unexpected proxy")
			}
			client, err := newCodexDeviceReqClient("", auxRustDeadline)
			if err != nil {
				return nil, err
			}
			client.GetTransport().WrapRoundTripFunc(func(rt http.RoundTripper) req.HttpRoundTripFunc {
				return func(r *http.Request) (*http.Response, error) {
					local, err := auxRustLoopback(r, tlsUp)
					if err != nil {
						return nil, err
					}
					return rt.RoundTrip(local)
				}
			})
			return client, nil
		}
		q := service.NewOpenAIQuotaService(store, nil, service.NewOpenAITokenProvider(store, nil, nil), factory, nil)
		usage, err := q.QueryUsage(t.Context(), 11)
		require.NoError(t, err)
		require.Equal(t, "plus", usage.PlanType)
		require.NotNil(t, usage.RateLimitResetCredits)
		require.EqualValues(t, 2, usage.RateLimitResetCredits.AvailableCount)
		for _, c := range tr.check(t, before, 2, 0, 0, auxUsage, auxCredits) {
			require.Equal(t, "GET", c.method)
			auxRustCheckUA(t, c.header)
			require.Equal(t, "Bearer synthetic", c.header.Get("Authorization"))
			require.Equal(t, "workspace", c.header.Get("ChatGPT-Account-Id"))
			require.Equal(t, []string{"zstd,gzip"}, c.header.Values("Accept-Encoding"))
			require.Empty(t, c.header.Values("Version"))
		}
	})
	for _, mode := range []string{"models", "connection", "image", service.AccountTestModeCompact} {
		t.Run(mode, func(t *testing.T) {
			t.Cleanup(func() {
				tr.mu.Lock()
				defer tr.mu.Unlock()
				if len(tr.calls) != 0 {
					t.Errorf("%d unverified upstream requests", len(tr.calls))
				}
				tr.calls = nil
			})
			auxRustPolicy(t, auxSelected)
			before := codextransport.Snapshot(t.Context())
			store := &auxRustStore{account: auxRustAccount(11)}
			cfg := &config.Config{}
			cfg.Gateway.OpenAIWS.ExactFidelityEnabled = true
			cfg.Gateway.OpenAIRequestCompressionEnabled = true
			up := &auxRustProbeUpstream{inner: NewHTTPUpstream(cfg), server: tlsUp}
			svc := service.NewAccountTestService(store, nil, nil, up, cfg, nil)
			path := auxProbe
			if mode == "models" {
				path = auxModels
				models, err := svc.FetchUpstreamSupportedModels(t.Context(), store.account)
				require.NoError(t, err)
				require.Equal(t, []string{"gpt-6-luna"}, models)
			} else {
				out := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(out)
				c.Request = httptest.NewRequestWithContext(t.Context(), "POST", "/test", nil)
				model := openai.DefaultTestModel
				if mode == "image" {
					model = "gpt-image-2"
					path = auxImage
				}
				require.NoError(t, svc.TestAccountConnection(c, 11, model, "synthetic", mode))
				if mode == "image" {
					require.Contains(t, out.Body.String(), `"type":"image"`)
				}
				require.Contains(t, out.Body.String(), "test_complete")
				if mode == service.AccountTestModeCompact {
					require.Contains(t, out.Body.String(), "Compact probe succeeded")
				}
			}
			c := tr.check(t, before, 1, 0, 0, path)[0]
			auxRustCheckUA(t, c.header)
			require.Equal(t, "0.180.0", c.header.Get("Version"))
			require.NotEmpty(t, c.header.Get("Originator"))
			require.Equal(t, "Bearer synthetic", c.header.Get("Authorization"))
			require.Equal(t, "workspace", c.header.Get("ChatGPT-Account-Id"))
			if mode == "models" {
				require.Equal(t, "GET", c.method)
				q, err := url.ParseQuery(c.query)
				require.NoError(t, err)
				require.Equal(t, []string{"0.180.0"}, q["client_version"])
			} else {
				require.Equal(t, "POST", c.method)
				body := c.payload
				if c.header.Get("Content-Encoding") == "zstd" {
					decoder, err := zstd.NewReader(nil, zstd.WithDecoderConcurrency(1))
					require.NoError(t, err)
					defer decoder.Close()
					body, err = decoder.DecodeAll(body, nil)
					require.NoError(t, err)
				}
				require.True(t, gjson.ValidBytes(body))
				if mode == "image" {
					require.Equal(t, "gpt-image-2", gjson.GetBytes(body, "model").String())
					require.Equal(t, "synthetic", gjson.GetBytes(body, "prompt").String())
				} else {
					require.True(t, gjson.GetBytes(body, "stream").Bool())
					require.Equal(t, mode == service.AccountTestModeCompact, gjson.GetBytes(body, `input.#(type=="compaction_trigger")`).Exists())
				}
			}
		})
	}
	for _, path := range []string{auxLiveOld, auxLiveV1, auxLiveReject} {
		t.Run("live"+path, func(t *testing.T) {
			auxRustPolicy(t, auxSelected)
			tr.live(t, tlsUp, path)
		})
	}
	t.Run("batch-boundaries", func(t *testing.T) {
		auxRustPolicy(t, auxSelected)
		before := codextransport.Snapshot(t.Context())
		_, err := legacy.ExchangeCode(t.Context(), "synthetic", "proof", "", "", "")
		require.NoError(t, err)
		_, err = legacy.RefreshToken(service.WithCodexRefreshImport(t.Context(), openai.ClientID), "synthetic", "")
		require.NoError(t, err)
		_, err = legacy.RefreshToken(auxRustRefreshContext(t.Context(), 12), "synthetic", "")
		require.NoError(t, err)
		tr.check(t, before, 0, 3, 0, auxGrant, auxGrant, auxGrant)
	})
	t.Run("missing-and-mismatched-ownership", func(t *testing.T) {
		before := codextransport.Snapshot(t.Context())
		ctx := auxRustRefreshContext(t.Context(), 11)
		_, err := legacy.RefreshToken(t.Context(), "synthetic", "")
		require.NoError(t, err)
		_, err = legacy.RefreshToken(openai.WithCodexAuthAccount(ctx, 12), "synthetic", "")
		require.NoError(t, err)
		_, err = legacy.RefreshTokenWithClientID(ctx, "synthetic", "", "unrelated")
		require.NoError(t, err)
		tr.check(t, before, 0, 0, 0, auxGrant, auxGrant, auxGrant)
	})
	for _, tc := range []struct {
		name   string
		change func(*service.Account)
	}{
		{"api-key", func(a *service.Account) { a.Type = service.AccountTypeAPIKey }},
		{"siwc", func(a *service.Account) { a.Extra[service.OpenAISIWCEnabledKey] = true }},
		{"bps", func(a *service.Account) {
			a.AuthConnectionID = "test-connection"
			a.Extra["openai_connection_kind"] = "bps"
		}},
		{"agent", func(a *service.Account) { a.Credentials["auth_mode"] = service.OpenAIAuthModeAgentIdentity }},
		{"personal-auth-mode", func(a *service.Account) { a.Credentials["auth_mode"] = service.OpenAIAuthModePersonalAccessToken }},
		{"personal", func(a *service.Account) { a.Credentials["access_token"] = "at-synthetic" }},
		{"registration", func(a *service.Account) { a.Credentials["oauth_client_registration"] = "other" }},
		{"excel", func(a *service.Account) { a.Credentials["client_id"] = openai.ExcelClientID }},
		{"anthropic", func(a *service.Account) { a.Platform = service.PlatformAnthropic }},
		{"implicit-platform", func(a *service.Account) { a.Platform = "" }},
	} {
		t.Run("exclude-"+tc.name, func(t *testing.T) {
			before := codextransport.Snapshot(t.Context())
			a := auxRustAccount(11)
			tc.change(a)
			require.False(t, service.RustCodexEligible(a))
			// The current owner must clear even a previously eligible context.
			ctx := service.WithCodexAuxiliaryAccount(auxRustRefreshContext(t.Context(), 11), a)
			require.Zero(t, service.CodexAuxiliaryAccountFromContext(ctx))
			_, err := legacy.RefreshToken(ctx, "synthetic", "")
			require.NoError(t, err)
			client, err := newCodexDeviceReqClient("", auxRustDeadline)
			require.NoError(t, err)
			_, err = client.R().SetContext(ctx).Get(old.URL + auxUsage)
			require.NoError(t, err)
			tr.check(t, before, 0, 0, 0, auxGrant, auxUsage)
		})
	}
	t.Run("unrelated-device-endpoints", func(t *testing.T) {
		before := codextransport.Snapshot(t.Context())
		client, err := newCodexDeviceReqClient("", auxRustDeadline)
		require.NoError(t, err)
		ctx := auxRustRefreshContext(t.Context(), 11)
		_, err = client.R().SetContext(ctx).Post(old.URL + auxCredits + "/consume")
		require.NoError(t, err)
		_, err = client.R().SetContext(ctx).Get(old.URL + "/backend-api/accounts/check")
		require.NoError(t, err)
		tr.check(t, before, 0, 0, 0, auxCredits+"/consume", "/backend-api/accounts/check")
	})
}

type auxRustStore struct {
	service.AccountRepository
	account *service.Account
}

func (s *auxRustStore) GetByID(_ context.Context, id int64) (*service.Account, error) {
	if id != s.account.ID {
		return nil, errors.New("unknown synthetic owner")
	}
	return s.account, nil
}

func (*auxRustStore) UpdateExtra(context.Context, int64, map[string]any) error { return nil }

// The service builds its normal request, including credentials and ownership.
// Replace only the destination before the actual repository sees that request.
func auxRustLoopback(r *http.Request, server *httptest.Server) (*http.Request, error) {
	if r.URL.Scheme != "https" || r.URL.Host != "chatgpt.com" || r.URL.User != nil {
		return nil, errors.New("unexpected auxiliary origin")
	}
	local := r.Clone(r.Context())
	local.URL.Host = server.Listener.Addr().String()
	local.Host = local.URL.Host
	return local, nil
}

type auxRustProbeUpstream struct {
	inner  service.HTTPUpstream
	server *httptest.Server
}

func (*auxRustProbeUpstream) Do(*http.Request, string, int64, int) (*http.Response, error) {
	return nil, errors.New("unexpected unprofiled route")
}

func (up *auxRustProbeUpstream) DoWithTLS(r *http.Request, proxy string, id int64, concurrency int, p *tlsfingerprint.Profile) (*http.Response, error) {
	if proxy != "" || id != 11 || concurrency != 2 {
		return nil, errors.New("unexpected probe binding")
	}
	local, err := auxRustLoopback(r, up.server)
	if err != nil {
		return nil, err
	}
	return up.inner.DoWithTLS(local, "", id, concurrency, p)
}

// Exercise the Live transport boundary only. Admission, attestation and Redis
// leases belong to the gateway tests. The synthetic snapshot deliberately
// starts at the source-build version, as an older stored snapshot might.
func (tr *auxRustTrace) live(t *testing.T, server *httptest.Server, path string) {
	t.Helper()
	before := codextransport.Snapshot(t.Context())
	ctx, cancel := context.WithTimeout(t.Context(), auxRustDeadline)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "POST", server.URL+auxLive+"?intent=quicksilver&architecture=avas", strings.NewReader(`{"sdp":"v=0","session":{"model":"gpt-live"}}`))
	require.NoError(t, err)
	id := fmt.Sprintf("synthetic-%d", time.Now().UnixNano())
	for key, value := range map[string]string{
		"Content-Type": "application/json", "Accept": "*/*", "OpenAI-Alpha": "quicksilver=v2",
		"Session-Id": id, "X-Session-Id": id, "Thread-Id": id, "Authorization": "Bearer synthetic",
		"ChatGPT-Account-Id": "workspace", "X-Oai-Attestation": "synthetic",
		"User-Agent": "codex-tui/0.0.0 (Linux; x86_64)", "Version": "0.0.0", "Originator": "codex-tui",
	} {
		req.Header.Set(key, value)
	}
	decision := codextransport.Plan(11, req.Header, false)
	require.True(t, decision.Rust)
	resp, err := (&httpUpstreamService{}).doRustCodexHTTP(req, "", decision, false)
	require.NoError(t, err)
	defer resp.Body.Close()
	require.True(t, codextransport.IsResponse(resp))
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	require.Equal(t, "/v1/live/rtc_synthetic", resp.Header.Get("Location"))
	sdp, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, "v=0\r\n", string(sdp))
	require.NoError(t, resp.Body.Close())
	h := resp.Request.Header.Clone()
	require.Equal(t, "0.180.0", h.Get("Version"))
	auxRustCheckUA(t, h)
	h.Del("Accept")
	h.Del("Content-Type")
	decision = codextransport.Plan(11, h, false)
	require.True(t, decision.Rust)
	ws, up, err := decision.OpenWS(ctx, codextransport.Request{
		URL:       "wss" + strings.TrimPrefix(server.URL, "https") + path,
		Headers:   service.CodexTransportHeaders(codexwire.OrderCodexLiveWSHeaders(h)),
		TimeoutMS: auxRustDeadline.Milliseconds(), Compress: false,
	}, false)
	if path == auxLiveReject {
		require.Error(t, err)
		require.Nil(t, ws)
		require.Equal(t, http.StatusForbidden, up.Status)
		require.False(t, up.Incomplete)
		require.Contains(t, string(up.Body), "synthetic rejection")
	} else {
		require.NoError(t, err)
		defer ws.CloseNow()
		require.Equal(t, http.StatusSwitchingProtocols, up.Status)
		require.Empty(t, up.Headers.Values("Sec-WebSocket-Extensions"))
		for _, frame := range []struct {
			typ  websocket.MessageType
			data []byte
		}{
			{websocket.MessageText, []byte(`{"type":"session.update"}`)},
			{websocket.MessageBinary, []byte{0, 0xff, 3}},
		} {
			require.NoError(t, ws.WriteFrame(ctx, frame.typ, frame.data))
			typ, data, err := ws.ReadFrame(ctx)
			require.NoError(t, err)
			require.Equal(t, frame.typ, typ)
			require.Equal(t, frame.data, data)
		}
		_, _, err = ws.ReadFrame(ctx)
		require.Equal(t, websocket.StatusNormalClosure, websocket.CloseStatus(err))
		require.NoError(t, ws.CloseNow())
	}
	calls := tr.check(t, before, 1, 0, 0, auxLive, path)
	require.Equal(t, "POST", calls[0].method)
	require.Equal(t, "gpt-live", gjson.GetBytes(calls[0].payload, "session.model").String())
	require.Equal(t, "intent=quicksilver&architecture=avas", calls[0].query)
	require.Equal(t, "GET", calls[1].method)
	require.Empty(t, calls[1].header.Values("Sec-WebSocket-Extensions"))
	for _, c := range calls {
		auxRustCheckUA(t, c.header)
		require.Equal(t, []string{"0.180.0"}, c.header.Values("Version"))
		require.Empty(t, c.header.Values("OpenAI-Beta"))
		for _, key := range []string{"Session-Id", "X-Session-Id", "Thread-Id", "Authorization", "ChatGPT-Account-Id", "X-Oai-Attestation", "OpenAI-Alpha", "Originator"} {
			require.Equal(t, h.Values(key), c.header.Values(key), key)
		}
	}
	after := codextransport.Snapshot(t.Context())
	require.Equal(t, before.WS.RustAttempts+1, after.WS.RustAttempts)
	require.Equal(t, before.WS.RustResponses+1, after.WS.RustResponses)
	require.Equal(t, before.WS.GoAttempts, after.WS.GoAttempts)
}
