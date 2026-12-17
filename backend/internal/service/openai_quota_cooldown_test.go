//go:build unit

package service

import (
	"context"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

type quotaCooldownTestRepo struct {
	AccountRepository
	mu      sync.Mutex
	account Account
	settled chan struct{}
}

func (r *quotaCooldownTestRepo) GetByID(context.Context, int64) (*Account, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	a := r.account
	a.Extra = cloneExtraJSON(r.account.Extra)
	return &a, nil
}

func (r *quotaCooldownTestRepo) SetOpenAIQuotaCooldown(_ context.Context, _ int64, until time.Time, provisional bool, expected *time.Time) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if expected != nil && (r.account.RateLimitedAt == nil || !r.account.RateLimitedAt.Equal(*expected)) {
		return false, nil
	}
	now := time.Now()
	// Match SetOpenAIQuotaCooldown. A later provisional timestamp during
	// an active quota window does not install a second lookup generation.
	if provisional && !persistedOpenAIQuotaDeadline(&r.account, now).IsZero() {
		return false, nil
	}
	if r.account.RateLimitResetAt != nil && !until.After(*r.account.RateLimitResetAt) {
		return false, nil
	}
	r.account.RateLimitedAt, r.account.RateLimitResetAt = &now, &until
	r.account.Extra = map[string]any{OpenAIQuotaCooldownExtraKey: float64(until.Unix()), OpenAIQuotaProvisionalExtraKey: provisional}
	if expected != nil {
		close(r.settled)
	}
	return true, nil
}

func (r *quotaCooldownTestRepo) ClearOpenAIRateLimitIfObserved(_ context.Context, a *Account, _ bool) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	defer close(r.settled)
	if r.account.RateLimitedAt == nil || !r.account.RateLimitedAt.Equal(*a.RateLimitedAt) {
		return false, nil
	}
	r.account.RateLimitedAt, r.account.RateLimitResetAt = nil, nil
	delete(r.account.Extra, OpenAIQuotaCooldownExtraKey)
	return true, nil
}

func TestOpenAIQuotaSignalRequiresAccountEvidence(t *testing.T) {
	a := &Account{Platform: PlatformOpenAI, Type: AccountTypeOAuth}
	for _, tc := range []struct {
		body string
		hard bool
	}{
		{`{"error":{"type":"usage_limit_reached","message":"The usage limit has been reached"}}`, true},
		{`{"type":"response.failed","response":{"status":"failed","error":{"code":"usage_limit_reached"}}}`, true},
		{`{"type":"error","code":"usage_limit_reached","message":"quota exhausted"}`, true},
		{`{"error":{"code":"rate_limit_exceeded","message":"The usage limit has been reached"}}`, false},
		{`{"error":{"code":"turn_rate_limit_exceeded","message":"usage_limit_reached"}}`, false},
		{`{"error":{"type":"usage_limit_reached","message":"rate limit for limit gpt-image"}}`, false},
		{`{"error":{"code":"usage_limit_reached","code":"rate_limit_exceeded"}}`, false},
	} {
		_, ok := openAIQuotaSignal(a, 429, []byte(tc.body))
		require.Equal(t, tc.hard, ok, tc.body)
	}
	body := []byte(`{"error":{"type":"usage_limit_reached","resets_at":-1,"resets_in_seconds":"900"}}`)
	e, ok := openAIQuotaSignal(a, 429, body)
	require.True(t, ok)
	now := time.Now().Truncate(time.Second)
	until, known := openAIQuotaDeadline(e, nil, now)
	require.True(t, known)
	require.True(t, now.Add(15*time.Minute).Equal(until))
	for _, other := range []*Account{{Platform: PlatformGrok, Type: AccountTypeOAuth}, {Platform: PlatformOpenAI, Type: AccountTypeAPIKey}, {Platform: PlatformOpenAI, Type: AccountTypeSetupToken}} {
		_, ok := openAIQuotaSignal(other, 429, body)
		require.False(t, ok)
	}
}

