//go:build integration

package repository

import (
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
)

func (s *AccountRepoSuite) TestCodexCreditSnapshotsKeepNewerObservationsIndependently() {
	account := mustCreateAccount(s.T(), s.client, &service.Account{
		Name: s.T().Name(), Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth,
		Extra: map[string]any{codexCreditsSnapshotKey: map[string]any{"fetched_at": 10}},
	})
	points := func(query int64, balance string) map[string]any {
		return map[string]any{"query_started_at_us": query, "credits": map[string]any{"balance": balance}}
	}
	cards := func(query int64, count int) map[string]any {
		return map[string]any{"query_started_at_us": query, "available_count": count}
	}
	s.Require().NoError(s.repo.UpdateExtra(s.ctx, account.ID, map[string]any{
		codexCreditsSnapshotKey: points(30, "42"), codexResetCreditSnapshotKey: cards(10, 3),
	}))
	s.Require().NoError(s.repo.UpdateExtra(s.ctx, account.ID, map[string]any{
		codexCreditsSnapshotKey: points(20, "100"), codexResetCreditSnapshotKey: cards(20, 2),
		"codex_usage_updated_at": "example",
	}))
	stored, err := s.repo.GetByID(s.ctx, account.ID)
	s.Require().NoError(err)
	s.Equal("example", stored.Extra["codex_usage_updated_at"])
	s.Equal("42", stored.Extra[codexCreditsSnapshotKey].(map[string]any)["credits"].(map[string]any)["balance"])
	s.EqualValues(2, stored.Extra[codexResetCreditSnapshotKey].(map[string]any)["available_count"])

	s.Require().NoError(s.repo.UpdateExtra(s.ctx, account.ID, map[string]any{
		codexCreditsSnapshotKey: points(40, "0"), codexResetCreditSnapshotKey: map[string]any{"available_count": 9},
	}))
	stored, err = s.repo.GetByID(s.ctx, account.ID)
	s.Require().NoError(err)
	s.Equal("0", stored.Extra[codexCreditsSnapshotKey].(map[string]any)["credits"].(map[string]any)["balance"])
	s.EqualValues(2, stored.Extra[codexResetCreditSnapshotKey].(map[string]any)["available_count"])
	s.Require().NoError(s.repo.UpdateExtra(s.ctx, account.ID, map[string]any{codexCreditsSnapshotKey: nil}))
	stored, err = s.repo.GetByID(s.ctx, account.ID)
	s.Require().NoError(err)
	s.Nil(stored.Extra[codexCreditsSnapshotKey])
	s.Contains(stored.Extra, codexResetCreditSnapshotKey)
}

func (s *AccountRepoSuite) TestCodexCreditSnapshotsFollowTheEditedOAuthOwner() {
	account := mustCreateAccount(s.T(), s.client, &service.Account{
		Name: s.T().Name(), Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth,
		Credentials: map[string]any{"access_token": "first", "chatgpt_account_id": "shared-workspace", "chatgpt_user_id": "first-user"},
	})
	staleForm, err := s.repo.GetByID(s.ctx, account.ID)
	s.Require().NoError(err)
	startedAt := time.Now().Add(-time.Second).UnixMicro()
	snapshots := map[string]any{
		codexCreditsSnapshotKey:      map[string]any{"query_started_at_us": startedAt, "credits": map[string]any{"balance": "42"}},
		codexResetCreditSnapshotKey:  map[string]any{"query_started_at_us": startedAt, "available_count": 2},
		codexUsageObservedAtKey:      startedAt,
		"codex_primary_used_percent": 76,
		"codex_5h_used_percent":      76,
		"codex_7d_used_percent":      95,
	}
	s.Require().NoError(s.repo.UpdateExtra(s.ctx, account.ID, snapshots))
	staleForm.Credentials["access_token"] = "rotated"
	s.Require().NoError(s.repo.Update(s.ctx, staleForm))
	stored, err := s.repo.GetByID(s.ctx, account.ID)
	s.Require().NoError(err)
	s.Contains(stored.Extra, codexCreditsSnapshotKey)
	s.Contains(stored.Extra, codexResetCreditSnapshotKey)
	s.EqualValues(76, stored.Extra["codex_primary_used_percent"])
	s.EqualValues(95, stored.Extra["codex_7d_used_percent"])
	s.NotContains(stored.Extra, codexCreditOwnerChangedKey)

	stored.Credentials["chatgpt_user_id"] = "second-user"
	s.Require().NoError(s.repo.Update(s.ctx, stored))
	// A periodic query for the first user finishes after the edit.
	s.Require().NoError(s.repo.UpdateExtra(s.ctx, account.ID, snapshots))
	stored, err = s.repo.GetByID(s.ctx, account.ID)
	s.Require().NoError(err)
	s.NotContains(stored.Extra, codexCreditsSnapshotKey)
	s.NotContains(stored.Extra, codexResetCreditSnapshotKey)
	s.NotContains(stored.Extra, "codex_primary_used_percent")
	s.NotContains(stored.Extra, "codex_5h_used_percent")
	s.NotContains(stored.Extra, "codex_7d_used_percent")
	s.NotContains(stored.Extra, codexUsageObservedAtKey)
	reboundAt := int64(stored.Extra[codexCreditOwnerChangedKey].(float64))
	s.Greater(reboundAt, startedAt)

	s.Require().NoError(s.repo.UpdateExtra(s.ctx, account.ID, map[string]any{
		codexCreditsSnapshotKey: map[string]any{"query_started_at_us": reboundAt + 1, "credits": map[string]any{"balance": "18"}},
	}))
	stored, err = s.repo.GetByID(s.ctx, account.ID)
	s.Require().NoError(err)
	s.Contains(stored.Extra, codexCreditsSnapshotKey)
	s.NotContains(stored.Extra, codexResetCreditSnapshotKey)
}

