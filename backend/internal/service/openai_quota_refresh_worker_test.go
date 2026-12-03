//go:build unit

package service

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

type quotaRefreshTestPager func(context.Context, OAuthRefreshPageOptions) (*OAuthRefreshCandidatePage, error)

func (f quotaRefreshTestPager) ListOAuthRefreshCandidatePage(ctx context.Context, options OAuthRefreshPageOptions) (*OAuthRefreshCandidatePage, error) {
	return f(ctx, options)
}

type quotaRefreshTestQuery func(context.Context, int64) error

func (f quotaRefreshTestQuery) RefreshQuotaSnapshots(ctx context.Context, id int64) error {
	return f(ctx, id)
}

type quotaRefreshTestAuthProbe func(context.Context, int64)

func (f quotaRefreshTestAuthProbe) probeOpenAICooldownAuth(ctx context.Context, id int64) {
	f(ctx, id)
}

type quotaRefreshTestLock struct {
	fakeLeaderLockCache
	renewals atomic.Int32
	loseLock bool
}

func (l *quotaRefreshTestLock) RenewLeaderLock(_ context.Context, key, owner string, _ time.Duration) (bool, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.renewals.Add(1)
	return !l.loseLock && l.owners[key] == owner, nil
}

func TestOpenAIQuotaRefreshWorkerPaginatesAndLimitsQueries(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		opts := []OAuthRefreshPageOptions{}
		now := time.Now()
		accounts := make([]Account, 14)
		for i := range accounts {
			accounts[i] = Account{
				ID: int64(i + 1), Status: StatusActive, Platform: PlatformOpenAI,
				Type: AccountTypeOAuth, Schedulable: true,
			}
		}
		accounts[0].Schedulable = false
		reset := now.Add(time.Hour)
		accounts[1].RateLimitResetAt = &reset
		accounts[8].Status = StatusError
		accounts[9].Type = AccountTypeAPIKey
		accounts[10].Platform = PlatformAnthropic
		accounts[11].ID, accounts[12].ID, accounts[13].ID = 15, 16, 17
		accounts[11].AutoPauseOnExpired = true
		accounts[11].ExpiresAt = &now
		accounts[12].Extra = map[string]any{"synthetic_ui_test": true}
		accounts[13].Extra = map[string]any{
			OpenAIAutoResetCreditEnabledExtraKey:      true,
			OpenAIAutoResetCreditOptInVersionExtraKey: 1,
			OpenAICreditsEnabledExtraKey:              true,
		}

		pager := quotaRefreshTestPager(func(_ context.Context, option OAuthRefreshPageOptions) (*OAuthRefreshCandidatePage, error) {
			opts = append(opts, option)
			switch option.AfterID {
			case 0:
				return &OAuthRefreshCandidatePage{Accounts: accounts[:11], NextAfterID: 11, HasMore: true}, nil
			case 11:
				// Rows deleted between the ID query and hydration still advance the cursor.
				return &OAuthRefreshCandidatePage{NextAfterID: 14, HasMore: true}, nil
			default:
				return &OAuthRefreshCandidatePage{Accounts: accounts[11:]}, nil
			}
		})
		var mu sync.Mutex
		var ids []int64
		active, peak := 0, 0
		query := quotaRefreshTestQuery(func(_ context.Context, id int64) error {
			mu.Lock()
			active++
			peak = max(peak, active)
			ids = append(ids, id)
			mu.Unlock()
			time.Sleep(time.Second)
			mu.Lock()
			active--
			mu.Unlock()
			if id == 1 {
				return errors.New("upstream unavailable")
			}
			return nil
		})
		w := OpenAIQuotaRefreshWorker{pager: pager, quota: query}
		require.NoError(t, w.refreshAll(t.Context()))
		require.Equal(t, 4, peak)
		require.ElementsMatch(t, []int64{1, 2, 3, 4, 5, 6, 7, 8, 17}, ids)
		var cursors []int64
		for _, opt := range opts {
			cursors = append(cursors, opt.AfterID)
			require.Equal(t, OAuthRefreshPageOptions{
				Platforms: []string{PlatformOpenAI}, ActiveOnly: true, Limit: openAIQuotaRefreshPageSize, AfterID: opt.AfterID,
			}, opt)
		}
		require.Equal(t, []int64{0, 11, 14}, cursors)
	})
}

