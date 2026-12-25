//go:build integration && embed

package integration

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/codextransport"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/Wei-Shaw/sub2api/internal/pkg/timezone"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

const turnAuthMarker = "http-turn-after-auth-eof"

type turnAuthAttempt struct {
	account           int64
	hasKey, protected bool
}

type turnAuthProbe struct {
	upstream *codexIntegrationUpstream
	delegate service.HTTPUpstream
	roots    *x509.CertPool

	mu           sync.Mutex
	attempts     []turnAuthAttempt
	sequence     []string
	uncertainEOF bool
}

func (p *turnAuthProbe) note(event string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.sequence = append(p.sequence, event)
}

func (p *turnAuthProbe) Do(*http.Request, string, int64, int) (*http.Response, error) {
	p.upstream.recordError("unexpected unprofiled HTTP request")
	return nil, errors.New("unprofiled request rejected")
}

// Observe the actual service admission decision. The fixture CA is scoped to
// this one TLS dial profile, after admission. Keep server name verification,
// production request framing, proxy routing and error classification intact.
func (p *turnAuthProbe) DoWithTLS(req *http.Request, proxy string, id int64, concurrency int, profile *tlsfingerprint.Profile) (*http.Response, error) {
	if profile == nil || !profile.H1 || profile.H2 || profile.RootCAs != nil || profile.InsecureSkipVerify ||
		proxy != p.upstream.proxy.URL || req.Method != http.MethodPost ||
		req.URL.String() != "https://chatgpt.com/backend-api/codex/responses" {
		p.upstream.recordError("unexpected Responses transport or target")
		return nil, errors.New("test upstream route rejected")
	}
	p.mu.Lock()
	p.attempts = append(p.attempts, turnAuthAttempt{id, service.CodexTurnHTTPKey(req) != "", service.CodexTurnHTTPProtected(req)})
	p.mu.Unlock()
	local := *profile
	local.RootCAs, local.RootCAID = p.roots, "turn-auth-loopback"
	resp, err := p.delegate.DoWithTLS(req, proxy, id, concurrency, &local)
	if resp == nil && codextransport.IsTransportError(err) && (errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)) {
		p.mu.Lock()
		p.uncertainEOF = true
		p.mu.Unlock()
	}
	return resp, err
}

