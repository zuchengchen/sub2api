package service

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
	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func nearLimitExtra(used float64, age time.Duration) map[string]any {
	return map[string]any{
		"codex_5h_used_percent":  used,
		"codex_5h_reset_at":      time.Now().Add(time.Hour).Format(time.RFC3339),
		"codex_usage_updated_at": time.Now().Add(-age).Format(time.RFC3339),
		"auto_pause_5h_disabled": true,
		"auto_pause_7d_disabled": true,
	}
}

func TestClassifyOpenAINearLimitCandidate_ThresholdAndStale(t *testing.T) {
	now := time.Now()
	fresh95 := &Account{ID: 1, Platform: PlatformOpenAI, Extra: nearLimitExtra(95, time.Minute)}
	cand, ok := classifyOpenAINearLimitCandidate(fresh95, now)
	require.True(t, ok)
	require.Equal(t, "5h", cand.window)
	require.Equal(t, 95.0, cand.usedPercent)

	below := &Account{ID: 2, Platform: PlatformOpenAI, Extra: nearLimitExtra(94.9, time.Minute)}
	_, ok = classifyOpenAINearLimitCandidate(below, now)
	require.False(t, ok)

	stale := &Account{ID: 3, Platform: PlatformOpenAI, Extra: nearLimitExtra(99, 3*time.Hour)}
	_, ok = classifyOpenAINearLimitCandidate(stale, now)
	require.False(t, ok)

	missing := &Account{ID: 4, Platform: PlatformOpenAI, Extra: map[string]any{"codex_5h_used_percent": 99.0}}
	_, ok = classifyOpenAINearLimitCandidate(missing, now)
	require.False(t, ok)

	grok := &Account{ID: 5, Platform: PlatformGrok, Extra: nearLimitExtra(99, time.Minute)}
	_, ok = classifyOpenAINearLimitCandidate(grok, now)
	require.False(t, ok)
}

func TestOpenAINearLimitHigherPriorityOrdering(t *testing.T) {
	a := openAINearLimitCandidate{account: &Account{ID: 2, Priority: 5}, usedPercent: 98, resetAt: time.Now().Add(2 * time.Hour)}
	b := openAINearLimitCandidate{account: &Account{ID: 1, Priority: 5}, usedPercent: 95, resetAt: time.Now().Add(time.Hour)}
	require.True(t, openAINearLimitHigherPriority(a, b))
	samePctEarlier := openAINearLimitCandidate{account: &Account{ID: 3, Priority: 5}, usedPercent: 98, resetAt: time.Now().Add(time.Hour)}
	require.True(t, openAINearLimitHigherPriority(samePctEarlier, a))
}

func TestNearLimitEffectiveOpenAIAccountConcurrencyCap(t *testing.T) {
	cfg := &config.Config{Gateway: config.GatewayConfig{OpenAINearLimitMaxConcurrency: 50}}
	acc := &Account{Concurrency: 100}
	require.Equal(t, 50, effectiveOpenAIAccountConcurrency(acc, cfg))
	acc.Concurrency = 10
	require.Equal(t, 10, effectiveOpenAIAccountConcurrency(acc, cfg))
	acc.Concurrency = 0
	require.Equal(t, 50, effectiveOpenAIAccountConcurrency(acc, cfg))
	require.Equal(t, defaultOpenAINearLimitMaxConcurrency, effectiveOpenAIAccountConcurrency(acc, &config.Config{}))
}

func TestOpenAINearLimitBackoffAndLease(t *testing.T) {
	resetOpenAI429TestState(t)
	acc := &Account{ID: 44, Platform: PlatformOpenAI, Extra: nearLimitExtra(96, time.Minute)}
	MarkOpenAINearLimit429(acc)
	require.False(t, canClaimOpenAINearLimitPreference(acc.ID, time.Now()))
	require.Nil(t, claimOpenAINearLimitPreference(acc.ID, time.Minute))
	require.True(t, canClaimOpenAINearLimitPreference(acc.ID, time.Now().Add(3*time.Second)))

	old := claimOpenAINearLimitPreference(45, -time.Second)
	require.NotNil(t, old)
	active := claimOpenAINearLimitPreference(45, time.Minute)
	require.NotNil(t, active)
	old()
	require.False(t, canClaimOpenAINearLimitPreference(45, time.Now()))
	active()
	require.True(t, canClaimOpenAINearLimitPreference(45, time.Now()))
	require.True(t, yieldOpenAINearLimitPreference(45))
	require.False(t, yieldOpenAINearLimitPreference(45))
}

