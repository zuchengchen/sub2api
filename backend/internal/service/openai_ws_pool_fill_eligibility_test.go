//go:build unit

package service

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// Keep these mutations local to a fresh repository value. A group link can
// disappear without changing Account.UpdatedAt or rotating credentials.
func TestOpenAIWSConnPoolFillOAuthRechecksCurrentGroupAndModel(t *testing.T) {
	const (
		selected = int64(81231)
		other    = int64(81232)
		target   = "gpt-5.2"
	)
	bind := func(a *Account, ids ...int64) {
		a.AccountGroups, a.GroupIDs, a.Groups = nil, nil, nil
		for _, id := range ids {
			g := &Group{ID: id, Platform: PlatformOpenAI, Status: StatusActive, Hydrated: true}
			a.AccountGroups = append(a.AccountGroups, AccountGroup{AccountID: a.ID, GroupID: id, Group: g})
			a.GroupIDs = append(a.GroupIDs, id)
			a.Groups = append(a.Groups, g)
		}
	}
	limit := func(a *Account, key string, delta time.Duration) {
		now := time.Now()
		setAccountModelRateLimitSnapshot(a, key, now.Add(delta), string(OpenAIModelUnavailableReason), now)
	}
	for _, tc := range []struct {
		name       string
		afterDials int
		wantDials  int
		change     func(*Account)
	}{
		{"healthy", 1, 3, func(*Account) {}},
		{"unrelated_group_removed", 1, 3, func(a *Account) { bind(a, selected) }},
		{"unrelated_model_cooling", 1, 3, func(a *Account) { limit(a, "gpt-5.3-codex", time.Hour) }},
		{"target_cooldown_expired", 1, 3, func(a *Account) { limit(a, target, -time.Minute) }},
		{"target_cooling", 1, 1, func(a *Account) { limit(a, target, time.Hour) }},
		{"target_stops_second_fill", 2, 2, func(a *Account) { limit(a, target, time.Hour) }},
		{"selected_group_unbound", 1, 1, func(a *Account) { bind(a, other) }},
		{"all_groups_unbound", 1, 1, func(a *Account) { bind(a) }},
		{"group_stops_second_fill", 2, 2, func(a *Account) { bind(a, other) }},
		{"selected_group_soft_deleted", 1, 1, func(a *Account) {
			// GetOpenAIAccountForScheduling retains the link and ID for
			// a soft-deleted group, but omits its joined Group object.
			bind(a, other, selected)
			a.AccountGroups[1].Group = nil
			a.Groups = a.Groups[:1]
		}},
		{"selected_group_inactive", 1, 1, func(a *Account) {
			bind(a, other, selected)
			a.Groups[1].Status = "inactive"
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pool, req, _, _ := newOpenAIWSFillFixture(t, 3, 3)
			pool.cfg.Gateway.OpenAIWS.OAuthEnabled = true
			pool.cfg.Gateway.OpenAIWS.ExactFidelityEnabled = false
			dialer := &openAIWSCountingDialer{}
			pool.setClientDialerForTest(dialer)
			a := codexOAuthOwnerAccount(t, "fill-user")
			a.Schedulable, a.Concurrency = true, 3
			a.UpdatedAt = time.Now().Add(-time.Hour)
			a.Extra = map[string]any{"responses_websockets_v2_enabled": true}
			a.Credentials["expires_at"] = time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
			bind(a, other, selected)
			id := selected
			apiKey := &APIKey{ID: 8021, UserID: 9274, GroupID: &id, Group: a.Groups[1], Status: StatusActive}
			c, _ := httpBridgeContext("oauth-fill")
			c.Set("api_key", apiKey)
			req.Account = a
			req.Headers.Set("Authorization", "Bearer "+a.GetOpenAIAccessToken())
			req.Headers.Set("Chatgpt-Account-Id", a.GetChatGPTAccountID())
			setOpenAICodexRoutingHint(req.Headers, a, target, "")
			req.fillEligibility = newOpenAIWSFillEligibility(apiKey, target)
			req.reuseModelProtocol = hashOpenAIWSEdgeDialParts(target, OpenAIWSIngressModeCtxPool)
			pool.fillService.cfg = pool.cfg
			url, err := pool.fillService.buildOpenAIResponsesWSURL(a)
			require.NoError(t, err)
			req.WSURL = url
			req.oauthReuseScope = openAIWSOAuthReuseScope(c, a, url, "", target, OpenAIWSIngressModeCtxPool)

			var matched atomic.Bool
			type callerContextKey struct{}
			var leaked atomic.Bool
			repo := openAIWSFillRepo{current: func(ctx context.Context, accountID int64) (*Account, error) {
				if ctx.Value(callerContextKey{}) != nil {
					leaked.Store(true)
				}
				latest := snapshotOpenAIInferenceAttemptAccount(a)
				if accountID == a.ID && dialer.DialCount() >= tc.afterDials {
					tc.change(latest)
					matched.Store(true)
				}
				return latest, nil
			}}
			pool.fillService.accountRepo = repo
			pool.fillService.openAITokenProvider = NewOpenAITokenProvider(repo, nil, nil)
			ctx := context.WithValue(t.Context(), callerContextKey{}, "foreground-only")
			lease, err := pool.Acquire(ctx, req)
			require.NoError(t, err)
			defer lease.Release()
			assertOpenAIWSFillReleased(t, pool, a.ID, tc.wantDials)
			require.Equal(t, tc.wantDials, dialer.DialCount())
			require.True(t, matched.Load(), "a denied fill must actually have reached its current-account check")
			require.False(t, leaked.Load())
			require.False(t, lease.conn.isClosed())
			ap := pool.getOrCreateAccountPool(a.ID)
			ap.mu.Lock()
			last := *ap.lastAcquire
			ap.mu.Unlock()
			require.Zero(t, last.fillEligibility)
			require.Nil(t, last.Headers)
			require.Nil(t, last.BeforeFreshDial)
			require.Nil(t, last.HeadersFactory)
			require.Nil(t, last.Account.Credentials)
			require.Nil(t, last.Account.Extra)
			require.Empty(t, last.Account.GroupIDs)
			require.Empty(t, last.Account.AccountGroups)
			require.Empty(t, last.Account.Groups)
		})
	}
}
