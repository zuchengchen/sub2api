//go:build rustintegration && linux

package repository

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/codextransport"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// Observe errors at the real repository boundary, before the account-test
// handler converts them into user-facing strings. Never alter the result.
type crashProbeHTTP struct {
	service.HTTPUpstream
	calls, interrupted atomic.Int32
}

func (p *crashProbeHTTP) DoWithTLS(r *http.Request, proxy string, id int64, concurrency int, profile *tlsfingerprint.Profile) (*http.Response, error) {
	p.calls.Add(1)
	resp, err := p.HTTPUpstream.DoWithTLS(r, proxy, id, concurrency, profile)
	if resp == nil && codextransport.IsTransportError(err) && r.GetBody == nil && r.Context().Err() == nil {
		p.interrupted.Add(1)
	}
	return resp, err
}

// Even the independently recoverable GET must not move to Go after the
// upstream has received the request. Confirm delivery before killing only
// the local test worker, and account for both TLS receipts and Go attempts.
func TestRustRepositoryAuxiliaryWorkerCrashNoReplay(t *testing.T) {
	for _, name := range []string{codexDeviceClientDisabledEnv, "CODEX_CA_CERTIFICATE", "SSL_CERT_FILE", "HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "http_proxy", "https_proxy", "all_proxy"} {
		t.Setenv(name, "")
	}
	for _, mode := range []string{"models", "connection"} {
		t.Run(mode, func(t *testing.T) {
			method, path := "POST", auxProbe
			if mode == "models" {
				method, path = "GET", auxModels
			}
			received, closed := make(chan struct{}), make(chan struct{})
			var receipts atomic.Int32
			tlsUp, ca := auxRustTestServer(t, func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				if err != nil || r.TLS == nil || r.URL.Path != path || r.Method != method || (len(body) > 0) != (method == "POST") ||
					r.Header.Get("Authorization") != "Bearer synthetic" || r.Header.Get("Version") != "0.177.3" ||
					r.Header.Get("ChatGPT-Account-Id") != "workspace" || receipts.Add(1) != 1 {
					t.Error("unexpected, incomplete or duplicate request at synthetic upstream")
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				close(received)
				select {
				case <-r.Context().Done():
					close(closed)
				case <-time.After(auxRustDeadline):
					t.Error("upstream connection remained open after worker crash")
				}
			})
			kill := startAuxRustWorker(t, ca)
			before := codextransport.Snapshot(t.Context())
			require.True(t, before.Healthy)
			store := &auxRustStore{account: auxRustAccount(11)}
			cfg := &config.Config{}
			cfg.Gateway.OpenAIWS.ExactFidelityEnabled = true
			cfg.Gateway.OpenAIRequestCompressionEnabled = true
			observer := &crashProbeHTTP{HTTPUpstream: NewHTTPUpstream(cfg)}
			up := &auxRustProbeUpstream{inner: observer, server: tlsUp}
			svc := service.NewAccountTestService(store, nil, nil, up, cfg, nil)
			ctx, cancel := context.WithTimeout(t.Context(), auxRustDeadline)
			done := make(chan error, 1)
			var wg sync.WaitGroup
			defer func() { cancel(); wg.Wait() }()
			wg.Go(func() {
				if mode == "models" {
					_, err := svc.FetchUpstreamSupportedModels(ctx, store.account)
					done <- err
					return
				}
				c, _ := gin.CreateTestContext(httptest.NewRecorder())
				c.Request = httptest.NewRequestWithContext(ctx, "POST", "/test", nil)
				done <- svc.TestAccountConnection(c, 11, openai.DefaultTestModel, "synthetic", mode)
			})
			select {
			case <-received:
			case <-done:
				t.Fatal("gateway returned before delivery was confirmed")
			case <-ctx.Done():
				t.Fatal("upstream did not receive the complete request")
			}
			require.NoError(t, ctx.Err())
			kill()
			select {
			case err := <-done:
				require.Error(t, err)
			case <-ctx.Done():
				t.Fatal("gateway did not propagate worker crash")
			}
			select {
			case <-closed:
			case <-ctx.Done():
				t.Fatal("no upstream disconnect after worker crash")
			}
			after := codextransport.Snapshot(ctx)
			require.NoError(t, ctx.Err())
			require.False(t, after.Healthy)
			require.Equal(t, before.HTTP.RustAttempts+1, after.HTTP.RustAttempts)
			require.Equal(t, before.HTTP.TransportErrors+1, after.HTTP.TransportErrors)
			require.Equal(t, before.HTTP.RustResponses, after.HTTP.RustResponses)
			require.Equal(t, before.HTTP.GoAttempts, after.HTTP.GoAttempts)
			require.Equal(t, before.Blocked+1, after.Blocked)
			require.Equal(t, before.Fallback, after.Fallback)
			require.Equal(t, before.InFlight, after.InFlight)
			require.Equal(t, int32(1), observer.calls.Load())
			require.Equal(t, int32(1), observer.interrupted.Load())
			require.Equal(t, int32(1), receipts.Load())
			t.Log("upstream delivery and worker SIGKILL confirmed, one blocked replay, no Go attempt")
		})
	}
}