// The fixture has read and decoded the entire POST before invoking this hook.
// A fourth request, including one using the other schedulable account, fails.
func (p *turnAuthProbe) respond(w http.ResponseWriter, r codexIntegrationRequest) bool {
	if r.marker != turnAuthMarker || r.websocket || !json.Valid(r.body) {
		p.upstream.recordError("unexpected turn payload")
		http.Error(w, "bad fixture input", http.StatusBadRequest)
		return true
	}
	switch p.upstream.requestCount() {
	case 1, 2:
		p.note("401")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"error":{"message":"token expired","type":"invalid_request_error","code":"token_expired"}}`)
	case 3:
		hijack, ok := w.(http.Hijacker)
		if !ok {
			p.upstream.recordError("expected HTTP/1.1")
			return true
		}
		conn, _, err := hijack.Hijack()
		if err != nil {
			p.upstream.recordError("cannot close after the third upload")
			return true
		}
		p.note("post-eof")
		_ = conn.Close()
	default:
		p.upstream.recordError("replayed after a fully received POST")
		http.Error(w, "replay", http.StatusBadRequest)
	}
	return true
}

// Simulate only the grant exchange. The production provider performs the
// reload, recovery-budget checks, locking and durable credential rotation.
type turnAuthRefresh struct {
	service.OpenAITokenRefresher
	probe *turnAuthProbe
}

func (r *turnAuthRefresh) Refresh(ctx context.Context, account *service.Account) (map[string]any, error) {
	p := r.probe
	observed := p.upstream.requestsFor(turnAuthMarker)
	if openai.CodexRefreshReasonFromContext(ctx) != "unauthorized_recovery" || len(observed) != 2 ||
		observed[0].accountID != account.ID || observed[1].accountID != account.ID ||
		observed[1].header.Get("Authorization") != "Bearer "+account.GetOpenAIAccessToken() {
		p.upstream.recordError("refresh outside the rejected credential owner or sequence")
		return nil, errors.New("invalid test rotation")
	}
	p.note("refresh")
	credentials := maps.Clone(account.Credentials)
	// Keep the same synthetic JWT owner and claims. Rotate just the fixture signature.
	credentials["access_token"] = account.GetOpenAIAccessToken() + "-rotated"
	credentials["refresh_token"] = account.GetOpenAIRefreshToken() + "-rotated"
	p.upstream.registerAccount(&service.Account{ID: account.ID, Platform: account.Platform, Type: account.Type, Credentials: credentials})
	return credentials, nil
}

func TestCodex180GoTurnAfterAuthEOF(t *testing.T) {
	require.NoError(t, timezone.Init("UTC"))
	gin.SetMode(gin.TestMode)
	t.Setenv(codextransport.RolloutEnv, "")
	t.Setenv("SUB2API_CODEX_RUST_SOCKET", "")
	store := newCodexIntegrationStore(t)
	upstream := newCodexIntegrationUpstream(t)
	ca, err := os.ReadFile(os.Getenv("CODEX_CA_CERTIFICATE"))
	require.NoError(t, err)
	p := &turnAuthProbe{upstream: upstream, roots: x509.NewCertPool()}
	require.True(t, p.roots.AppendCertsFromPEM(ca))
	for _, name := range []string{"CODEX_CA_CERTIFICATE", "SSL_CERT_FILE", "SSL_CERT_DIR"} {
		t.Setenv(name, "")
	}
	upstream.faults = &codexIntegrationFaults{http: p.respond}
	f := newCodexIntegrationGateway(t, store, upstream, "http", false)
	server := newCodexHandlerIntegrationServer(t, f, func(actual service.HTTPUpstream) service.HTTPUpstream {
		p.delegate = actual
		return p
	})
	f.tokens.SetRefreshAPI(f.refreshAPI, &turnAuthRefresh{probe: p})
	const session = "019b91f7-6943-7dde-89e8-f40d7976e561"
	const turn = "019b91f7-6944-7350-98c2-8a5a65734ce1"
	meta, err := json.Marshal(map[string]any{"request_kind": "turn", "session_id": session, "thread_id": session, "turn_id": turn, "model": "gpt-5.2", "window_id": session + ":0", "window_number": 0, "thread_source": "user"})
	require.NoError(t, err)
	body, err := json.Marshal(map[string]any{
		"model": "gpt-5.2", "instructions": "Reply with OK.", "stream": true, "store": false, "prompt_cache_key": session,
		"input":           []any{map[string]any{"role": "user", "content": []any{map[string]string{"type": "input_text", "text": turnAuthMarker}}}},
		"client_metadata": map[string]string{"x-codex-turn-metadata": string(meta)},
	})
	require.NoError(t, err)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL+"/v1/responses", bytes.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+f.failoverKey.Key)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("User-Agent", "codex_exec/0.180.0 (Ubuntu 26.4.0; x86_64) xterm-256color (codex_exec; 0.180.0)")
	req.Header.Set("Originator", "codex_exec")
	req.Header.Set("Version", "0.180.0")
	req.Header.Set("session-id", session)
	req.Header.Set("thread-id", session)
	req.Header.Set("x-codex-window-id", session+":0")
	req.Header.Set("x-codex-turn-metadata", string(meta))
	resp, err := (&http.Client{Timeout: 15 * time.Second}).Do(req)
	require.NoError(t, err)
	result, err := io.ReadAll(resp.Body)
	require.NoError(t, resp.Body.Close())
	require.NoError(t, err)
	f.drain(t)
	require.Empty(t, upstream.errorsSnapshot())
	seen := upstream.requestsFor(turnAuthMarker)
	require.Len(t, seen, 3)
	require.Equal(t, 3, upstream.requestCount())
	require.Equal(t, 3, upstream.connectCount(), "each 401 must retire its connection")
	id := seen[0].accountID
	require.Contains(t, []int64{f.accounts[0].ID, f.accounts[1].ID}, id)
	p.mu.Lock()
	attempts, sequence, uncertain := p.attempts, p.sequence, p.uncertainEOF
	p.mu.Unlock()
	require.Equal(t, []turnAuthAttempt{{id, true, true}, {id, false, true}, {id, false, true}}, attempts)
	require.Equal(t, []string{"401", "401", "refresh", "post-eof"}, sequence)
	require.True(t, uncertain, "the third fully received POST must return a non-replayable EOF")
	for _, r := range seen {
		require.Equal(t, id, r.accountID)
		require.True(t, bytes.Equal(seen[0].body, r.body), "the authorized resend must preserve the original payload")
		require.Equal(t, "0.180.0", r.header.Get("Version"))
	}
	first := seen[0].header.Get("Authorization")
	require.True(t, first == seen[1].header.Get("Authorization"))
	require.True(t, first+"-rotated" == seen[2].header.Get("Authorization"))
	latest, err := f.accountRepo.GetByID(t.Context(), id)
	require.NoError(t, err)
	require.True(t, "Bearer "+latest.GetOpenAIAccessToken() == seen[2].header.Get("Authorization"))
	require.Positive(t, latest.GetCredentialAsInt64("_token_version"))
	require.Equal(t, http.StatusBadGateway, resp.StatusCode)
	require.Equal(t, "upstream_error", gjson.GetBytes(result, "error.type").Str)
	f.testLedgerAndSlots(t)
	t.Log("turn_after_auth180 rejected=2 refreshed=1 received_posts=3 uncertain_eof=1 replayed=0 switches=0 billed=0")
}