func (s *AccountRepoSuite) TestCodexWindowSnapshotsRejectLateReadsAndKeepMissingWindows() {
	const legacyAt = "2026-03-07T12:00:00.123456789+08:00"
	base, err := time.Parse(time.RFC3339Nano, legacyAt)
	s.Require().NoError(err)
	account := mustCreateAccount(s.T(), s.client, &service.Account{
		Name: s.T().Name(), Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth,
		Extra: map[string]any{"codex_usage_updated_at": legacyAt, "codex_5h_used_percent": 51, "codex_7d_used_percent": 72},
	})
	// One poll started before the persisted header sample and finished after it.
	// Its points and reset counts still advance independently of the windows.
	before := base.Add(-time.Microsecond).UnixMicro()
	readback := map[string]any{
		codexUsageObservedAtKey: before, "codex_usage_updated_at": base.Add(time.Second).Format(time.RFC3339Nano),
		"codex_5h_used_percent": 19, "codex_7d_used_percent": 20,
		codexCreditsSnapshotKey:     map[string]any{"query_started_at_us": before, "credits": map[string]any{"balance": "27"}},
		codexResetCreditSnapshotKey: map[string]any{"query_started_at_us": before, "available_count": 2},
	}
	s.Require().NoError(s.repo.UpdateExtra(s.ctx, account.ID, readback))
	stored, err := s.repo.GetByID(s.ctx, account.ID)
	s.Require().NoError(err)
	s.Equal(legacyAt, stored.Extra["codex_usage_updated_at"])
	s.EqualValues(51, stored.Extra["codex_5h_used_percent"])
	s.EqualValues(72, stored.Extra["codex_7d_used_percent"])
	s.Contains(stored.Extra, codexCreditsSnapshotKey)
	s.Contains(stored.Extra, codexResetCreditSnapshotKey)

	later := base.Add(10 * time.Microsecond)
	s.Require().NoError(s.repo.UpdateExtra(s.ctx, account.ID, map[string]any{
		"codex_usage_updated_at": later.Format(time.RFC3339Nano), "codex_5h_used_percent": 85,
	}))
	s.Require().NoError(s.repo.UpdateExtra(s.ctx, account.ID, readback))
	stored, err = s.repo.GetByID(s.ctx, account.ID)
	s.Require().NoError(err)
	s.EqualValues(later.UnixMicro(), stored.Extra[codexUsageObservedAtKey])
	s.EqualValues(85, stored.Extra["codex_5h_used_percent"])
	s.EqualValues(72, stored.Extra["codex_7d_used_percent"])
}