func TestOpenAINearLimitTTFTBoundaryAndConcurrentSuccess(t *testing.T) {
	resetOpenAI429TestState(t)
	acc := &Account{ID: 45, Platform: PlatformOpenAI, Extra: nearLimitExtra(97, time.Minute)}
	cfg := &config.Config{Gateway: config.GatewayConfig{
		OpenAINearLimitTTFTThresholdMS:    1250,
		OpenAINearLimitTTFTBackoffSeconds: 10,
	}}
	updateOpenAINearLimitTTFTState(acc, 1250*time.Millisecond, cfg)
	require.True(t, canClaimOpenAINearLimitPreference(acc.ID, time.Now()))
	updateOpenAINearLimitTTFTState(acc, 1251*time.Millisecond, cfg)
	MarkOpenAINearLimit429(acc)
	updateOpenAINearLimitTTFTState(acc, time.Second, cfg)
	require.False(t, canClaimOpenAINearLimitPreference(acc.ID, time.Now().Add(5*time.Second)))
	require.True(t, canClaimOpenAINearLimitPreference(acc.ID, time.Now().Add(11*time.Second)))
}

func TestWithSkipOpenAINearLimitAccounts(t *testing.T) {
	ctx := WithSkipOpenAINearLimitAccounts(context.Background())
	require.True(t, skipOpenAINearLimitAccounts(ctx))
	require.False(t, skipOpenAINearLimitAccounts(context.Background()))
}

func TestOpenAINearLimitUnknownLoadKeepsPriority(t *testing.T) {
	resetOpenAI429TestState(t)
	ctx := context.Background()
	near := Account{
		ID: 41001, Platform: PlatformOpenAI, Type: AccountTypeAPIKey,
		Status: StatusActive, Schedulable: true, Concurrency: 1, Priority: 9,
		Extra: nearLimitExtra(98, time.Minute),
	}
	normal := Account{
		ID: 41002, Platform: PlatformOpenAI, Type: AccountTypeAPIKey,
		Status: StatusActive, Schedulable: true, Concurrency: 1, Priority: 0,
		Extra: map[string]any{
			"codex_5h_used_percent":  10.0,
			"codex_usage_updated_at": time.Now().Format(time.RFC3339),
		},
	}
	svc := &OpenAIGatewayService{
		accountRepo: schedulerTestOpenAIAccountRepo{accounts: []Account{near, normal}},
		cfg:         &config.Config{Gateway: config.GatewayConfig{OpenAINearLimitMaxConcurrency: 20}},
	}
	account, err := svc.SelectAccountForModelWithExclusions(ctx, nil, "", "gpt-5.1", nil)
	require.NoError(t, err)
	require.NotNil(t, account)
	require.Equal(t, int64(41002), account.ID)
}

func TestSelectAccountForModelWithExclusions_StaleSnapshotNotNearLimit(t *testing.T) {
	resetOpenAI429TestState(t)
	ctx := context.Background()
	stale := Account{
		ID: 41101, Platform: PlatformOpenAI, Type: AccountTypeAPIKey,
		Status: StatusActive, Schedulable: true, Concurrency: 1, Priority: 9,
		Extra: nearLimitExtra(99, 3*time.Hour),
	}
	fresh := Account{
		ID: 41102, Platform: PlatformOpenAI, Type: AccountTypeAPIKey,
		Status: StatusActive, Schedulable: true, Concurrency: 1, Priority: 0,
		Extra: map[string]any{
			"codex_5h_used_percent":  10.0,
			"codex_usage_updated_at": time.Now().Format(time.RFC3339),
		},
	}
	svc := &OpenAIGatewayService{
		accountRepo: schedulerTestOpenAIAccountRepo{accounts: []Account{stale, fresh}},
		cfg:         &config.Config{},
	}
	account, err := svc.SelectAccountForModelWithExclusions(ctx, nil, "", "gpt-5.1", nil)
	require.NoError(t, err)
	require.NotNil(t, account)
	require.Equal(t, int64(41102), account.ID, "stale 99% must not enter near-limit preference")
}