func TestOpenAIQuotaCooldownMissingResetCoalescesAndRechecks(t *testing.T) {
	for _, state := range []string{"exhausted", "available", "newer_rejection", "next_second"} {
		run := func(t *testing.T) {
			ctx := context.Background()
			a := Account{ID: 13501, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Status: StatusActive, Schedulable: true}
			repo := &quotaCooldownTestRepo{account: a, settled: make(chan struct{})}
			s := NewRateLimitService(repo, nil, nil, nil)
			gateway := &OpenAIGatewayService{rateLimitService: s}
			started, resume := make(chan struct{}), make(chan struct{})
			var calls atomic.Int32
			s.openAIQuotaUsage = func(context.Context, int64) (*OpenAIQuotaUsage, error) {
				if calls.Add(1) == 1 {
					close(started)
				}
				<-resume
				w := &OpenAIRateLimitWindow{UsedPercent: 15, ResetAfterSeconds: 3600, LimitWindowSeconds: 18000}
				if state == "exhausted" {
					w.UsedPercent = 100
				}
				return &OpenAIQuotaUsage{RateLimit: &OpenAIRateLimit{Allowed: state != "exhausted", LimitReached: state == "exhausted", PrimaryWindow: w}}, nil
			}
			body := []byte(`{"error":{"type":"usage_limit_reached"}}`)
			require.True(t, gateway.handleOpenAIAccountUpstreamError(ctx, &a, 429, nil, body))
			select {
			case <-started:
			case <-time.After(2 * time.Second):
				t.Fatal("quota query did not start")
			}
			if state == "next_second" {
				// Cross the Unix-second boundary while the first query is blocked.
				time.Sleep(time.Second)
			}
			for range 5 {
				require.True(t, gateway.handleOpenAIAccountUpstreamError(ctx, &a, 429, nil, body))
			}
			synctest.Wait()
			inFlight := calls.Load()
			stale := a
			gateway.ReportOpenAIAccountScheduleResult(&stale, "gpt-5.2", true, nil)
			require.True(t, gateway.isOpenAIAccountRequestRuntimeBlocked(&stale, "gpt-5.2", false))
			raw := []byte(`{"type":"response.create","model":"gpt-5.2","input":"second turn"}`)
			payload, wrapped := OpenAIWSCurrentTurnRetryPayload(gateway.quotaFailureForWSTurn(ctx, &stale, raw, "gpt-5.2", "gpt-5.2"))
			require.True(t, wrapped)
			require.Equal(t, raw, payload)
			fail := gateway.newOpenAIAccountFailoverError(&a, 429, nil, body, "", false, true)
			require.False(t, fail.RetryableOnSameAccount)
			require.True(t, fail.ShouldRetryNextAccount())
			require.WithinDuration(t, time.Now().Add(time.Minute), fail.QuotaResetAt, 2*time.Second)
			if state == "newer_rejection" {
				// Distinct generation for the conditional write below.
				time.Sleep(time.Microsecond)
				known := []byte(fmt.Sprintf(`{"type":"error","error":{"code":"usage_limit_reached","resets_at":%d}}`, time.Now().Add(2*time.Hour).Unix()))
				require.True(t, s.HandleUpstreamError(ctx, &a, http.StatusTooManyRequests, nil, known))
			}
			close(resume)
			select {
			case <-repo.settled:
			case <-time.After(2 * time.Second):
				t.Fatal("quota query did not settle")
			}
			synctest.Wait()
			require.Equal(t, int32(1), inFlight)
			require.Equal(t, int32(1), calls.Load())
			switch state {
			case "next_second":
				// The earlier available result cannot clear a newer local rejection.
				pending := gateway.quotaCooldownFailure(&stale)
				require.NotNil(t, pending)
				require.True(t, pending.QuotaResetAt.Equal(time.Now().Add(time.Minute)))
			case "available":
				require.Eventually(t, func() bool { return gateway.quotaCooldownFailure(&stale) == nil }, time.Second, time.Millisecond)
			case "newer_rejection":
				require.Greater(t, time.Until(gateway.quotaCooldownFailure(&stale).QuotaResetAt), 119*time.Minute)
			case "exhausted":
				require.Eventually(t, func() bool { return time.Until(gateway.quotaCooldownFailure(&stale).QuotaResetAt) > 59*time.Minute }, time.Second, time.Millisecond)
			}
		}
		t.Run(state, func(t *testing.T) { synctest.Test(t, run) })
	}
}

