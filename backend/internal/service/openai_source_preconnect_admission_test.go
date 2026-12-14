//go:build unit

package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
)

type sourceAdmissionGroupRepo struct {
	GroupRepository
	ids []int64
}

func (r *sourceAdmissionGroupRepo) GetAccountIDsByGroupIDs(context.Context, []int64) ([]int64, error) {
	return r.ids, nil
}

type sourceAdmissionAccountRepo struct {
	AccountRepository
	account *Account
}

func (r *sourceAdmissionAccountRepo) GetByID(context.Context, int64) (*Account, error) {
	return r.account, nil
}

type sourceAdmissionSnapshot struct {
	SchedulerCache
	account *Account
}

func (c *sourceAdmissionSnapshot) GetAccount(context.Context, int64) (*Account, error) {
	return c.account, nil
}

func TestCodexSourcePreconnectAccountRequiresSingleAuthorizedOAuth(t *testing.T) {
	const model = "gpt-5.4"
	cfg := &config.Config{RunMode: config.RunModeStandard}
	ws := &cfg.Gateway.OpenAIWS
	ws.Enabled, ws.OAuthEnabled, ws.ModeRouterV2Enabled, ws.ResponsesWebsocketsV2 = true, true, true, true
	ws.IngressModeDefault = OpenAIWSIngressModeCtxPool
	group := &Group{ID: 901, Hydrated: true, Status: StatusActive, Platform: PlatformOpenAI}
	original := codexOAuthOwnerAccount(t, "user-a")
	original.ID, original.GroupIDs, original.Schedulable, original.Concurrency = 567801, []int64{group.ID}, true, 1
	original.Extra = map[string]any{"openai_oauth_responses_websockets_v2_mode": OpenAIWSIngressModeCtxPool}
	snapshot := &sourceAdmissionSnapshot{account: original}
	accounts := &sourceAdmissionAccountRepo{account: snapshotOAuthRefreshAccount(original)}
	groups := &sourceAdmissionGroupRepo{ids: []int64{original.ID}}
	s := &OpenAIGatewayService{cfg: cfg, accountRepo: accounts, schedulerSnapshot: &SchedulerSnapshotService{
		cache: snapshot, accountRepo: accounts, groupRepo: groups, cfg: cfg,
	}}
	pick := func() *Account { return s.CodexSourcePreconnectAccount(t.Context(), group, model) }
	require.Nil(t, pick(), "default off")
	ws.SourcePreconnectEnabled = true
	require.Nil(t, s.CodexSourcePreconnectAccount(t.Context(), group, "unknown-codex-model"))
	require.Nil(t, s.CodexSourcePreconnectAccount(t.Context(), group, "gpt-image-2"))
	require.Nil(t, s.CodexSourcePreconnectAccount(t.Context(), group, "gpt-6-astra"), "must resolve aliases only after full admission")
	require.Nil(t, s.CodexSourcePreconnectAccount(t.Context(), group, "gpt-5.5"), "retired OAuth target")
	require.Same(t, accounts.account, pick())
	groups.ids = append(groups.ids, original.ID+1)
	require.Nil(t, pick(), "even a second disabled binding precludes a unique owner")
	groups.ids = groups.ids[:1]
	group.RequirePrivacySet = true
	require.Nil(t, pick())
	group.RequirePrivacySet = false
	group.Platform = PlatformComposite
	require.Nil(t, pick())
	group.Platform = PlatformOpenAI
	for _, tc := range []struct {
		name   string
		mutate func(*Account)
	}{
		{"unbound", func(a *Account) { a.GroupIDs = nil }},
		{"owner changed", func(a *Account) { a.Credentials["chatgpt_account_id"] = "another" }},
		{"disabled", func(a *Account) { a.Schedulable = false }},
		{"quota cooldown", func(a *Account) { until := time.Now().Add(time.Hour); a.RateLimitResetAt = &until }},
		{"free tier", func(a *Account) { a.Credentials["plan_type"] = "free" }},
		{"agent", func(a *Account) { a.Credentials[openAIAuthModeCredentialKey] = OpenAIAuthModeAgentIdentity }},
		{"transport", func(a *Account) {
			a.Extra = map[string]any{"openai_oauth_responses_websockets_v2_mode": OpenAIWSIngressModeHTTPBridge}
		}},
		{"incomplete proxy", func(a *Account) { id := int64(2); a.ProxyID = &id }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			accounts.account = snapshotOAuthRefreshAccount(original)
			tc.mutate(accounts.account)
			require.Nil(t, pick())
		})
	}
	accounts.account = snapshotOAuthRefreshAccount(original)
	require.Same(t, accounts.account, pick())
}

type sourceAdmissionRates struct {
	UserGroupRateRepository
	override *int
}

func (r *sourceAdmissionRates) GetRPMOverrideByUserAndGroup(context.Context, int64, int64) (*int, error) {
	return r.override, nil
}

type sourceAdmissionRPM struct {
	UserRPMCache
	groupUsed, userUsed int
	err                 error
}

func (s *sourceAdmissionRPM) GetUserGroupRPM(context.Context, int64, int64) (int, error) {
	return s.groupUsed, s.err
}
func (s *sourceAdmissionRPM) GetUserRPM(context.Context, int64) (int, error) {
	return s.userUsed, s.err
}