func TestOpenAIQuotaRefreshWorkerRunsOncePerFiveMinuteSlotAcrossReplicas(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var scans atomic.Int32
		pager := quotaRefreshTestPager(func(context.Context, OAuthRefreshPageOptions) (*OAuthRefreshCandidatePage, error) {
			scans.Add(1)
			return &OAuthRefreshCandidatePage{}, nil
		})
		locks := &quotaRefreshTestLock{}
		first := OpenAIQuotaRefreshWorker{pager: pager, locks: locks}
		first.Start(true)
		defer first.Stop()
		synctest.Wait()
		require.EqualValues(t, 1, scans.Load())

		time.Sleep(time.Minute)
		peer := OpenAIQuotaRefreshWorker{pager: pager, locks: locks}
		peer.Start(true)
		defer peer.Stop()
		synctest.Wait()
		require.EqualValues(t, 1, scans.Load())
		time.Sleep(4*time.Minute - time.Nanosecond)
		synctest.Wait()
		require.EqualValues(t, 1, scans.Load())
		time.Sleep(time.Nanosecond)
		synctest.Wait()
		require.EqualValues(t, 2, scans.Load())
	})
}

func TestOpenAIQuotaRefreshWorkerKeepsOwnershipAcrossSlots(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var scans atomic.Int32
		pager := quotaRefreshTestPager(func(ctx context.Context, _ OAuthRefreshPageOptions) (*OAuthRefreshCandidatePage, error) {
			scans.Add(1)
			<-ctx.Done()
			return nil, ctx.Err()
		})
		locks := &quotaRefreshTestLock{}
		first := OpenAIQuotaRefreshWorker{pager: pager, locks: locks}
		first.Start(true)
		defer first.Stop()
		synctest.Wait()
		time.Sleep(2 * openAIQuotaSnapshotRefreshInterval)
		synctest.Wait()
		require.Greater(t, locks.renewals.Load(), int32(1))
		peer := OpenAIQuotaRefreshWorker{
			locks: locks,
			pager: quotaRefreshTestPager(func(context.Context, OAuthRefreshPageOptions) (*OAuthRefreshCandidatePage, error) {
				scans.Add(1)
				return &OAuthRefreshCandidatePage{}, nil
			}),
		}
		require.NoError(t, peer.run(t.Context()))
		require.EqualValues(t, 1, scans.Load())
	})
}

func TestOpenAIQuotaRefreshWorkerCancelsInFlightOnStopOrLeaseLoss(t *testing.T) {
	for _, lose := range []bool{false, true} {
		name := "shutdown"
		if lose {
			name = "lease loss"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				locks := &quotaRefreshTestLock{loseLock: lose}
				var canceled atomic.Int32
				pager := quotaRefreshTestPager(func(context.Context, OAuthRefreshPageOptions) (*OAuthRefreshCandidatePage, error) {
					return &OAuthRefreshCandidatePage{Accounts: []Account{{
						ID: 1, Status: StatusActive, Platform: PlatformOpenAI, Type: AccountTypeOAuth,
					}}}, nil
				})
				query := quotaRefreshTestQuery(func(ctx context.Context, _ int64) error {
					<-ctx.Done()
					canceled.Add(1)
					return ctx.Err()
				})
				w := OpenAIQuotaRefreshWorker{pager: pager, quota: query, locks: locks}
				w.Start(true)
				defer w.Stop()
				synctest.Wait()
				if lose {
					time.Sleep(openAIQuotaRefreshLease / 3)
					synctest.Wait()
					require.EqualValues(t, 1, locks.renewals.Load())
				} else {
					w.Stop()
				}
				require.EqualValues(t, 1, canceled.Load())
			})
		})
	}
}

func cooldownAuthTestAccount(id int64, resetAt time.Time) Account {
	return Account{
		ID: id, Status: StatusActive, Platform: PlatformOpenAI, Type: AccountTypeOAuth,
		Schedulable: true, RateLimitResetAt: &resetAt,
		Credentials: map[string]any{"access_token": "current-access"},
	}
}

