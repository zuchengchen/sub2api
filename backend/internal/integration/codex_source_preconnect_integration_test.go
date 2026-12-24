//go:build integration && embed

package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/handler"
	"github.com/Wei-Shaw/sub2api/internal/pkg/codextransport"
	"github.com/Wei-Shaw/sub2api/internal/pkg/timezone"
	"github.com/Wei-Shaw/sub2api/internal/repository"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/server/routes"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/coder/websocket"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// The same real auth, Redis concurrency and PostgreSQL billing as the normal
// gateway. Only the external OAuth destination is a loopback fixture.
func TestCodexSourcePreconnectGatewayIntegration(t *testing.T) {
	runCodexPreconnectHandler(t, false, nil)
}

func TestCodex180GoPreconnectHandler(t *testing.T) {
	t.Setenv(codextransport.RolloutEnv, "")
	t.Setenv("SUB2API_CODEX_RUST_SOCKET", "")
	runCodexPreconnectHandler(t, true, nil)
}

func runCodexPreconnectHandler(t *testing.T, release bool, startRust func(*testing.T, *codexIntegrationUpstream)) {
	t.Helper()
	require.NoError(t, timezone.Init("UTC"))
	gin.SetMode(gin.TestMode)
	store := newCodexIntegrationStore(t)
	upstream := newCodexIntegrationUpstream(t)
	if startRust != nil {
		startRust(t, upstream)
	}
	for _, mode := range []string{"passthrough", "ctx_pool"} {
		t.Run(mode, func(t *testing.T) {
			f := newCodexIntegrationGateway(t, store, upstream, mode)
			server := newCodexSourceIntegrationServer(t, f)
			ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
			defer cancel()
			key, account := f.keys[0], f.accounts[0]
			open := func(session, secret string, edit func(http.Header)) (*websocket.Conn, *http.Response, error) {
				t.Helper()
				window := session + ":0"
				meta, err := json.Marshal(map[string]any{
					"model": "gpt-5.2", "session_id": session, "thread_id": session, "window_id": window,
					"window_number": 0, "request_kind": "prewarm", "history_initialization": "new",
					"turn_id": "", "thread_source": "user", "agent_name": "/root",
				})
				require.NoError(t, err)
				h := make(http.Header)
				if secret != "" {
					h.Set("Authorization", "Bearer "+secret)
				}
				h.Set("User-Agent", "codex_exec/0.0.0 (Linux; x86_64) terminal")
				h.Set("Originator", "codex_exec")
				h.Set("Version", "0.0.0")
				if release {
					h.Set("User-Agent", "codex_exec/0.180.0 (Ubuntu 26.4.0; x86_64) xterm-256color (codex_exec; 0.180.0)")
					h.Set("Version", "0.180.0")
				}
				h.Set("session-id", session)
				h.Set("thread-id", session)
				h.Set("x-codex-window-id", window)
				h.Set("x-codex-turn-metadata", string(meta))
				if edit != nil {
					edit(h)
				}
				return websocket.Dial(ctx, strings.Replace(server.URL, "http://", "ws://", 1)+"/backend-api/codex/responses", &websocket.DialOptions{HTTPHeader: h})
			}
			dial := func() (*websocket.Conn, string) {
				t.Helper()
				session := uuid.NewString()
				conn, _, err := open(session, key.Key, nil)
				require.NoError(t, err)
				t.Cleanup(func() { _ = conn.CloseNow() })
				return conn, session
			}
			checkSlots := func(want int) {
				t.Helper()
				users, err := f.slots.GetUserConcurrency(ctx, key.UserID)
				require.NoError(t, err)
				require.Equal(t, want, users)
				keys, err := f.concurrency.GetAPIKeyConcurrencyBatch(ctx, []int64{key.ID})
				require.NoError(t, err)
				require.Equal(t, want, keys[key.ID])
				accounts, err := f.concurrency.GetAccountConcurrencyBatch(ctx, []int64{account.ID})
				require.NoError(t, err)
				require.Equal(t, want, accounts[account.ID])
			}
			before, frames := upstream.connectCount(), upstream.requestCount()
			var entry codextransport.Status
			if release {
				entry = codextransport.Snapshot(ctx)
				require.Equal(t, startRust != nil, codextransport.SessionStoreEnabled())
			}
			// The disabled second binding still makes ownership ambiguous.
			conn, _ := dial()
			require.Equal(t, before, upstream.connectCount())
			checkSlots(0)
			_ = conn.CloseNow()
			f.testLedgerAndSlots(t)

			require.NoError(t, f.accountRepo.BindGroups(ctx, f.accounts[2].ID, []int64{*f.failoverKey.GroupID}))
			if release {
				deniedBeforePreconnect180(t, ctx, f, open)
				require.Equal(t, before, upstream.connectCount())
				require.Equal(t, frames, upstream.requestCount())
			}
			// Quota checked against the current database row, even when the
			// authentication snapshot is warm. The precheck cannot reset it.
			quotaRepo := repository.NewUserPlatformQuotaRepository(store.ent)
			limit := 1.0
			require.NoError(t, quotaRepo.UpsertForUser(ctx, key.UserID, []repository.UserPlatformQuotaRecord{{Platform: service.PlatformOpenAI, DailyLimitUSD: &limit}}))
			_, err := store.db.ExecContext(ctx, "UPDATE user_platform_quotas SET daily_usage_usd=daily_limit_usd WHERE user_id=$1 AND platform=$2", key.UserID, service.PlatformOpenAI)
			require.NoError(t, err)
			conn, _ = dial()
			require.Equal(t, before, upstream.connectCount())
			checkSlots(0)
			_ = conn.CloseNow()
			f.testLedgerAndSlots(t)
			current, err := quotaRepo.GetByUserPlatform(ctx, key.UserID, service.PlatformOpenAI)
			require.NoError(t, err)
			require.NotNil(t, current)
			require.Equal(t, limit, current.DailyUsageUSD)
			require.NoError(t, quotaRepo.UpsertForUser(ctx, key.UserID, nil))

			// Occupy all account slots and verify the partial user/key
			// grants are returned without queuing a speculative request.
			func() {
				for range account.Concurrency {
					slot, err := f.concurrency.AcquireAccountSlot(ctx, account.ID, account.Concurrency)
					require.NoError(t, err)
					require.True(t, slot.Acquired)
					defer slot.ReleaseFunc()
				}
				conn, _ = dial()
				require.Equal(t, before, upstream.connectCount())
				_ = conn.CloseNow()
				f.drain(t)
			}()
			f.testLedgerAndSlots(t)

			// A preconnection only holds a socket. An invalid first frame is
			// rejected locally and releases the temporary grants without usage.
			conn, rejectedSession := dial()
			require.Equal(t, before+1, upstream.connectCount())
			require.Equal(t, frames, upstream.requestCount())
			checkSlots(1)
			require.NoError(t, conn.Write(ctx, websocket.MessageText, []byte("{")))
			_, _, err = conn.Read(ctx)
			require.Equal(t, websocket.StatusPolicyViolation, websocket.CloseStatus(err))
			f.testLedgerAndSlots(t)
			require.Equal(t, frames, upstream.requestCount())

			if release {
				checkPreconnectTraffic180(t, ctx, f, entry, startRust != nil, 1, 0)
				// A reserved Rust session remains bound after a failed first frame.
				// No sticky account was established by this rejected request.
				if startRust != nil {
					repeated, _, err := open(rejectedSession, key.Key, nil)
					require.NoError(t, err)
					_ = repeated.CloseNow()
					f.testLedgerAndSlots(t)
					require.Equal(t, before+1, upstream.connectCount())
					require.Equal(t, frames, upstream.requestCount())
				}
			}
			// A valid turn takes over the very same connection after normal
			// admission. A redundant second dial or bill is a regression.
			conn, session := dial()
			require.Equal(t, before+2, upstream.connectCount())
			require.Equal(t, frames, upstream.requestCount())
			checkSlots(1)
			marker := mode + "-source-preconnect"
			body, err := sjson.SetBytes(codexIntegrationPayload(marker, true), "prompt_cache_key", session)
			require.NoError(t, err)
			body, err = sjson.DeleteBytes(body, "client_metadata")
			require.NoError(t, err)
			require.NoError(t, conn.Write(ctx, websocket.MessageText, body))
			for {
				_, b, err := conn.Read(ctx)
				require.NoError(t, err)
				kind := gjson.GetBytes(b, "type").String()
				require.NotEqual(t, "error", kind)
				require.NotEqual(t, "response.failed", kind)
				if kind == "response.completed" {
					break
				}
			}
			_ = conn.Close(websocket.StatusNormalClosure, "integration complete")
			f.expected[key.ID]++
			f.waitRows(t, key.ID, 1)
			f.testLedgerAndSlots(t)
			require.Equal(t, before+2, upstream.connectCount())
			require.Equal(t, frames+1, upstream.requestCount())
			requests := upstream.requestsFor(marker)
			require.Len(t, requests, 1)
			require.True(t, requests[0].websocket)
			require.Equal(t, account.ID, requests[0].accountID)
			if release {
				require.Contains(t, requests[0].header.Get("User-Agent"), "/0.180.0 ")
				require.Equal(t, "0.180.0", requests[0].header.Get("Version"))
				checkPreconnectTraffic180(t, ctx, f, entry, startRust != nil, 2, 1)
				// Both first frames are valid JSON. Reject missing or conflicting
				// model fields even though the provisional handshake succeeded.
				for i, bad := range []string{`{"type":"response.create","input":[]}`, `{"type":"response.create","model":"gpt-5.2","MODEL":"gpt-5.2","input":[]}`} {
					client, _ := dial()
					checkSlots(1)
					require.Equal(t, before+3+i, upstream.connectCount())
					require.NoError(t, client.Write(ctx, websocket.MessageText, []byte(bad)))
					_, _, readErr := client.Read(ctx)
					require.Equal(t, websocket.StatusPolicyViolation, websocket.CloseStatus(readErr))
					f.testLedgerAndSlots(t)
					require.Equal(t, before+3+i, upstream.connectCount())
					require.Equal(t, frames+1, upstream.requestCount())
					checkPreconnectTraffic180(t, ctx, f, entry, startRust != nil, 3+i, 1)
				}
				t.Logf("preconnect180 mode=%s rust=%t handshakes=4 writes=1 billed=1 denied_writes=0", mode, startRust != nil)
			}
			require.Empty(t, upstream.errorsSnapshot())
		})
	}
}

