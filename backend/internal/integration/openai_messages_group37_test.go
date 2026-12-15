//go:build integration && embed

package integration

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/handler"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/Wei-Shaw/sub2api/internal/pkg/timezone"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/Wei-Shaw/sub2api/internal/repository"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/server/routes"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

const (
	dispatch37Messages = "/v1/messages"
	dispatch37Count    = "/v1/messages/count_tokens"
	dispatch37Model    = "gpt-5.2"
	dispatch37Label    = "isolated-dispatch-37"
)

// The fixture uses a single synthetic credential with a stable owner and
// rotating access/refresh values. No captured headers or payloads are logged.
func dispatch37Access(generation int) string {
	return fmt.Sprintf("%s-%d", syntheticCodexIntegrationJWT(dispatch37Label), generation)
}
func dispatch37Refresh(generation int) string {
	return fmt.Sprintf("fixture-refresh-%d", generation)
}

type dispatch37Peer struct {
	mu               sync.Mutex
	accountID        int64
	transport        *http.Transport
	generation       int
	calls            []string
	faults           []string
	pending          [32]byte
	rejected         int
	endpoint, marker string
}

func (p *dispatch37Peer) CanRefresh(a *service.Account) bool {
	return a.ID == p.accountID && a.IsOpenAIOAuth()
}
func (p *dispatch37Peer) NeedsRefresh(*service.Account, time.Duration) bool { return false }
func (p *dispatch37Peer) CacheKey(a *service.Account) string                { return service.OpenAITokenCacheKey(a) }

// Only the token endpoint is a test double. Guarded reload, the 401 refresh
// decision, Redis lock, PostgreSQL credential update and replay are real.
func (p *dispatch37Peer) Refresh(ctx context.Context, a *service.Account) (map[string]any, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.CanRefresh(a) || openai.CodexRefreshReasonFromContext(ctx) != "unauthorized_recovery" ||
		a.GetOpenAIAccessToken() != dispatch37Access(p.generation) || a.GetOpenAIRefreshToken() != dispatch37Refresh(p.generation) || p.rejected != 2 {
		p.faults = append(p.faults, "unexpected refresh or owner")
		return nil, errors.New("unexpected synthetic refresh")
	}
	p.calls = append(p.calls, "refresh")
	p.generation++
	next := maps.Clone(a.Credentials)
	next["access_token"] = dispatch37Access(p.generation)
	next["refresh_token"] = dispatch37Refresh(p.generation)
	return next, nil
}

func (p *dispatch37Peer) Do(r *http.Request, proxy string, id int64, _ int) (*http.Response, error) {
	if r.Method != http.MethodPost || r.URL.Scheme != "https" || proxy != "" || id != p.accountID {
		return nil, errors.New("unexpected synthetic destination")
	}
	return p.transport.RoundTrip(r)
}
func (p *dispatch37Peer) DoWithTLS(r *http.Request, proxy string, id int64, n int, _ *tlsfingerprint.Profile) (*http.Response, error) {
	return p.Do(r, proxy, id, n)
}

func (p *dispatch37Peer) serve(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	defer p.mu.Unlock()
	reject := func(reason string) {
		p.faults = append(p.faults, reason)
		http.Error(w, "invalid fixture request", 400)
	}
	if p.endpoint == "" || r.Host+r.URL.Path != p.endpoint || r.Header.Get("Authorization") != "Bearer "+dispatch37Access(p.generation) {
		reject("unapproved egress or wrong bearer")
		return
	}
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		reject("unreadable body")
		return
	}
	if strings.EqualFold(r.Header.Get("Content-Encoding"), "zstd") {
		dec, e := zstd.NewReader(nil)
		if e != nil {
			reject("zstd initialization")
			return
		}
		defer dec.Close()
		raw, err = dec.DecodeAll(raw, nil)
	}
	if err != nil || !gjson.ValidBytes(raw) || gjson.GetBytes(raw, "model").Str != dispatch37Model ||
		!bytes.Contains([]byte(gjson.GetBytes(raw, "input").Raw), []byte(p.marker)) {
		reject("changed model or lost input")
		return
	}
	fingerprint := sha256.Sum256(raw)
	if p.pending == [32]byte{} {
		p.pending = fingerprint
	}
	if p.pending != fingerprint {
		reject("changed body on auth replay")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if p.rejected < 2 {
		p.rejected++
		p.calls = append(p.calls, "401")
		w.WriteHeader(401)
		_, _ = io.WriteString(w, `{"error":{"code":"invalid_api_key","message":"synthetic expired bearer"}}`)
		return
	}
	p.calls = append(p.calls, "200")
	w.Header().Set("x-request-id", "request_"+p.marker)
	if r.URL.Path == "/v1/responses/input_tokens" {
		_, _ = io.WriteString(w, `{"object":"response.input_tokens","input_tokens":73}`)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	for _, event := range []map[string]any{codexIntegrationCreated(p.marker), codexIntegrationCompleted(p.marker)} {
		data, _ := json.Marshal(event)
		_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event["type"], data)
	}
}