func (s *AccountRepoSuite) TestRecoverOpenAIQuotaCooldownClearsLegacyDeadlineAndRefreshesScheduler() {
	now := time.Now().UTC().Truncate(time.Second)
	limitedAt := now.Add(-30 * time.Minute)
	quotaReset := now.Add(5 * 24 * time.Hour)
	legacyReset := quotaReset.Add(8355 * time.Millisecond)
	overload := now.Add(-time.Minute)
	tempUnsched := now.Add(-time.Second)
	modelReset := now.Add(time.Hour)
	account := mustCreateAccount(s.T(), s.client, &service.Account{
		Name: "legacy-codex-quota", Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth,
		RateLimitedAt: &limitedAt, RateLimitResetAt: &legacyReset, OverloadUntil: &overload,
		Extra: map[string]any{
			service.OpenAIQuotaCooldownExtraKey:    quotaReset.Unix(),
			service.OpenAIQuotaProvisionalExtraKey: false,
			"codex_5h_used_percent":                100,
			"codex_5h_reset_at":                    modelReset.Format(time.RFC3339),
		},
	})
	s.Require().NoError(s.repo.SetTempUnschedulable(s.ctx, account.ID, tempUnsched, "separate scheduling rule"))
	s.Require().NoError(s.repo.SetModelRateLimit(s.ctx, account.ID, "gpt-5.2", modelReset))
	s.Require().NoError(s.repo.UpdateExtra(s.ctx, account.ID, map[string]any{
		codexUsageObservedAtKey: now.UnixMicro(), "codex_7d_used_percent": 0,
	}))
	before, err := s.repo.GetByID(s.ctx, account.ID)
	s.Require().NoError(err)
	s.False(before.IsSchedulable())
	outboxBefore := s.quotaRecoveryOutboxCount(account.ID)
	cache := &schedulerCacheRecorder{}
	s.repo.schedulerCache = cache

	s.Require().NotNil(before.RateLimitedAt)
	s.Require().NoError(s.repo.RecoverOpenAIQuotaCooldown(s.ctx, account.ID, now, *before.RateLimitedAt, true, false))
	stored, err := s.repo.GetByID(s.ctx, account.ID)
	s.Require().NoError(err)
	s.Nil(stored.RateLimitedAt)
	s.Nil(stored.RateLimitResetAt)
	s.True(stored.IsSchedulable())
	s.Equal(before.OverloadUntil, stored.OverloadUntil)
	s.Equal(before.TempUnschedulableUntil, stored.TempUnschedulableUntil)
	s.Equal("separate scheduling rule", stored.TempUnschedulableReason)
	s.Equal(before.Extra["model_rate_limits"], stored.Extra["model_rate_limits"])
	s.NotContains(stored.Extra, service.OpenAIQuotaCooldownExtraKey)
	s.NotContains(stored.Extra, service.OpenAIQuotaProvisionalExtraKey)
	s.NotContains(stored.Extra, "codex_5h_used_percent")
	s.NotContains(stored.Extra, "codex_5h_reset_at")
	s.EqualValues(0, stored.Extra["codex_7d_used_percent"])
	s.EqualValues(now.UnixMicro(), stored.Extra[service.OpenAIQuotaRecoveredAtExtraKey])
	s.Require().Len(cache.setAccounts, 1)
	s.True(cache.setAccounts[0].IsSchedulable())
	s.EqualValues(now.UnixMicro(), cache.setAccounts[0].Extra[service.OpenAIQuotaRecoveredAtExtraKey])
	s.Equal(outboxBefore+1, s.quotaRecoveryOutboxCount(account.ID))

	s.Require().NoError(s.repo.RecoverOpenAIQuotaCooldown(s.ctx, account.ID, now, *before.RateLimitedAt, true, false))
	s.Equal(outboxBefore+1, s.quotaRecoveryOutboxCount(account.ID))
	s.Len(cache.setAccounts, 1)

	s.Require().NoError(s.repo.Update(s.ctx, before))
	stored, err = s.repo.GetByID(s.ctx, account.ID)
	s.Require().NoError(err)
	s.True(stored.IsSchedulable(), "an older account edit must preserve the recovered state")
	s.Nil(stored.RateLimitResetAt)
	s.NotContains(stored.Extra, service.OpenAIQuotaCooldownExtraKey)
	s.EqualValues(now.UnixMicro(), stored.Extra[service.OpenAIQuotaRecoveredAtExtraKey])
}