type quotaRecoverySnapshotCache struct {
	SchedulerCache
	account *Account
}

func (c quotaRecoverySnapshotCache) GetAccount(context.Context, int64) (*Account, error) {
	return c.account, nil
}

func TestOpenAIQuotaRecoveryInvalidatesOldWebSocketAndReplicaCooldown(t *testing.T) {
	now := time.Now()
	limitedAt, resetAt := now.Add(-time.Hour), now.Add(time.Hour).Truncate(time.Second)
	stale := &Account{ID: 42, Platform: PlatformOpenAI, Type: AccountTypeOAuth, RateLimitedAt: &limitedAt, RateLimitResetAt: &resetAt,
		Extra: map[string]any{OpenAIQuotaCooldownExtraKey: resetAt.Unix()}}
	recovered := &Account{ID: stale.ID, Platform: stale.Platform, Type: stale.Type,
		Extra: map[string]any{OpenAIQuotaRecoveredAtExtraKey: now.UnixMicro()}}
	replica := NewRateLimitService(nil, nil, nil, nil)
	replica.extendLocalOpenAIQuota(stale.ID, resetAt, limitedAt)
	cache := &quotaRecoverySnapshotCache{account: stale}
	gateway := &OpenAIGatewayService{rateLimitService: replica, schedulerSnapshot: &SchedulerSnapshotService{cache: cache}}
	checkWSTurn := func() error {
		return gateway.quotaFailureForWSTurn(t.Context(), stale, nil, "gpt-6.2-astra", "gpt-6.2-astra")
	}
	require.Error(t, checkWSTurn())
	cache.account = &Account{ID: recovered.ID, Platform: recovered.Platform, Type: recovered.Type}
	require.Error(t, checkWSTurn(), "an empty older scheduler snapshot cannot lift a known rejection")
	cache.account = recovered
	require.NoError(t, checkWSTurn(), "a recovery from another replica invalidates both stale gates")
	_, cached := replica.openAIQuotaUntil.Load(stale.ID)
	require.False(t, cached)

	// A later rejection may have the identical reset time. The old recovery
	// watermark only supersedes the earlier observation.
	replica.extendLocalOpenAIQuota(stale.ID, resetAt, now.Add(time.Second))
	require.Error(t, checkWSTurn())
}

func TestOpenAIWebSocketTurnRechecksAccountAvailability(t *testing.T) {
	for _, tc := range []struct {
		name        string
		platform    string
		accountType string
		plan        string
		status      string
		unavailable bool
	}{
		{"Free OAuth", PlatformOpenAI, AccountTypeOAuth, " Free ", AccountStatusInactive, true},
		{"Free setup token", PlatformOpenAI, AccountTypeSetupToken, "free", StatusActive, true},
		{"paid but still inactive", PlatformOpenAI, AccountTypeOAuth, "plus", AccountStatusInactive, true},
		{"active paid OAuth", PlatformOpenAI, AccountTypeOAuth, "plus", StatusActive, false},
		{"OpenAI API key", PlatformOpenAI, AccountTypeAPIKey, "free", StatusActive, false},
		{"Grok OAuth", PlatformGrok, AccountTypeOAuth, "free", StatusActive, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stale := &Account{ID: 42, Platform: tc.platform, Type: tc.accountType, Status: StatusActive,
				Schedulable: true, Credentials: map[string]any{"plan_type": "plus"}}
			cache := &quotaRecoverySnapshotCache{account: stale}
			gateway := &OpenAIGatewayService{schedulerSnapshot: &SchedulerSnapshotService{cache: cache}}
			turn := []byte(`{"type":"response.create","model":"gpt-5.2","input":"second turn"}`)
			require.NoError(t, gateway.quotaFailureForWSTurn(t.Context(), stale, turn, "gpt-5.2", "gpt-5.2"))

			latest := *stale
			latest.Status = tc.status
			latest.Schedulable = tc.status == StatusActive
			latest.Credentials = map[string]any{"plan_type": tc.plan}
			cache.account = &latest
			err := gateway.quotaFailureForWSTurn(t.Context(), stale, turn, "gpt-5.2", "gpt-5.2")
			if !tc.unavailable {
				require.NoError(t, err)
				return
			}
			var failure *UpstreamFailoverError
			require.ErrorAs(t, err, &failure)
			require.Equal(t, http.StatusServiceUnavailable, failure.StatusCode)
			require.Equal(t, OpenAIUpstreamAccessStateReason, failure.Reason)
			require.False(t, failure.RetryableOnSameAccount)
			require.True(t, failure.ShouldRetryNextAccount())
			retry, wrapped := OpenAIWSCurrentTurnRetryPayload(err)
			require.True(t, wrapped)
			require.Equal(t, turn, retry)

			boundTurn := []byte(`{"type":"response.create","model":"gpt-5.2","input":"next","previous_response_id":"resp_bound"}`)
			retry, wrapped = OpenAIWSCurrentTurnRetryPayload(gateway.quotaFailureForWSTurn(t.Context(), stale, boundTurn, "gpt-5.2", "gpt-5.2"))
			require.True(t, wrapped)
			require.Empty(t, retry)
		})
	}
}