// Keep the baseline fixture and its default-off configuration unchanged.
// This second server shares the store, scheduler cache and usage workers.
func newCodexSourceIntegrationServer(t *testing.T, f *codexIntegrationGateway) *httptest.Server {
	t.Helper()
	return newCodexHandlerIntegrationServer(t, f, nil)
}

// The HTTP recovery test uses the same authenticated routes and shared store.
// Preconnect callers keep the original WS settings and unmodified transport.
func newCodexHandlerIntegrationServer(t *testing.T, f *codexIntegrationGateway, wrapHTTP func(service.HTTPUpstream) service.HTTPUpstream) *httptest.Server {
	t.Helper()
	store, mode, accounts, tokenProvider := f.store, f.mode, f.accountRepo, f.tokens
	cfg := &config.Config{RunMode: "standard"}
	cfg.Default.RateMultiplier = 1
	cfg.APIKeyAuth.L1Size = 32
	cfg.APIKeyAuth.L1TTLSeconds = 30
	cfg.APIKeyAuth.L2TTLSeconds = 60
	cfg.APIKeyAuth.Singleflight = true
	cfg.APIKeyAuth.LookupConcurrency = 8
	cfg.Gateway.MaxBodySize, cfg.Gateway.TextMaxBodySize = 1<<20, 1<<20
	cfg.Gateway.MaxAccountSwitches = 3
	cfg.Gateway.Scheduling.DbFallbackEnabled = true
	cfg.Gateway.Scheduling.DbFallbackTimeoutSeconds = 5
	cfg.Gateway.Scheduling.OutboxPollIntervalSeconds = 1
	cfg.Gateway.Scheduling.FallbackSelectionMode = "last_used"
	cfg.Gateway.Scheduling.FallbackWaitTimeout = 2 * time.Second
	cfg.Gateway.Scheduling.FallbackMaxWaiting = 4
	cfg.Gateway.Scheduling.StickySessionWaitTimeout = 2 * time.Second
	cfg.Gateway.Scheduling.StickySessionMaxWaiting = 4
	cfg.Gateway.Scheduling.LoadBatchEnabled = true
	cfg.Gateway.OpenAIWS.SourcePreconnectEnabled = true
	cfg.Gateway.OpenAIWS.Enabled = true
	cfg.Gateway.OpenAIWS.OAuthEnabled = true
	cfg.Gateway.OpenAIWS.ResponsesWebsocketsV2 = true
	cfg.Gateway.OpenAIWS.ModeRouterV2Enabled = true
	cfg.Gateway.OpenAIWS.IngressModeDefault = mode
	cfg.Gateway.OpenAIWS.ExactFidelityEnabled = true
	cfg.Gateway.OpenAIWS.SessionDisableEnabled = true
	cfg.Gateway.OpenAIWS.StoreDisabledConnMode = "strict"
	cfg.Gateway.OpenAIWS.MaxConnsPerAccount = 8
	cfg.Gateway.OpenAIWS.MaxIdlePerAccount = 8
	cfg.Gateway.OpenAIWS.DialTimeoutSeconds = 5
	cfg.Gateway.OpenAIWS.ReadTimeoutSeconds = 5
	cfg.Gateway.OpenAIWS.WriteTimeoutSeconds = 5
	cfg.Gateway.OpenAIWS.ClientFirstMessageTimeoutSeconds = 5
	cfg.Gateway.OpenAIWS.MaxIngressConnectionsPerAPIKey = 4
	if wrapHTTP != nil {
		require.Equal(t, "http", mode)
		cfg.Gateway.OpenAIWS.SourcePreconnectEnabled = false
		cfg.Gateway.OpenAIWS.Enabled = false
		cfg.Gateway.OpenAIWS.OAuthEnabled = false
		cfg.Gateway.OpenAIMissingReasoningRecoveryEnabled = true
	}
	disableTibo := false
	cfg.Gateway.OpenAITiboRoute.Enabled = &disableTibo
	schedulerCache := repository.NewSchedulerCache(store.redis)
	groups := repository.NewGroupRepository(store.ent, store.db)
	users := repository.NewUserRepository(store.ent, store.db)
	keys := repository.NewAPIKeyRepository(store.ent, store.db)
	subs := repository.NewUserSubscriptionRepository(store.ent)
	rates := repository.NewUserGroupRateRepository(store.db)
	usage := repository.NewUsageLogRepository(store.ent, store.db)
	usageBilling := repository.NewUsageBillingRepository(store.ent, store.db)
	settings := service.NewSettingService(repository.NewSettingRepository(store.ent), cfg)
	keyService := service.NewAPIKeyService(keys, users, groups, subs, rates, repository.NewAPIKeyCache(store.redis), cfg)
	keyService.SetConcurrencyService(f.concurrency)
	billingCache := service.NewBillingCacheService(repository.NewBillingCache(store.redis), users, subs, keys, repository.NewUserRPMCache(store.redis), rates, cfg, repository.NewUserPlatformQuotaServiceAdapter(repository.NewUserPlatformQuotaRepository(store.ent)))
	t.Cleanup(billingCache.Stop)
	subscriptions := service.NewSubscriptionService(groups, subs, billingCache, store.ent, cfg)
	t.Cleanup(subscriptions.Stop)
	snapshot := service.NewSchedulerSnapshotService(schedulerCache, repository.NewSchedulerOutboxRepository(store.db), accounts, groups, cfg)
	timingWheel, err := service.NewTimingWheelService()
	require.NoError(t, err)
	t.Cleanup(timingWheel.Stop)
	deferred := service.NewDeferredService(accounts, timingWheel, time.Minute)
	deferred.Start()
	t.Cleanup(deferred.Stop)
	rateLimit := service.NewRateLimitService(accounts, usage, cfg, repository.NewTempUnschedCache(store.redis))
	rateLimit.SetSettingService(settings)
	httpUpstream := repository.NewHTTPUpstream(cfg)
	if wrapHTTP != nil {
		httpUpstream = wrapHTTP(httpUpstream)
	}
	gateway := service.NewOpenAIGatewayService(accounts, usage, usageBilling, users, subs, rates, repository.NewGatewayCache(store.redis), cfg, snapshot, f.concurrency, service.NewBillingService(cfg, nil), rateLimit, billingCache, httpUpstream, deferred, tokenProvider, nil, nil, nil, nil, settings, nil)
	t.Cleanup(func() { gateway.StopOpenAICodexTicketHarvester(); gateway.CloseOpenAIWSPool() })
	h := handler.NewOpenAIGatewayHandler(gateway, f.concurrency, billingCache, keyService, f.workers, nil, nil, nil, cfg)
	router := gin.New()
	routes.RegisterGatewayRoutes(router, &handler.Handlers{OpenAIGateway: h, Gateway: &handler.GatewayHandler{}, AsyncImage: &handler.AsyncImageHandler{}}, middleware.NewAPIKeyAuthMiddleware(keyService, subscriptions, cfg), keyService, subscriptions, nil, settings, nil, cfg)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.activeHandlers.Add(1)
		defer f.activeHandlers.Add(-1)
		router.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	return server
}