type sourceAdmissionQuota struct {
	UserPlatformQuotaRepository
	record *UserPlatformQuotaRecord
}

func (q *sourceAdmissionQuota) GetByUserPlatform(context.Context, int64, string) (*UserPlatformQuotaRecord, error) {
	return q.record, nil
}

func sourceAdmissionKey() *APIKey {
	u := &User{ID: 91, Concurrency: 1, Status: StatusActive, Balance: 12, RPMLimit: 2}
	g := &Group{ID: 97, Status: StatusActive, RPMLimit: 1, Platform: PlatformOpenAI}
	return &APIKey{ID: 93, UserID: u.ID, GroupID: &g.ID, User: u, Group: g, Status: StatusActive, Concurrency: 1}
}

func TestCodexSourceBillingEligibleIsReadOnly(t *testing.T) {
	// Only the getters are provided. An RPM increment or quota update panics.
	key := sourceAdmissionKey()
	rates, rpm, quota := &sourceAdmissionRates{}, &sourceAdmissionRPM{}, &sourceAdmissionQuota{}
	s := &BillingCacheService{userGroupRateRepo: rates, userRPMCache: rpm, userPlatformQuotaRepo: quota}
	eligible := func() bool { return s.CodexSourceBillingEligible(t.Context(), key, nil) }
	require.True(t, eligible())
	rpm.groupUsed = 1
	require.False(t, eligible())
	override := 0
	rates.override = &override
	require.True(t, eligible())
	rpm.userUsed = 2
	require.False(t, eligible())
	rpm.userUsed = 0
	rpm.err = errors.New("unavailable")
	require.False(t, eligible())
	rpm.err = nil
	key.User.Balance = 0
	require.False(t, eligible())
	key.User.Balance = 12
	now := time.Now()
	key.RateLimit5h, key.Usage5h, key.Window5hStart = 3, 3, &now
	require.False(t, eligible())
	old := time.Now().Add(-6 * time.Hour)
	key.Window5hStart = &old
	require.True(t, eligible())
	require.Equal(t, 3.0, key.Usage5h)
	limit := 2.0
	quota.record = &UserPlatformQuotaRecord{DailyLimitUSD: &limit, DailyUsageUSD: 2}
	require.False(t, eligible())
	quota.record = nil
	key.Group.SubscriptionType = SubscriptionTypeSubscription
	require.False(t, eligible())
}

type sourceAdmissionSlots struct {
	stubConcurrencyCacheForTest
	releasedUsers []int64
}

func (c *sourceAdmissionSlots) ReleaseUserSlot(_ context.Context, id int64, _ string) error {
	c.releasedUsers = append(c.releasedUsers, id)
	return nil
}
func (c *sourceAdmissionSlots) AcquireUserSlot(context.Context, int64, int, string) (bool, error) {
	return true, nil
}

func TestCodexSourcePreconnectSlotsDoNotWaitOrLeak(t *testing.T) {
	key := sourceAdmissionKey()
	account := &Account{ID: 95, Concurrency: 1}
	newCache := func() *sourceAdmissionSlots {
		return &sourceAdmissionSlots{stubConcurrencyCacheForTest: stubConcurrencyCacheForTest{
			acquireResult: true, usersLoadBatch: map[int64]*UserLoadInfo{key.UserID: {UserID: key.UserID}},
		}}
	}
	for _, tc := range []struct {
		name        string
		change      func(*sourceAdmissionSlots)
		users, keys int
	}{
		{"user queue", func(c *sourceAdmissionSlots) { c.usersLoadBatch[key.UserID].WaitingCount = 1 }, 0, 0},
		{"account queue", func(c *sourceAdmissionSlots) { c.waitCount = 1 }, 0, 0},
		{"queue unavailable", func(c *sourceAdmissionSlots) { c.waitCountErr = errors.New("cache") }, 0, 0},
		{"key full", func(c *sourceAdmissionSlots) { c.apiKeyAcquireFull = true }, 1, 0},
		{"unknown key grant", func(c *sourceAdmissionSlots) { c.apiKeyAcquireErr = errors.New("cache") }, 1, 1},
		{"account full", func(c *sourceAdmissionSlots) { c.acquireResult = false }, 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cache := newCache()
			tc.change(cache)
			require.Nil(t, NewConcurrencyService(cache).TryCodexSourcePreconnectSlots(t.Context(), key, account))
			require.Len(t, cache.releasedUsers, tc.users)
			require.Len(t, cache.releasedAPIKeyIDs, tc.keys)
			require.Empty(t, cache.releasedAccountIDs)
		})
	}
	for _, cancelled := range []bool{false, true} {
		ctx, cancel := context.WithCancel(t.Context())
		cache := newCache()
		release := NewConcurrencyService(cache).TryCodexSourcePreconnectSlots(ctx, key, account)
		require.NotNil(t, release)
		require.Empty(t, cache.releasedAccountIDs)
		if cancelled {
			cancel()
		}
		release()
		cancel()
		release()
		require.Equal(t, []int64{key.UserID}, cache.releasedUsers)
		require.Equal(t, []int64{key.ID}, cache.releasedAPIKeyIDs)
		require.Equal(t, cache.trackedAPIKeyRequestIDs, cache.releasedAPIKeyRequestIDs)
		require.Equal(t, []int64{account.ID}, cache.releasedAccountIDs)
	}
}