func (s *AccountRepoSuite) TestRecoverOpenAIQuotaCooldownClearsCreditsGuardDeadline() {
	quotaReset := time.Now().UTC().Truncate(time.Second).Add(time.Hour)
	for _, name := range []string{"credits guard alone", "credits guard preceding hard quota rejection"} {
		s.Run(name, func() {
			account := mustCreateAccount(s.T(), s.client, &service.Account{
				Name: "codex-credits-guard-limit", Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth,
			})
			guardReset := quotaReset.Add(time.Minute)
			guardObservedAt := time.Now().UnixMicro()
			guarded, err := s.repo.SetOpenAICreditsGuardRateLimited(s.ctx, account.ID, guardReset, guardObservedAt)
			s.Require().NoError(err)
			s.Require().True(guarded)
			if name == "credits guard preceding hard quota rejection" {
				changed, err := s.repo.SetOpenAIQuotaCooldown(s.ctx, account.ID, quotaReset, false, nil)
				s.Require().NoError(err)
				s.Require().True(changed)
			}
			before, err := s.repo.GetByID(s.ctx, account.ID)
			s.Require().NoError(err)
			s.Require().NotNil(before.RateLimitResetAt)
			s.Require().NotNil(before.RateLimitedAt)
			s.True(guardReset.Equal(*before.RateLimitResetAt))
			s.Contains(before.Extra, openAICreditsGuardResetAtKey)
			startedAt := s.storeHealthyCodexWindow(account.ID)

			s.Require().NoError(s.repo.RecoverOpenAIQuotaCooldown(s.ctx, account.ID, startedAt, *before.RateLimitedAt, true, false))
			guarded, err = s.repo.SetOpenAICreditsGuardRateLimited(s.ctx, account.ID, guardReset, guardObservedAt)
			s.Require().NoError(err)
			s.Require().False(guarded, "a delayed guard must respect the newer healthy quota observation")
			stored, err := s.repo.GetByID(s.ctx, account.ID)
			s.Require().NoError(err)
			s.True(stored.IsSchedulable())
			s.NotContains(stored.Extra, openAICreditsGuardResetAtKey)
			s.NotContains(stored.Extra, service.OpenAIQuotaCooldownExtraKey)
		})
	}
}

func (s *AccountRepoSuite) TestRecoverOpenAIQuotaCooldownPreservesIndependentLimits() {
	quotaReset := time.Now().UTC().Truncate(time.Second).Add(time.Hour)
	for _, tc := range []struct {
		name         string
		genericReset time.Time
		genericFirst bool
		legacy       bool
	}{
		{name: "pre-existing shorter generic limit", genericReset: quotaReset.Add(-time.Minute), genericFirst: true},
		{name: "subsequent shorter generic limit", genericReset: quotaReset.Add(-time.Minute)},
		{name: "subsequent longer generic limit within legacy skew", genericReset: quotaReset.Add(8355 * time.Millisecond)},
		{name: "legacy distant deadline", genericReset: quotaReset.Add(time.Hour), legacy: true},
	} {
		s.Run(tc.name, func() {
			fixture := &service.Account{Name: "codex-and-generic-limits", Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth}
			if tc.legacy {
				limitedAt := time.Now().UTC().Add(-time.Minute)
				fixture.RateLimitedAt = &limitedAt
				fixture.RateLimitResetAt = &tc.genericReset
				fixture.Extra = map[string]any{service.OpenAIQuotaCooldownExtraKey: quotaReset.Unix()}
			}
			account := mustCreateAccount(s.T(), s.client, fixture)
			if !tc.legacy {
				if tc.genericFirst {
					s.Require().NoError(s.repo.SetRateLimited(s.ctx, account.ID, tc.genericReset))
				}
				changed, err := s.repo.SetOpenAIQuotaCooldown(s.ctx, account.ID, quotaReset, false, nil)
				s.Require().NoError(err)
				s.Require().True(changed)
				if !tc.genericFirst {
					s.Require().NoError(s.repo.SetRateLimited(s.ctx, account.ID, tc.genericReset))
				}
			}
			before, err := s.repo.GetByID(s.ctx, account.ID)
			s.Require().NoError(err)
			s.Require().NotNil(before.RateLimitedAt)
			startedAt := s.storeHealthyCodexWindow(account.ID)

			s.Require().NoError(s.repo.RecoverOpenAIQuotaCooldown(s.ctx, account.ID, startedAt, *before.RateLimitedAt, true, false))
			stored, err := s.repo.GetByID(s.ctx, account.ID)
			s.Require().NoError(err)
			s.Require().NotNil(stored.RateLimitResetAt)
			s.True(tc.genericReset.Equal(*stored.RateLimitResetAt))
			s.False(stored.IsSchedulable())
			s.NotContains(stored.Extra, service.OpenAIQuotaCooldownExtraKey)
			s.EqualValues(startedAt.UnixMicro(), stored.Extra[service.OpenAIQuotaRecoveredAtExtraKey])
		})
	}
}