func TestOpenAIQuotaRefreshWorkerProbesOnlyEligibleOAuthCooldowns(t *testing.T) {
	now := time.Now()
	resetAt := now.Add(time.Hour)
	accounts := make([]Account, 11)
	for i := range accounts {
		accounts[i] = cooldownAuthTestAccount(int64(i+1), resetAt)
	}
	accounts[0].Extra = map[string]any{
		OpenAIQuotaCooldownExtraKey: resetAt.Unix(), "codex_5h_used_percent": 100, "codex_7d_used_percent": 36,
	}
	accounts[0].Credentials["refresh_token"] = "current-refresh"
	accounts[2].RateLimitResetAt = nil
	accounts[3].RateLimitResetAt = &now
	accounts[4].Schedulable = false
	accounts[5].Status = StatusError
	accounts[6].Credentials[openAIAuthModeCredentialKey] = OpenAIAuthModePersonalAccessToken
	accounts[7].Credentials[openAIAuthModeCredentialKey] = OpenAIAuthModeAgentIdentity
	accounts[8].Credentials["access_token"] = "at-legacy"
	accounts[9].Credentials["access_token"] = " "
	accounts[10].Extra = map[string]any{"synthetic_ui_test": true}

	var mu sync.Mutex
	var probed, queried []int64
	w := OpenAIQuotaRefreshWorker{
		pager: quotaRefreshTestPager(func(context.Context, OAuthRefreshPageOptions) (*OAuthRefreshCandidatePage, error) {
			return &OAuthRefreshCandidatePage{Accounts: accounts}, nil
		}),
		quota: quotaRefreshTestQuery(func(_ context.Context, id int64) error {
			mu.Lock()
			defer mu.Unlock()
			queried = append(queried, id)
			if id == 2 {
				return errors.New("quota endpoint unavailable")
			}
			return nil
		}),
		cooldownAuth: quotaRefreshTestAuthProbe(func(_ context.Context, id int64) {
			mu.Lock()
			defer mu.Unlock()
			probed = append(probed, id)
		}),
		locks: &quotaRefreshTestLock{},
	}
	require.NoError(t, w.refreshAll(t.Context()))
	require.ElementsMatch(t, []int64{1, 2}, probed)
	require.ElementsMatch(t, []int64{1, 2, 3, 4, 5, 7, 8, 9, 10}, queried)
}

func TestOpenAIQuotaRefreshWorkerBoundsCooldownProbesAndRotatesAcrossPages(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		firstBatch := make([]int64, openAICooldownAuthProbeBudget)
		extraIDs := []int64{int64(len(firstBatch) + 1), int64(len(firstBatch) + 2)}
		accounts := make([]Account, len(firstBatch)+len(extraIDs))
		for i := range accounts {
			id := int64(i + 1)
			accounts[i] = cooldownAuthTestAccount(id, time.Now().Add(time.Hour))
			if i < len(firstBatch) {
				firstBatch[i] = id
			}
		}
		const pageSize = 3
		pager := quotaRefreshTestPager(func(_ context.Context, opts OAuthRefreshPageOptions) (*OAuthRefreshCandidatePage, error) {
			start := int(opts.AfterID)
			end := min(start+pageSize, len(accounts))
			return &OAuthRefreshCandidatePage{Accounts: accounts[start:end], HasMore: end < len(accounts), NextAfterID: int64(end)}, nil
		})
		var mu sync.Mutex
		var probed []int64
		active, peak := 0, 0
		var quotaQueries atomic.Int32
		w := OpenAIQuotaRefreshWorker{
			pager: pager,
			quota: quotaRefreshTestQuery(func(context.Context, int64) error {
				quotaQueries.Add(1)
				return nil
			}),
			cooldownAuth: quotaRefreshTestAuthProbe(func(_ context.Context, id int64) {
				mu.Lock()
				active++
				peak = max(peak, active)
				probed = append(probed, id)
				mu.Unlock()

				time.Sleep(time.Second)

				mu.Lock()
				active--
				mu.Unlock()
			}),
			locks: &quotaRefreshTestLock{},
		}
		require.NoError(t, w.refreshAll(t.Context()))
		require.ElementsMatch(t, firstBatch, probed)
		require.Equal(t, openAICooldownAuthProbeConcurrency, peak)
		require.EqualValues(t, len(accounts), quotaQueries.Load())

		probed = nil
		require.NoError(t, w.refreshAll(t.Context()))
		require.ElementsMatch(t, extraIDs, probed)
		require.EqualValues(t, len(accounts)*2, quotaQueries.Load())
		require.Equal(t, firstBatch[len(firstBatch)-len(extraIDs)-1], w.cooldownAuthAfterID)
	})
}

