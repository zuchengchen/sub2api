//go:build integration && embed

package integration

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/handler"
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
	require.NoError(t, timezone.Init("UTC"))
	gin.SetMode(gin.TestMode)
	store := newCodexIntegrationStore(t)
	upstream := newCodexIntegrationUpstream(t)
	for _, mode := range []string{"passthrough", "ctx_pool"} {
		t.Run(mode, func(t *testing.T) {
			f := newCodexIntegrationGateway(t, store, upstream, mode)
			server := newCodexSourceIntegrationServer(t, f)
			ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
			defer cancel()
			key, account := f.keys[0], f.accounts[0]
			dial := func() (*websocket.Conn, string) {
				t.Helper()
				session := uuid.NewString()
				window := session + ":0"
				meta, err := json.Marshal(map[string]any{
					"model": "gpt-5.2", "session_id": session, "thread_id": session, "window_id": window,
					"window_number": 0, "request_kind": "prewarm", "history_initialization": "new",
					"turn_id": "", "thread_source": "user", "agent_name": "/root",
				})
				require.NoError(t, err)
				h := make(http.Header)
				h.Set("Authorization", "Bearer "+key.Key)
				h.Set("User-Agent", "codex_exec/0.0.0 (Linux; x86_64) terminal")
				h.Set("Originator", "codex_exec")
				h.Set("Version", "0.0.0")
				h.Set("session-id", session)
				h.Set("thread-id", session)
				h.Set("x-codex-window-id", window)
				h.Set("x-codex-turn-metadata", string(meta))
				conn, _, err := websocket.Dial(ctx, strings.Replace(server.URL, "http://", "ws://", 1)+"/backend-api/codex/responses", &websocket.DialOptions{HTTPHeader: h})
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
			// The disabled second binding still makes ownership ambiguous.
			conn, _ := dial()
			require.Equal(t, before, upstream.connectCount())
			checkSlots(0)
			_ = conn.CloseNow()
			f.testLedgerAndSlots(t)

			require.NoError(t, f.accountRepo.BindGroups(ctx, f.accounts[2].ID, []int64{*f.failoverKey.GroupID}))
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
			conn, _ = dial()
			require.Equal(t, before+1, upstream.connectCount())
			require.Equal(t, frames, upstream.requestCount())
			checkSlots(1)
			require.NoError(t, conn.Write(ctx, websocket.MessageText, []byte("{")))
			_, _, err = conn.Read(ctx)
			require.Equal(t, websocket.StatusPolicyViolation, websocket.CloseStatus(err))
			f.testLedgerAndSlots(t)
			require.Equal(t, frames, upstream.requestCount())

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
			require.Empty(t, upstream.errorsSnapshot())
		})
	}
}

// Keep the baseline fixture and its default-off configuration unchanged.
// This second server shares the store, scheduler cache and usage workers.
func newCodexSourceIntegrationServer(t *testing.T, f *codexIntegrationGateway) *httptest.Server {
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