// A denied user must never reach the upstream. A valid user with an old
// session or a continuation may open the downstream socket only.
func deniedBeforePreconnect180(t *testing.T, ctx context.Context, f *codexIntegrationGateway,
	open func(string, string, func(http.Header)) (*websocket.Conn, *http.Response, error)) {
	t.Helper()
	before, frames := f.upstream.connectCount(), f.upstream.requestCount()
	require.Len(t, f.rejectedKeys, 2)
	for _, secret := range append([]string{"", "sk-integration-invalid"}, f.rejectedKeys...) {
		client, resp, err := open(uuid.NewString(), secret, nil)
		if client != nil {
			_ = client.CloseNow()
		}
		require.Error(t, err)
		require.NotNil(t, resp)
		require.Contains(t, []int{http.StatusUnauthorized, http.StatusForbidden}, resp.StatusCode)
	}
	f.testLedgerAndSlots(t)
	key := f.keys[0]
	cache := repository.NewGatewayCache(f.store.redis)
	for _, state := range []string{"same-owner", "other-owner", "cache-error", "resume", "lineage", "wrong-release"} {
		session := uuid.NewString()
		hash := "openai:" + service.DeriveSessionHashFromSeed(session)
		switch state {
		case "cache-error":
			// A present but unreadable value is not a cache miss.
			redisKey := fmt.Sprintf("sticky_session:%d:%s", *key.GroupID, hash)
			require.NoError(t, f.store.redis.Set(ctx, redisKey, "malformed", time.Minute).Err())
			_, err := cache.GetSessionAccountID(ctx, *key.GroupID, hash)
			require.Error(t, err)
			require.NotErrorIs(t, err, service.ErrStickySessionNotFound)
		case "same-owner", "other-owner":
			owner := f.accounts[0].ID
			if state == "other-owner" {
				owner = f.accounts[1].ID
			}
			require.NoError(t, cache.SetSessionAccountID(ctx, *key.GroupID, hash, owner, time.Minute))
		}
		client, _, err := open(session, key.Key, func(h http.Header) {
			switch state {
			case "resume":
				h.Set("X-Codex-Turn-State", "prior")
			case "lineage":
				h.Set("X-Codex-Turn-Metadata", `{"predecessor_response_ids":[],`+h.Get("X-Codex-Turn-Metadata")[1:])
			case "wrong-release":
				h.Set("Version", "0.177.3")
			}
		})
		require.NoError(t, err, state)
		_ = client.CloseNow()
		f.testLedgerAndSlots(t)
		require.Equal(t, before, f.upstream.connectCount(), state)
		require.Equal(t, frames, f.upstream.requestCount(), state)
	}
	require.Empty(t, f.upstream.errorsSnapshot())
}