type recordingNearLimitSlotCache struct {
	schedulerTestConcurrencyCache
	lastID  int64
	lastMax int
}

func (c *recordingNearLimitSlotCache) AcquireAccountSlot(_ context.Context, accountID int64, maxConcurrency int, _ string) (bool, error) {
	c.lastID = accountID
	c.lastMax = maxConcurrency
	return true, nil
}

func TestOpenAINearLimitGenericGatewayUsesDBConcurrency(t *testing.T) {
	resetOpenAI429TestState(t)
	ctx := context.WithValue(context.Background(), ctxkey.ForcePlatform, PlatformOpenAI)
	near := Account{
		ID: 41201, Platform: PlatformOpenAI, Type: AccountTypeAPIKey,
		Status: StatusActive, Schedulable: true, Concurrency: 100,
		Extra: nearLimitExtra(96, time.Minute),
	}
	normal := near
	normal.ID, normal.Extra = 41202, nil
	slots := &recordingNearLimitSlotCache{}
	slots.loadMap = map[int64]*AccountLoadInfo{near.ID: {AccountID: near.ID, LoadRate: 2, CurrentConcurrency: 2}}
	svc := &GatewayService{
		accountRepo:        schedulerTestOpenAIAccountRepo{accounts: []Account{near, normal}},
		concurrencyService: NewConcurrencyService(slots),
		cfg:                &config.Config{Gateway: config.GatewayConfig{OpenAINearLimitMaxConcurrency: 20}},
	}
	svc.cfg.Gateway.Scheduling.LoadBatchEnabled = true
	selectID := func() int64 {
		got, err := svc.SelectAccountWithLoadAwareness(ctx, nil, "", "", nil, "", 0)
		require.NoError(t, err)
		require.NotNil(t, got)
		require.True(t, got.Acquired)
		require.Equal(t, got.Account.ID, slots.lastID)
		require.Equal(t, 100, slots.lastMax)
		got.ReleaseFunc()
		return got.Account.ID
	}
	require.Equal(t, near.ID, selectID())
	MarkOpenAINearLimit429(&near)
	slots.loadMap[normal.ID] = &AccountLoadInfo{AccountID: normal.ID, LoadRate: 6}
	require.Equal(t, normal.ID, selectID())
}

func TestStreamFirstTokenTimeoutDefaultAndOff(t *testing.T) {
	require.Equal(t, 60*time.Second, streamFirstTokenTimeout(nil))
	require.Equal(t, time.Duration(0), streamFirstTokenTimeout(&config.Config{}))
	require.Equal(t, 60*time.Second, streamFirstTokenTimeout(&config.Config{Gateway: config.GatewayConfig{StreamFirstTokenTimeout: 60}}))
	svc := &OpenAIGatewayService{cfg: &config.Config{Gateway: config.GatewayConfig{StreamFirstTokenTimeout: 60}}}
	require.Equal(t, 60*time.Second, svc.httpStreamFirstTokenTimeout())
}

func TestOpenAIHTTPStreamFirstTokenTimeoutIgnoresPreamble(t *testing.T) {
	gin.SetMode(gin.TestMode)
	svc := &OpenAIGatewayService{cfg: &config.Config{Gateway: config.GatewayConfig{
		StreamFirstTokenTimeout: 1,
		MaxLineSize:             defaultMaxLineSize,
	}}}
	pr, pw := io.Pipe()
	defer func() { _ = pw.Close() }()
	go func() {
		_, _ = pw.Write([]byte("data: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_http_tt\"}}\n\n"))
		_, _ = pw.Write([]byte("data: {\"type\":\"response.in_progress\",\"response\":{\"id\":\"resp_http_tt\"}}\n\n"))
		time.Sleep(3 * time.Second)
	}()
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: pr}

	_, err := svc.handleStreamingResponse(c.Request.Context(), resp, c, &Account{ID: 1, Platform: PlatformOpenAI}, time.Now(), "model", "model")
	require.Error(t, err)
	var failoverErr *UpstreamFailoverError
	require.ErrorAs(t, err, &failoverErr)
	require.Equal(t, http.StatusGatewayTimeout, failoverErr.StatusCode, "err=%v body=%s", err, string(failoverErr.ResponseBody))
	require.Contains(t, string(failoverErr.ResponseBody), "first_output_timeout")
}