func (s *AccountRepoSuite) TestRecoverOpenAIQuotaCooldownRejectsStaleObservations() {
	quotaReset := time.Now().UTC().Truncate(time.Second).Add(time.Hour)
	for _, name := range []string{"newer window observation", "newer quota read without windows", "reauthorized owner", "same deadline rejection", "rejection without a deadline"} {
		s.Run(name, func() {
			account := mustCreateAccount(s.T(), s.client, &service.Account{
				Name: "stale-codex-quota-read", Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth,
				Credentials: map[string]any{"chatgpt_account_id": "workspace", "chatgpt_user_id": "first-user"},
			})
			changed, err := s.repo.SetOpenAIQuotaCooldown(s.ctx, account.ID, quotaReset, false, nil)
			s.Require().NoError(err)
			s.Require().True(changed)
			before, err := s.repo.GetByID(s.ctx, account.ID)
			s.Require().NoError(err)
			s.Require().NotNil(before.RateLimitedAt)
			startedAt := s.storeHealthyCodexWindow(account.ID)
			switch name {
			case "newer window observation":
				s.Require().NoError(s.repo.UpdateExtra(s.ctx, account.ID, map[string]any{
					codexUsageObservedAtKey: startedAt.Add(time.Microsecond).UnixMicro(), "codex_7d_used_percent": 100,
				}))
			case "newer quota read without windows":
				s.Require().NoError(s.repo.UpdateExtra(s.ctx, account.ID, map[string]any{
					codexCreditsSnapshotKey: map[string]any{"query_started_at_us": startedAt.Add(time.Microsecond).UnixMicro()},
				}))
			case "reauthorized owner":
				stored, err := s.repo.GetByID(s.ctx, account.ID)
				s.Require().NoError(err)
				stored.Credentials["chatgpt_user_id"] = "second-user"
				s.Require().NoError(s.repo.Update(s.ctx, stored))
			case "same deadline rejection", "rejection without a deadline":
				provisional := name == "rejection without a deadline"
				changed, err := s.repo.SetOpenAIQuotaCooldown(s.ctx, account.ID, quotaReset, provisional, nil)
				s.Require().NoError(err)
				s.Require().Equal(!provisional, changed)
			}
			outboxBefore := s.quotaRecoveryOutboxCount(account.ID)

			s.Require().NoError(s.repo.RecoverOpenAIQuotaCooldown(s.ctx, account.ID, startedAt, *before.RateLimitedAt, true, false))
			stored, err := s.repo.GetByID(s.ctx, account.ID)
			s.Require().NoError(err)
			s.Require().NotNil(stored.RateLimitResetAt)
			s.True(quotaReset.Equal(*stored.RateLimitResetAt))
			s.EqualValues(quotaReset.Unix(), stored.Extra[service.OpenAIQuotaCooldownExtraKey])
			s.NotContains(stored.Extra, service.OpenAIQuotaRecoveredAtExtraKey)
			s.Equal(outboxBefore, s.quotaRecoveryOutboxCount(account.ID))
		})
	}
}

func (s *AccountRepoSuite) storeHealthyCodexWindow(accountID int64) time.Time {
	s.T().Helper()
	startedAt := time.Now().UTC().Truncate(time.Microsecond)
	s.Require().NoError(s.repo.UpdateExtra(s.ctx, accountID, map[string]any{
		codexUsageObservedAtKey: startedAt.UnixMicro(), "codex_7d_used_percent": 0,
	}))
	return startedAt
}

func (s *AccountRepoSuite) quotaRecoveryOutboxCount(accountID int64) int {
	s.T().Helper()
	var count int
	err := scanSingleRow(s.ctx, s.repo.sql,
		"SELECT COUNT(*) FROM scheduler_outbox WHERE event_type = $1 AND account_id = $2",
		[]any{service.SchedulerOutboxEventAccountChanged, accountID}, &count,
	)
	s.Require().NoError(err)
	return count
}