func checkPreconnectTraffic180(t *testing.T, ctx context.Context, f *codexIntegrationGateway, entry codextransport.Status, rust bool, attempts, writes int) {
	t.Helper()
	after := codextransport.Snapshot(ctx)
	require.Equal(t, entry.HTTP, after.HTTP)
	require.Equal(t, entry.Fallback, after.Fallback)
	require.Equal(t, entry.SocketUnavailable, after.SocketUnavailable)
	require.Equal(t, "0.180.0", after.Version)
	require.Equal(t, entry.WS.TransportErrors, after.WS.TransportErrors)
	if rust {
		require.True(t, after.Healthy)
		require.False(t, after.Degraded)
		require.Equal(t, "all", after.Mode)
		require.Equal(t, "0.180.0", after.Protocol)
		require.Equal(t, entry.WS.GoAttempts, after.WS.GoAttempts)
		require.Equal(t, entry.WS.GoWrites, after.WS.GoWrites)
		require.EqualValues(t, attempts, after.WS.RustAttempts-entry.WS.RustAttempts)
		require.EqualValues(t, attempts, after.WS.RustResponses-entry.WS.RustResponses)
		require.EqualValues(t, writes, after.WS.RustWrites-entry.WS.RustWrites)
	} else {
		require.Equal(t, "off", after.Mode)
		require.Equal(t, entry.WS.RustAttempts, after.WS.RustAttempts)
		require.Equal(t, entry.WS.RustWrites, after.WS.RustWrites)
		require.EqualValues(t, attempts, after.WS.GoAttempts-entry.WS.GoAttempts)
		require.EqualValues(t, writes, after.WS.GoWrites-entry.WS.GoWrites)
	}
	require.Empty(t, f.upstream.errorsSnapshot())
}