func TestOpenAINearLimitPreferenceBoundaries(t *testing.T) {
	resetOpenAI429TestState(t)
	for _, tc := range []struct {
		name   string
		change func(*openAIAccountCandidateScore)
		prefer bool
	}{
		{"95-percent-and-five-points", nil, true},
		{"seven-day", func(c *openAIAccountCandidateScore) {
			c.account.Extra = nearLimitExtra(10, time.Minute)
			c.account.Extra["codex_7d_used_percent"] = 95.0
			c.account.Extra["codex_7d_reset_at"] = time.Now().Add(24 * time.Hour).Format(time.RFC3339)
		}, true},
		{"below-95", func(c *openAIAccountCandidateScore) { c.account.Extra = nearLimitExtra(94.99, time.Minute) }, false},
		{"exhausted", func(c *openAIAccountCandidateScore) { c.account.Extra = nearLimitExtra(100, time.Minute) }, false},
		{"cooling", func(c *openAIAccountCandidateScore) { MarkOpenAINearLimit429(c.account) }, false},
		{"six-points", func(c *openAIAccountCandidateScore) { c.loadInfo.LoadRate++ }, false},
		{"one-waiter", func(c *openAIAccountCandidateScore) { c.loadInfo.WaitingCount++ }, false},
		{"unknown-load", func(c *openAIAccountCandidateScore) { c.loadKnown = false }, false},
		{"full", func(c *openAIAccountCandidateScore) { c.loadInfo.CurrentConcurrency = c.account.Concurrency }, false},
		{"priority", func(c *openAIAccountCandidateScore) { c.account.Priority++ }, false},
		{"worse-errors", func(c *openAIAccountCandidateScore) { c.errorRate = 0.1 }, false},
		{"worse-ttft", func(c *openAIAccountCandidateScore) { c.ttft++ }, false},
		{"unmeasured-ttft", func(c *openAIAccountCandidateScore) { c.hasTTFT = false }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resetOpenAI429TestState(t)
			regular := &Account{ID: 42100, Platform: PlatformOpenAI, Concurrency: 20}
			near := &Account{ID: 42101, Platform: PlatformOpenAI, Concurrency: 20, Extra: nearLimitExtra(95, time.Minute)}
			pool := []openAIAccountCandidateScore{
				{account: regular, loadInfo: &AccountLoadInfo{AccountID: regular.ID, LoadRate: 10, CurrentConcurrency: 2}, loadKnown: true, hasTTFT: true, ttft: 100},
				{account: near, loadInfo: &AccountLoadInfo{AccountID: near.ID, LoadRate: 15, CurrentConcurrency: 3}, loadKnown: true, hasTTFT: true, ttft: 100},
			}
			if tc.change != nil {
				tc.change(&pool[1])
			}
			i := openAINearLimitPreferredIndex(nil, pool[0], len(pool), func(i int) openAIAccountCandidateScore { return pool[i] })
			require.Equal(t, tc.prefer, i == 1)
		})
	}
}