func TestOpenAIWebSocketTurnRechecksOnlyFinalModelCooldown(t *testing.T) {
	for _, accountType := range []string{AccountTypeOAuth, AccountTypeAPIKey} {
		t.Run(accountType, func(t *testing.T) {
			stale := &Account{ID: 43, Platform: PlatformOpenAI, Type: accountType, Status: StatusActive, Schedulable: true,
				Credentials: map[string]any{"model_mapping": map[string]any{"public": "target", "target": "other"}}}
			latest := *stale
			cache := &quotaRecoverySnapshotCache{account: &latest}
			gateway := &OpenAIGatewayService{schedulerSnapshot: &SchedulerSnapshotService{cache: cache}}
			turn := []byte(`{"type":"response.create","input":"second turn"}`)
			check := func(payload []byte, model string) error {
				return gateway.quotaFailureForWSTurn(t.Context(), stale, payload, "public", model)
			}
			require.NoError(t, check(turn, "target"))
			now := time.Now()
			setAccountModelRateLimitSnapshot(&latest, "target", now.Add(time.Hour), string(OpenAIModelUnavailableReason), now)
			err := check(turn, "target")
			var failure *UpstreamFailoverError
			require.ErrorAs(t, err, &failure)
			require.True(t, IsOpenAIModelUnavailableFailover(failure))
			require.False(t, failure.ShouldReportAccountScheduleFailure())
			require.False(t, failure.RetryableOnSameAccount)
			require.True(t, failure.ShouldRetryNextAccount())
			retry, wrapped := OpenAIWSCurrentTurnRetryPayload(err)
			require.True(t, wrapped)
			require.JSONEq(t, `{"type":"response.create","model":"public","input":"second turn"}`, string(retry))
			require.NoError(t, check(turn, "other"))
			require.False(t, gateway.isOpenAIAccountRuntimeBlocked(&latest))

			for _, payload := range [][]byte{nil, []byte(`{"type":"response.create","input":"follow-up","previous_response_id":"resp_bound"}`)} {
				err = check(payload, "target")
				require.ErrorAs(t, err, &failure)
				require.False(t, failure.ShouldRetryNextAccount())
				retry, wrapped = OpenAIWSCurrentTurnRetryPayload(err)
				require.True(t, wrapped)
				require.Empty(t, retry)
			}
			setAccountModelRateLimitSnapshot(&latest, "target", now.Add(-time.Second), string(OpenAIModelUnavailableReason), now)
			require.NoError(t, check(turn, "target"))

			// A lagging cache cannot clear a known rejection or resurrect a
			// window that was explicitly removed on a newer account version.
			stale.UpdatedAt = now
			latest.UpdatedAt = now.Add(-time.Minute)
			setAccountModelRateLimitSnapshot(stale, "target", now.Add(time.Hour), string(OpenAIModelUnavailableReason), now)
			require.Error(t, check(turn, "target"))
			clearAccountModelRateLimitSnapshot(stale, "target")
			setAccountModelRateLimitSnapshot(&latest, "target", now.Add(time.Hour), string(OpenAIModelUnavailableReason), now)
			require.NoError(t, check(turn, "target"))
		})
	}
}