func newDispatch37Peer(t *testing.T, id int64) *dispatch37Peer {
	t.Helper()
	peer := &dispatch37Peer{accountID: id}
	mock := httptest.NewTLSServer(http.HandlerFunc(peer.serve))
	t.Cleanup(mock.Close)
	// Keep the real URI, Host and TLS verification. Never resolve or dial
	// either provider hostname. The only target is a numeric loopback address.
	tr := mock.Client().Transport.(*http.Transport).Clone()
	tr.Proxy = nil
	tr.TLSClientConfig.ServerName = "127.0.0.1"
	tr.DialContext = func(ctx context.Context, _, addr string) (net.Conn, error) {
		if addr != "chatgpt.com:443" && addr != "api.openai.com:443" {
			return nil, errors.New("unexpected fixture host")
		}
		return (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, "tcp", mock.Listener.Addr().String())
	}
	t.Cleanup(tr.CloseIdleConnections)
	peer.transport = tr
	return peer
}

// TestOpenAIMessagesGroup37Dispatch exercises the registered production routes,
// including group allowlist before dispatch policy and both tiers of key auth.
// Group numbers belong only to the disposable PostgreSQL instance.
func TestOpenAIMessagesGroup37Dispatch(t *testing.T) {
	require.NoError(t, timezone.Init("UTC"))
	gin.SetMode(gin.TestMode)
	store := newCodexIntegrationStore(t)
	ctx := t.Context()
	_, err := store.db.ExecContext(ctx, `SELECT setval(pg_get_serial_sequence('groups','id'),37,false)`)
	require.NoError(t, err)
	cfg := &config.Config{RunMode: "standard"}
	cfg.Default.RateMultiplier = 1
	cfg.APIKeyAuth.L1Size, cfg.APIKeyAuth.L1TTLSeconds, cfg.APIKeyAuth.L2TTLSeconds = 32, 30, 60
	cfg.APIKeyAuth.Singleflight = true
	cfg.APIKeyAuth.LookupConcurrency = 8
	cfg.Gateway.MaxBodySize, cfg.Gateway.TextMaxBodySize = 1<<20, 1<<20
	cfg.Gateway.Scheduling.DbFallbackEnabled = true
	cfg.Gateway.Scheduling.DbFallbackTimeoutSeconds = 5
	cfg.Gateway.Scheduling.FallbackSelectionMode = "last_used"
	cfg.Gateway.Scheduling.FallbackWaitTimeout = 2 * time.Second
	cfg.Gateway.Scheduling.FallbackMaxWaiting = 4
	cfg.Gateway.Scheduling.LoadBatchEnabled = true
	cfg.Gateway.Scheduling.OutboxPollIntervalSeconds = 1
	disableTibo := false
	cfg.Gateway.OpenAITiboRoute.Enabled = &disableTibo
	cache := repository.NewSchedulerCache(store.redis)
	accounts := repository.NewAccountRepository(store.ent, store.db, cache)
	groups := repository.NewGroupRepository(store.ent, store.db)
	users := repository.NewUserRepository(store.ent, store.db)
	keys := repository.NewAPIKeyRepository(store.ent, store.db)
	subs := repository.NewUserSubscriptionRepository(store.ent)
	rates := repository.NewUserGroupRateRepository(store.db)
	usage := repository.NewUsageLogRepository(store.ent, store.db)
	usageBilling := repository.NewUsageBillingRepository(store.ent, store.db)
	settings := service.NewSettingService(repository.NewSettingRepository(store.ent), cfg)
	user := &service.User{Email: "dispatch37@example.invalid", PasswordHash: "synthetic-only", Role: service.RoleUser, Status: service.StatusActive, Balance: 100, Concurrency: 4}
	require.NoError(t, users.Create(ctx, user))
	allowlist := service.GroupModelAllowlist{Enabled: true, Models: []string{dispatch37Model}}
	createKey := func(id int64) *service.APIKey {
		g := &service.Group{Name: fmt.Sprintf("fixture-%d", id), Platform: service.PlatformOpenAI, Status: service.StatusActive, SubscriptionType: service.SubscriptionTypeStandard, RateMultiplier: 2, ModelAllowlist: allowlist}
		require.NoError(t, groups.Create(ctx, g))
		require.Equal(t, id, g.ID)
		k := &service.APIKey{UserID: user.ID, Key: fmt.Sprintf("sk-synthetic-dispatch-%d", id), Name: g.Name, GroupID: &g.ID, Status: service.StatusActive, Quota: 100, Concurrency: 2}
		require.NoError(t, keys.Create(ctx, k))
		return k
	}
	target, other := createKey(37), createKey(38)
	billing := service.NewBillingService(cfg, nil)
	capacity := 4
	a, err := service.NewAccountService(accounts, groups, billing).Create(ctx, service.CreateAccountRequest{
		Name: dispatch37Label, Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth,
		Credentials: map[string]any{"access_token": dispatch37Access(0), "refresh_token": dispatch37Refresh(0), "chatgpt_account_id": "workspace-" + dispatch37Label, "chatgpt_user_id": "owner-" + dispatch37Label, "expires_at": float64(4102444800)},
		Extra:       map[string]any{"openai_oauth_responses_websockets_v2_enabled": false, service.AccountExtraUpstreamRequestIDHeader: "x-request-id"},
		Concurrency: &capacity, Priority: 1, GroupIDs: []int64{37, 38},
	})
	require.NoError(t, err)
	require.NoError(t, accounts.SetSchedulable(ctx, a.ID, true))
	peer := newDispatch37Peer(t, a.ID)
	tokenCache := repository.NewTokenCache(store.redis)
	provider := service.NewOpenAITokenProvider(accounts, tokenCache, nil)
	provider.SetRefreshAPI(service.NewOAuthRefreshAPI(accounts, tokenCache), peer)

	slots := repository.NewConcurrencyCache(store.redis, 1, 5)
	concurrency := service.NewConcurrencyService(slots)
	auth := service.NewAPIKeyService(keys, users, groups, subs, rates, repository.NewAPIKeyCache(store.redis), cfg)
	auth.SetConcurrencyService(concurrency)
	billingCache := service.NewBillingCacheService(repository.NewBillingCache(store.redis), users, subs, keys, repository.NewUserRPMCache(store.redis), rates, cfg, nil)
	t.Cleanup(billingCache.Stop)
	subscriptions := service.NewSubscriptionService(groups, subs, billingCache, store.ent, cfg)
	t.Cleanup(subscriptions.Stop)
	snapshot := service.NewSchedulerSnapshotService(cache, repository.NewSchedulerOutboxRepository(store.db), accounts, groups, cfg)
	snapshot.Start()
	t.Cleanup(snapshot.Stop)
	wheel, err := service.NewTimingWheelService()
	require.NoError(t, err)
	t.Cleanup(wheel.Stop)
	deferred := service.NewDeferredService(accounts, wheel, time.Minute)
	deferred.Start()
	t.Cleanup(deferred.Stop)
	rateLimit := service.NewRateLimitService(accounts, usage, cfg, repository.NewTempUnschedCache(store.redis))
	rateLimit.SetSettingService(settings)
	gateway := service.NewOpenAIGatewayService(accounts, usage, usageBilling, users, subs, rates, repository.NewGatewayCache(store.redis), cfg, snapshot, concurrency, billing, rateLimit, billingCache, peer, deferred, provider, nil, nil, nil, nil, settings, nil)
	t.Cleanup(func() { gateway.StopOpenAICodexTicketHarvester(); gateway.CloseOpenAIWSPool() })
	workers := service.NewUsageRecordWorkerPoolWithOptions(service.UsageRecordWorkerPoolOptions{WorkerCount: 1, QueueSize: 8, TaskTimeout: 10 * time.Second, OverflowPolicy: config.UsageRecordOverflowPolicySync})
	t.Cleanup(workers.Stop)
	h := handler.NewOpenAIGatewayHandler(gateway, concurrency, billingCache, auth, workers, nil, nil, nil, cfg)
	router := gin.New()
	routes.RegisterGatewayRoutes(router, &handler.Handlers{OpenAIGateway: h, Gateway: &handler.GatewayHandler{}, AsyncImage: &handler.AsyncImageHandler{}}, middleware.NewAPIKeyAuthMiddleware(auth, subscriptions, cfg), auth, subscriptions, nil, settings, nil, cfg)
	f := &codexIntegrationGateway{store: store, workers: workers}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.activeHandlers.Add(1)
		defer f.activeHandlers.Add(-1)
		router.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	client := srv.Client()
	client.Timeout = 15 * time.Second
	toggle := func(enabled bool) {
		g, err := groups.GetByID(ctx, 37)
		require.NoError(t, err)
		g.AllowMessagesDispatch = enabled
		require.NoError(t, groups.Update(ctx, g))
		auth.InvalidateAuthCacheByGroupID(ctx, 37)
		for _, id := range []int64{37, 38} {
			current, err := groups.GetByID(ctx, id)
			require.NoError(t, err)
			require.Equal(t, id == 37 && enabled, current.AllowMessagesDispatch)
			require.Equal(t, allowlist, current.ModelAllowlist)
		}
	}

	calls := 0
	generation := 0
	exercise := func(name, path, token, model string, status int, reason string, expire bool) {
		t.Run(name, func(t *testing.T) {
			calls++
			marker := fmt.Sprintf("http-dispatch-%02d", calls)
			peer.mu.Lock()
			peer.marker = marker
			peer.calls = nil
			peer.endpoint = ""
			peer.pending = [32]byte{}
			peer.rejected = 2
			if status == http.StatusOK {
				peer.endpoint = "chatgpt.com/backend-api/codex/responses"
				if path == dispatch37Count {
					peer.endpoint = "api.openai.com/v1/responses/input_tokens"
				}
			}
			if expire {
				peer.rejected = 0
			}
			peer.mu.Unlock()

			body := fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":%q}],"max_tokens":128,"stream":false}`, model, marker)
			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+path, strings.NewReader(body))
			require.NoError(t, err)
			req.Header.Set("content-type", "application/json")
			req.Header.Set("x-api-key", token)
			req.Header.Set("anthropic-version", "2023-06-01")
			resp, err := client.Do(req)
			require.NoError(t, err)
			raw, err := io.ReadAll(resp.Body)
			require.NoError(t, resp.Body.Close())
			require.NoError(t, err)
			peer.mu.Lock()
			actual := append([]string(nil), peer.calls...)
			faults := append([]string(nil), peer.faults...)
			peer.endpoint = ""
			peer.mu.Unlock()
			require.Empty(t, faults)
			var want []string
			if expire {
				generation++
				want = []string{"401", "401", "refresh", "200"}
			} else if status == http.StatusOK {
				want = []string{"200"}
			}
			require.Equal(t, want, actual, "unexpected egress, refresh or replay")
			require.Equal(t, status, resp.StatusCode)
			require.True(t, gjson.ValidBytes(raw))
			if status == http.StatusUnauthorized {
				require.Equal(t, "INVALID_API_KEY", gjson.GetBytes(raw, "code").Str)
				require.NotEmpty(t, gjson.GetBytes(raw, "message").Str)
			} else if status != http.StatusOK {
				require.NotEmpty(t, gjson.GetBytes(raw, "error.message").Str)
				require.Contains(t, gjson.GetBytes(raw, "error.message").Str, reason)
			} else if path == dispatch37Count {
				require.Equal(t, int64(73), gjson.GetBytes(raw, "input_tokens").Int(), "must use the successful upstream count")
			} else {
				require.Equal(t, "message", gjson.GetBytes(raw, "type").Str)
				require.Equal(t, "OK", gjson.GetBytes(raw, "content.0.text").Str)
				require.Equal(t, int64(20), gjson.GetBytes(raw, "usage.output_tokens").Int())
			}
			owner, err := accounts.GetByID(t.Context(), a.ID)
			require.NoError(t, err)
			require.True(t, owner.IsActive() && owner.Schedulable)
			require.Equal(t, "workspace-"+dispatch37Label, owner.GetChatGPTAccountID())
			require.True(t, owner.GetOpenAIAccessToken() == dispatch37Access(generation) && owner.GetOpenAIRefreshToken() == dispatch37Refresh(generation),
				"expected exactly one durable rotation for each expired credential")
		})
	}
	const off = "This group does not allow /v1/messages dispatch"
	paths := []string{dispatch37Messages, dispatch37Count}
	for _, path := range paths {
		exercise("initial_off_37"+path, path, target.Key, dispatch37Model, 403, off, false)
		exercise("initial_off_38"+path, path, other.Key, dispatch37Model, 403, off, false)
	}
	toggle(true)
	for _, path := range paths {
		exercise("unknown_key"+path, path, "sk-synthetic-missing", dispatch37Model, 401, "", false)
		exercise("blocked_model"+path, path, target.Key, "gpt-5.4", 404, "not available for this group", false)
		exercise("allowed_refresh"+path, path, target.Key, dispatch37Model, 200, "", true)
		exercise("allowed_reuse"+path, path, target.Key, dispatch37Model, 200, "", false)
		exercise("control_off_38"+path, path, other.Key, dispatch37Model, 403, off, false)
	}
	toggle(false)
	for _, path := range paths {
		exercise("disabled_again_37"+path, path, target.Key, dispatch37Model, 403, off, false)
		exercise("unchanged_38"+path, path, other.Key, dispatch37Model, 403, off, false)
	}
	require.Equal(t, 18, calls)
	require.Equal(t, 2, generation)
	f.drain(t)
	rows := f.rows(t, target.ID)
	require.Len(t, rows, 2, "only successful Messages calls may be billed")
	for _, row := range rows {
		require.Equal(t, a.ID, row.accountID)
		require.Equal(t, user.ID, row.userID)
		require.Equal(t, dispatch37Model, row.model)
		require.Equal(t, 100, row.input)
		require.Equal(t, 20, row.output)
		require.InDelta(t, 0.00091, row.actual, 1e-9)
	}
	require.Empty(t, f.rows(t, other.ID))
	for _, key := range []*service.APIKey{target, other} {
		var count int
		require.NoError(t, store.db.QueryRowContext(ctx, "SELECT count(*) FROM usage_billing_dedup WHERE api_key_id=$1", key.ID).Scan(&count))
		require.Equal(t, len(f.rows(t, key.ID)), count)
	}
	require.Eventually(t, func() bool {
		users, err := slots.GetUserConcurrency(ctx, user.ID)
		if err != nil || users != 0 {
			return false
		}
		byAccount, err := concurrency.GetAccountConcurrencyBatch(ctx, []int64{a.ID})
		if err != nil || byAccount[a.ID] != 0 {
			return false
		}
		byKey, err := concurrency.GetAPIKeyConcurrencyBatch(ctx, []int64{target.ID, other.ID})
		return err == nil && byKey[target.ID] == 0 && byKey[other.ID] == 0
	}, 5*time.Second, 20*time.Millisecond)
}