func TestOpenAINearLimitLegacyBatchFairnessAndRelease(t *testing.T) {
	resetOpenAI429TestState(t)
	ctx := context.Background()
	near := Account{ID: 42201, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Status: StatusActive, Schedulable: true, Concurrency: 100, Extra: nearLimitExtra(98, time.Minute)}
	normal := near
	normal.ID, normal.Extra = 42202, nil
	var released []int64
	cache := &recordingNearLimitSlotCache{}
	cache.releasedIDs = &released
	cache.loadMap = map[int64]*AccountLoadInfo{near.ID: {AccountID: near.ID, LoadRate: 5, CurrentConcurrency: 5}}
	svc := &OpenAIGatewayService{accountRepo: schedulerTestOpenAIAccountRepo{accounts: []Account{near, normal}}, concurrencyService: NewConcurrencyService(cache), cfg: &config.Config{}}
	svc.cfg.Gateway.Scheduling.LoadBatchEnabled = true
	svc.cfg.Gateway.OpenAINearLimitMaxConcurrency = 10
	pick := func(ctx context.Context, want int64, limit int) *AccountSelectionResult {
		got, err := svc.SelectAccountWithLoadAwareness(ctx, nil, "", "gpt-5.1", nil)
		require.NoError(t, err)
		require.NotNil(t, got)
		require.True(t, got.Acquired)
		require.Equal(t, want, got.Account.ID)
		require.Equal(t, limit, cache.lastMax)
		return got
	}
	pick(WithSkipOpenAINearLimitAccounts(ctx), normal.ID, 100).ReleaseFunc()
	first := pick(ctx, near.ID, 10)
	pick(ctx, normal.ID, 100).ReleaseFunc() // same probe cannot be claimed concurrently
	first.ReleaseFunc()
	first.ReleaseFunc()
	pick(ctx, normal.ID, 100).ReleaseFunc() // ordinary turn after the bonus
	pick(ctx, near.ID, 10).ReleaseFunc()
	require.Equal(t, []int64{normal.ID, normal.ID, near.ID, normal.ID, near.ID}, released)
}

func TestOpenAINearLimitPreservesSessionAndPreviousOwner(t *testing.T) {
	for _, mode := range []string{"legacy", "advanced", "weighted", "composite"} {
		t.Run(mode, func(t *testing.T) {
			resetOpenAI429TestState(t)
			resetOpenAIAdvancedSchedulerSettingCacheForTest()
			t.Cleanup(resetOpenAIAdvancedSchedulerSettingCacheForTest)
			ctx := context.Background()
			groupID := int64(42300)
			platform := PlatformOpenAI
			if mode == "composite" {
				ctx = WithCompositeCandidatePlatforms(ctx, []string{PlatformDeepseek, PlatformOpenAI})
				platform = PlatformDeepseek
			}
			owner := compositePoolTestAccount(42301, platform, groupID, 0, map[string]any{"my-model": "gpt-4o"})
			if mode == "composite" {
				owner.Credentials = map[string]any{"model_mapping": map[string]any{"my-model": "deepseek-chat"}}
			}
			near := compositePoolTestAccount(42302, PlatformOpenAI, groupID, 0, map[string]any{"my-model": "gpt-4o"})
			near.Extra = nearLimitExtra(99, time.Minute)
			cache := &schedulerTestGatewayCache{sessionBindings: map[string]int64{"openai:near-session": owner.ID}}
			svc := newCompositePoolTestService([]Account{near, owner}, cache)
			svc.cfg.Gateway.Scheduling.LoadBatchEnabled = true
			svc.cfg.Gateway.OpenAIWS.LBTopK = 2
			if mode == "advanced" || mode == "weighted" {
				svc.rateLimitService = newOpenAIAdvancedSchedulerRateLimitService("true", map[bool]string{true: "true", false: "false"}[mode == "weighted"])
			}
			var acquired, released []int64
			svc.concurrencyService = NewConcurrencyService(schedulerTestConcurrencyCache{acquiredIDs: &acquired, releasedIDs: &released})
			got, decision, err := svc.SelectAccountWithScheduler(ctx, &groupID, "", "near-session", "my-model", nil, OpenAIUpstreamTransportAny, false)
			require.NoError(t, err)
			require.NotNil(t, got)
			require.Equal(t, owner.ID, got.Account.ID)
			require.True(t, decision.StickySessionHit)
			got.ReleaseFunc()
			store := svc.getOpenAIWSStateStore()
			require.NoError(t, store.BindResponseAccount(ctx, groupID, "resp_near_owner", owner.ID, time.Hour))
			got, decision, err = svc.SelectAccountWithScheduler(ctx, &groupID, "resp_near_owner", "", "my-model", nil, OpenAIUpstreamTransportAny, false)
			require.NoError(t, err)
			require.NotNil(t, got)
			require.Equal(t, owner.ID, got.Account.ID)
			require.True(t, decision.StickyPreviousHit)
			got.ReleaseFunc()
			require.Equal(t, []int64{owner.ID, owner.ID}, acquired)
			require.Equal(t, acquired, released)
		})
	}
}