type quotaRefreshTestExpiringLock struct {
	quotaRefreshTestLock
	deadlines map[string]time.Time
}

func (l *quotaRefreshTestExpiringLock) TryAcquireLeaderLock(_ context.Context, key, owner string, ttl time.Duration) (bool, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	if l.owners[key] != "" && now.Before(l.deadlines[key]) {
		return false, nil
	}
	if l.owners == nil {
		l.owners = map[string]string{}
	}
	l.owners[key] = owner
	l.deadlines[key] = now.Add(ttl)
	return true, nil
}

func TestOpenAIQuotaRefreshWorkerRateLimitsCooldownProbesAcrossReplicas(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		account := cooldownAuthTestAccount(43, time.Now().Add(time.Hour))
		locks := &quotaRefreshTestExpiringLock{deadlines: map[string]time.Time{}}
		var calls atomic.Int32
		newWorker := func() *OpenAIQuotaRefreshWorker {
			return &OpenAIQuotaRefreshWorker{
				pager: quotaRefreshTestPager(func(context.Context, OAuthRefreshPageOptions) (*OAuthRefreshCandidatePage, error) {
					return &OAuthRefreshCandidatePage{Accounts: []Account{account}}, nil
				}),
				quota: quotaRefreshTestQuery(func(context.Context, int64) error { return nil }),
				cooldownAuth: quotaRefreshTestAuthProbe(func(context.Context, int64) {
					calls.Add(1)
				}),
				locks: locks,
			}
		}
		first, peer := newWorker(), newWorker()
		require.NoError(t, first.refreshAll(t.Context()))
		time.Sleep(openAICooldownAuthProbeInterval - time.Nanosecond)
		require.NoError(t, peer.refreshAll(t.Context()))
		require.EqualValues(t, 1, calls.Load())
		time.Sleep(time.Nanosecond)
		require.NoError(t, peer.refreshAll(t.Context()))
		require.EqualValues(t, 2, calls.Load())
	})
}

func TestOpenAIQuotaRefreshWorkerCancelsCooldownProbe(t *testing.T) {
	for _, cause := range []error{context.Canceled, context.DeadlineExceeded} {
		t.Run(cause.Error(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				account := cooldownAuthTestAccount(43, time.Now().Add(time.Hour))
				errorsSeen := make(chan error, 1)
				quotaQueried := make(chan struct{}, 1)
				worker := OpenAIQuotaRefreshWorker{
					pager: quotaRefreshTestPager(func(context.Context, OAuthRefreshPageOptions) (*OAuthRefreshCandidatePage, error) {
						return &OAuthRefreshCandidatePage{Accounts: []Account{account}}, nil
					}),
					quota: quotaRefreshTestQuery(func(context.Context, int64) error {
						quotaQueried <- struct{}{}
						return nil
					}),
					cooldownAuth: quotaRefreshTestAuthProbe(func(ctx context.Context, _ int64) {
						<-ctx.Done()
						errorsSeen <- ctx.Err()
					}),
					locks: &quotaRefreshTestLock{},
				}
				worker.Start(true)
				defer worker.Stop()
				synctest.Wait()
				require.Len(t, quotaQueried, 1)
				if cause == context.Canceled {
					worker.Stop()
				} else {
					time.Sleep(openAICooldownAuthProbeTimeout)
					synctest.Wait()
				}
				require.ErrorIs(t, <-errorsSeen, cause)
			})
		})
	}
}