func TestOpenAINearLimitResetOptInDoesNotAuthorizeCredits(t *testing.T) {
	extra := nearLimitExtra(100, time.Minute)
	extra[OpenAIAutoResetCreditEnabledExtraKey] = true
	extra[OpenAIAutoResetCreditOptInVersionExtraKey] = openAIAutoResetCreditOptInVersion
	extra[OpenAIAutoResetCredit5hDisabledExtraKey] = true
	account := &Account{ID: 42401, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Extra: extra}
	require.True(t, ResolveOpenAIAutoResetCreditConfig(account).Enabled)
	paused, decision := shouldAutoPauseOpenAIAccountByQuota(context.Background(), account)
	require.True(t, paused)
	require.Equal(t, "credits_guard_exhausted_5h", decision.reason)
}

func TestOpenAINearLimitLegacyStickyWaitLimits(t *testing.T) {
	const ownerID, otherID = int64(42401), int64(42402)
	for _, gateway := range []string{"openai", "generic"} {
		for _, tc := range []struct {
			name             string
			batch, available bool
			otherWaiting     int
			wantID           int64
		}{
			{"no batch", false, false, 0, ownerID},
			{"all queues full", true, false, 100, ownerID},
			{"alternative queue", true, false, 99, otherID},
			{"immediate spillover", true, true, 0, otherID},
		} {
			t.Run(gateway+"/"+tc.name, func(t *testing.T) {
				resetOpenAI429TestState(t)
				owner := Account{ID: ownerID, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Status: StatusActive,
					Schedulable: true, Concurrency: 1, Extra: nearLimitExtra(96, time.Minute)}
				other := owner
				other.ID, other.Priority, other.Extra = otherID, 10, nil
				repo := schedulerTestOpenAIAccountRepo{accounts: []Account{owner, other}}
				cfg := capacitySchedulerConfig(1)
				cfg.Gateway.Scheduling.LoadBatchEnabled = tc.batch
				otherLoad := &AccountLoadInfo{AccountID: otherID}
				if !tc.available {
					otherLoad.CurrentConcurrency, otherLoad.LoadRate, otherLoad.WaitingCount = 1, 100, tc.otherWaiting
				}
				slots := NewConcurrencyService(schedulerTestConcurrencyCache{
					acquireResults: map[int64]bool{ownerID: false, otherID: tc.available},
					waitCounts:     map[int64]int{ownerID: 3, otherID: tc.otherWaiting},
					loadMap:        map[int64]*AccountLoadInfo{ownerID: {AccountID: ownerID, CurrentConcurrency: 1, LoadRate: 100, WaitingCount: 3}, otherID: otherLoad},
				})
				cache := &schedulerTestGatewayCache{sessionBindings: map[string]int64{"sticky": ownerID, "openai:sticky": ownerID}}
				ctx := context.WithValue(t.Context(), ctxkey.ForcePlatform, PlatformOpenAI)
				var got *AccountSelectionResult
				var err error
				if gateway == "generic" {
					svc := &GatewayService{cfg: cfg, accountRepo: repo, cache: cache, concurrencyService: slots}
					got, err = svc.SelectAccountWithLoadAwareness(ctx, nil, "sticky", "gpt-5.1", nil, "", 0)
				} else {
					svc := &OpenAIGatewayService{cfg: cfg, accountRepo: repo, cache: cache, concurrencyService: slots}
					got, err = svc.SelectAccountWithLoadAwareness(ctx, nil, "sticky", "gpt-5.1", nil)
				}
				require.NoError(t, err)
				require.NotNil(t, got)
				require.Equal(t, tc.wantID, got.Account.ID)
				require.Equal(t, tc.available, got.Acquired)
				require.Equal(t, ownerID, cache.sessionBindings["openai:sticky"])
				require.Equal(t, ownerID, cache.sessionBindings["sticky"])
				if got.Acquired {
					got.ReleaseFunc()
					return
				}
				require.NotNil(t, got.WaitPlan)
				if tc.wantID == ownerID {
					require.Equal(t, 3, got.WaitPlan.MaxWaiting)
					require.Equal(t, cfg.Gateway.Scheduling.StickySessionWaitTimeout, got.WaitPlan.Timeout)
				} else {
					require.Equal(t, 100, got.WaitPlan.MaxWaiting)
					require.Equal(t, cfg.Gateway.Scheduling.FallbackWaitTimeout, got.WaitPlan.Timeout)
				}
			})
		}
	}
}

func TestOpenAINearLimitConcurrentProbeRelease(t *testing.T) {
	resetOpenAI429TestState(t)
	account := &Account{ID: 42501, Platform: PlatformOpenAI, Extra: nearLimitExtra(96, time.Minute)}
	const contenders = 16
	var releases atomic.Int32
	var wg sync.WaitGroup
	winners := make(chan func(), contenders)
	for range contenders {
		wg.Go(func() {
			result := &AcquireResult{Acquired: true, ReleaseFunc: func() { releases.Add(1) }}
			if bindOpenAINearLimitProbe(account, result, nil) {
				winners <- result.ReleaseFunc
			}
		})
	}
	wg.Wait()
	require.Len(t, winners, 1)
	require.Equal(t, int32(contenders-1), releases.Load())
	release := <-winners
	wg.Go(release)
	wg.Go(release)
	wg.Wait()
	require.Equal(t, int32(contenders), releases.Load())
	require.True(t, canClaimOpenAINearLimitPreference(account.ID, time.Now()))
	require.True(t, yieldOpenAINearLimitPreference(account.ID))
	require.False(t, yieldOpenAINearLimitPreference(account.ID))
}

func TestOpenAINearLimitSharedPoolStillRequiresPrivacy(t *testing.T) {
	groupID := int64(426)
	owner := capacitySchedulerAccount(42601, groupID+1, 1, 0)
	owner.Extra = nearLimitExtra(97, time.Minute)
	other := capacitySchedulerAccount(42602, groupID, 1, 1)
	other.Extra = map[string]any{"privacy_mode": PrivacyModeTrainingOff}
	for _, batch := range []bool{false, true} {
		t.Run(map[bool]string{false: "simple", true: "batch"}[batch], func(t *testing.T) {
			resetOpenAI429TestState(t)
			cfg := capacitySchedulerConfig(1)
			cfg.RunMode = config.RunModeSimple
			cfg.Gateway.Scheduling.LoadBatchEnabled = batch
			repo := &guardianAffinityAccountRepo{schedulerGroupAwareOpenAIAccountRepo: schedulerGroupAwareOpenAIAccountRepo{
				schedulerTestOpenAIAccountRepo{accounts: []Account{owner, other}}}}
			var acquired []int64
			svc := &GatewayService{cfg: cfg, accountRepo: repo,
				cache:              &schedulerTestGatewayCache{sessionBindings: map[string]int64{"sticky": owner.ID}},
				concurrencyService: NewConcurrencyService(schedulerTestConcurrencyCache{acquiredIDs: &acquired})}
			ctx := context.WithValue(t.Context(), ctxkey.Group, &Group{ID: groupID, Platform: PlatformOpenAI, Status: StatusActive, Hydrated: true, RequirePrivacySet: true})
			ctx = context.WithValue(ctx, ctxkey.ForcePlatform, PlatformOpenAI)
			got, err := svc.SelectAccountWithLoadAwareness(ctx, &groupID, "sticky", "", nil, "", 0)
			require.NoError(t, err)
			require.NotNil(t, got)
			require.True(t, got.Acquired)
			got.ReleaseFunc()
			require.Zero(t, repo.setErrorCalls, "privacy is scoped to this group")
			require.Equal(t, []int64{other.ID}, acquired)
		})
	}
}
