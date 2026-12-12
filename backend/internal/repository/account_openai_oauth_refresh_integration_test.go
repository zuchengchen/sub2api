//go:build integration

package repository

import (
	"context"
	"strings"
	"testing"
	"time"

	dbent "github.com/Wei-Shaw/sub2api/ent"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func (s *AccountRepoSuite) TestDisableOpenAICredentialIfUnchanged() {
	for _, mode := range []string{"pro", "setup token without plan", "background refresh error", "inactive but schedulable"} {
		s.Run(mode, func() {
			account := &service.Account{
				Name: "rejected-credential", Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth,
				Status: service.StatusActive, Schedulable: true, ErrorMessage: "saved diagnosis",
				Credentials: map[string]any{"access_token": "observed", "plan_type": "pro", "subscription_expires_at": "2027-01-10T00:00:00Z"},
			}
			switch mode {
			case "setup token without plan":
				account.Type = service.AccountTypeSetupToken
				delete(account.Credentials, "plan_type")
			case "inactive but schedulable":
				account.Status = service.AccountStatusInactive
			}
			mustCreateAccount(s.T(), s.client, account)
			observed, err := s.repo.GetByID(s.ctx, account.ID)
			s.Require().NoError(err)
			peer := mustCreateAccount(s.T(), s.client, &service.Account{
				Name: "healthy-peer", Platform: observed.Platform, Type: observed.Type, Credentials: observed.Credentials,
			})
			expectedMessage := observed.ErrorMessage
			if mode == "background refresh error" {
				expectedMessage = "refresh rejected"
				applied, err := s.repo.SetOpenAIOAuthRefreshErrorIfCredentialsUnchanged(s.ctx, account.ID, observed.Credentials, observed.ProxyID, expectedMessage)
				s.Require().NoError(err)
				s.Require().True(applied)
			}
			_, err = s.repo.sql.ExecContext(s.ctx, "DELETE FROM scheduler_outbox WHERE account_id = $1", account.ID)
			s.Require().NoError(err)
			cache := &schedulerCacheRecorder{}
			s.repo.schedulerCache = cache
			applied, err := s.repo.DisableOpenAICredentialIfUnchanged(s.ctx, observed)
			s.Require().NoError(err)
			s.Require().True(applied)
			stored, err := s.repo.GetByID(s.ctx, account.ID)
			s.Require().NoError(err)
			s.Require().Equal(service.AccountStatusInactive, stored.Status)
			s.Require().False(stored.Schedulable)
			s.Require().Equal(observed.Credentials, stored.Credentials)
			s.Require().Equal(expectedMessage, stored.ErrorMessage)
			peer, err = s.repo.GetByID(s.ctx, peer.ID)
			s.Require().NoError(err)
			s.Require().True(peer.IsSchedulable())

			applied, err = s.repo.DisableOpenAICredentialIfUnchanged(s.ctx, observed)
			s.Require().NoError(err)
			s.Require().False(applied)
			s.Require().Len(cache.setAccounts, 1)
			s.Require().Equal(account.ID, cache.setAccounts[0].ID)
			s.Require().Equal(service.AccountStatusInactive, cache.setAccounts[0].Status)
			s.Require().False(cache.setAccounts[0].Schedulable)
			var events int
			s.Require().NoError(scanSingleRow(s.ctx, s.repo.sql,
				"SELECT COUNT(*) FROM scheduler_outbox WHERE event_type = $1 AND account_id = $2",
				[]any{service.SchedulerOutboxEventAccountChanged, account.ID}, &events))
			s.Require().Equal(1, events)
		})
	}
}

func (s *AccountRepoSuite) TestDisableOpenAICredentialIfUnchangedSkipsStaleOrUnrelatedAccounts() {
	for _, mode := range []string{"credential metadata changed", "proxy changed", "reactivated", "type changed", "platform changed", "deleted", "API key", "other platform"} {
		s.Run(mode, func() {
			account := &service.Account{
				Name: "preserved-credential", Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth,
				Status: service.StatusActive, Schedulable: true,
				Credentials: map[string]any{"access_token": "same", "plan_type": "pro"},
			}
			switch mode {
			case "reactivated":
				account.Status = service.AccountStatusInactive
			case "API key":
				account.Type = service.AccountTypeAPIKey
			case "other platform":
				account.Platform = service.PlatformAnthropic
			}
			mustCreateAccount(s.T(), s.client, account)
			if mode == "reactivated" {
				s.Require().NoError(s.client.Account.UpdateOneID(account.ID).SetSchedulable(false).Exec(s.ctx))
			}
			observed, err := s.repo.GetByID(s.ctx, account.ID)
			s.Require().NoError(err)
			update := s.client.Account.UpdateOneID(account.ID)
			switch mode {
			case "credential metadata changed":
				s.Require().NoError(update.SetCredentials(map[string]any{"access_token": "same", "plan_type": "plus"}).Exec(s.ctx))
			case "proxy changed":
				proxy := mustCreateProxy(s.T(), s.client, &service.Proxy{Name: "replacement-proxy"})
				s.Require().NoError(update.SetProxyID(proxy.ID).Exec(s.ctx))
			case "reactivated":
				s.Require().NoError(update.SetStatus(service.StatusActive).SetSchedulable(true).Exec(s.ctx))
			case "type changed":
				s.Require().NoError(update.SetType(service.AccountTypeSetupToken).Exec(s.ctx))
			case "platform changed":
				s.Require().NoError(update.SetPlatform(service.PlatformAnthropic).Exec(s.ctx))
			case "deleted":
				s.Require().NoError(update.SetDeletedAt(time.Now()).Exec(s.ctx))
			}

			cache := &schedulerCacheRecorder{}
			s.repo.schedulerCache = cache
			applied, err := s.repo.DisableOpenAICredentialIfUnchanged(s.ctx, observed)
			s.Require().NoError(err)
			s.Require().False(applied)
			s.Require().Empty(cache.setAccounts)
			var status string
			var schedulable bool
			var events int
			s.Require().NoError(scanSingleRow(s.ctx, s.repo.sql,
				"SELECT status, schedulable, (SELECT COUNT(*) FROM scheduler_outbox WHERE account_id = $1) FROM accounts WHERE id = $1",
				[]any{account.ID}, &status, &schedulable, &events))
			s.Require().Equal(service.StatusActive, status)
			s.Require().True(schedulable)
			s.Require().Zero(events)
		})
	}
}

func (s *AccountRepoSuite) TestOpenAICachedInferenceAccountReadsCommittedIdentity() {
	proxy := mustCreateProxy(s.T(), s.client, &service.Proxy{Name: "cached inference proxy"})
	account := mustCreateAccount(s.T(), s.client, &service.Account{
		Name: "cached inference", Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth,
		Credentials: map[string]any{"plan_type": "pro", "access_token": "selected"}, ProxyID: &proxy.ID,
	})
	check := func(schedulable bool) {
		current, err := s.repo.GetOpenAICachedInferenceAccount(s.ctx, account.ID)
		s.Require().NoError(err)
		s.Require().Equal(account.ID, current.ID)
		s.Require().Equal(account.Platform, current.Platform)
		s.Require().Equal(account.Type, current.Type)
		s.Require().Equal(account.Credentials, current.Credentials)
		s.Require().Equal(account.ProxyID, current.ProxyID)
		s.Require().Equal(schedulable, current.Schedulable)
		s.Require().Equal(schedulable, current.IsActive())
	}
	check(true)
	s.Require().NoError(s.client.Account.UpdateOneID(account.ID).SetStatus(service.AccountStatusInactive).SetSchedulable(false).Exec(s.ctx))
	check(false)
	s.Require().NoError(s.client.Account.UpdateOneID(account.ID).SetDeletedAt(time.Now()).Exec(s.ctx))
	_, err := s.repo.GetOpenAICachedInferenceAccount(s.ctx, account.ID)
	s.Require().ErrorIs(err, service.ErrAccountNotFound)
}

func (s *AccountRepoSuite) TestSetOpenAIModelCooldownIfUnchanged() {
	const model = "gpt-5.4"
	const reason = string(service.OpenAIModelUnavailableReason)
	until := time.Now().UTC().Add(15 * time.Minute)
	for _, tc := range []struct {
		name, platform, accountType string
		wantCooldown                bool
	}{
		{"OAuth", service.PlatformOpenAI, service.AccountTypeOAuth, true},
		{"setup token", service.PlatformOpenAI, service.AccountTypeSetupToken, true},
		{"OpenAI API key", service.PlatformOpenAI, service.AccountTypeAPIKey, true},
		{"compatible API key", service.PlatformDeepseek, service.AccountTypeAPIKey, true},
		{"changed passthrough", service.PlatformOpenAI, service.AccountTypeOAuth, false},
		{"changed legacy passthrough", service.PlatformOpenAI, service.AccountTypeOAuth, false},
		{"changed model filter", service.PlatformOpenAI, service.AccountTypeOAuth, false},
		{"changed mapping", service.PlatformDeepseek, service.AccountTypeAPIKey, false},
		{"changed proxy", service.PlatformOpenAI, service.AccountTypeOAuth, false},
		{"disabled", service.PlatformOpenAI, service.AccountTypeOAuth, false},
		{"scheduling stopped", service.PlatformOpenAI, service.AccountTypeOAuth, false},
		{"other gateway", service.PlatformAnthropic, service.AccountTypeAPIKey, false},
	} {
		s.Run(tc.name, func() {
			credentials := map[string]any{"model_mapping": map[string]any{"requested": "served"}}
			makeAccount := func(name string) *service.Account {
				return mustCreateAccount(s.T(), s.client, &service.Account{
					Name: name, Platform: tc.platform, Type: tc.accountType,
					Credentials: credentials, Extra: map[string]any{"openai_passthrough": true}, ErrorMessage: "saved diagnosis",
				})
			}
			account, peer := makeAccount("model unavailable"), makeAccount("healthy peer")
			attempt, err := s.repo.GetByID(s.ctx, account.ID)
			s.Require().NoError(err)
			update := s.client.Account.UpdateOneID(account.ID)
			switch tc.name {
			case "changed passthrough":
				update.SetExtra(map[string]any{"openai_passthrough": false})
			case "changed legacy passthrough":
				update.SetExtra(map[string]any{"openai_passthrough": true, "openai_oauth_passthrough": true})
			case "changed model filter":
				update.SetExtra(map[string]any{"openai_passthrough": true, "openai_passthrough_model_filter": true})
			case "changed mapping":
				update.SetCredentials(map[string]any{"model_mapping": map[string]any{"requested": "replacement"}})
			case "changed proxy":
				proxy := mustCreateProxy(s.T(), s.client, &service.Proxy{Name: "replacement proxy"})
				update.SetProxyID(proxy.ID)
			case "disabled":
				update.SetStatus(service.AccountStatusInactive)
			case "scheduling stopped":
				update.SetSchedulable(false)
			default:
				update.SetExtra(map[string]any{"openai_passthrough": true, "usage_updated": true})
			}
			s.Require().NoError(update.Exec(s.ctx))
			before, err := s.repo.GetByID(s.ctx, account.ID)
			s.Require().NoError(err)
			_, err = s.repo.sql.ExecContext(s.ctx, "DELETE FROM scheduler_outbox WHERE account_id = $1", account.ID)
			s.Require().NoError(err)
			cache := &schedulerCacheRecorder{}
			s.repo.schedulerCache = cache
			applied, err := s.repo.SetOpenAIModelCooldownIfUnchanged(s.ctx, attempt, model, until, reason)
			s.Require().NoError(err)
			s.Require().Equal(tc.wantCooldown, applied)
			applied, err = s.repo.SetOpenAIModelCooldownIfUnchanged(s.ctx, attempt, model, until.Add(time.Hour), "duplicate")
			s.Require().NoError(err)
			s.Require().False(applied)
			stored, err := s.repo.GetByID(s.ctx, account.ID)
			s.Require().NoError(err)
			s.Require().Equal(before.Status, stored.Status)
			s.Require().Equal(before.Schedulable, stored.Schedulable)
			s.Require().Equal(before.ErrorMessage, stored.ErrorMessage)
			s.Require().Equal(before.Credentials, stored.Credentials)
			s.Require().Nil(stored.RateLimitResetAt)
			s.Require().Nil(stored.TempUnschedulableUntil)
			var events int
			s.Require().NoError(scanSingleRow(s.ctx, s.repo.sql, "SELECT COUNT(*) FROM scheduler_outbox WHERE account_id = $1 AND event_type = $2",
				[]any{account.ID, service.SchedulerOutboxEventAccountChanged}, &events))
			if tc.wantCooldown {
				s.Require().True(stored.IsSchedulableForModel("gpt-5.3"))
				s.Require().False(stored.IsSchedulableForModel(model))
				s.Require().Equal(true, stored.Extra["usage_updated"])
				s.Require().Equal(true, stored.Extra["openai_passthrough"])
				limit := stored.Extra["model_rate_limits"].(map[string]any)[model].(map[string]any)
				s.Require().Equal(reason, limit["reason"])
				s.Require().Equal(until.Format(time.RFC3339Nano), limit["rate_limit_reset_at"])
				_, err := time.Parse(time.RFC3339Nano, limit["rate_limited_at"].(string))
				s.Require().NoError(err)
				s.Require().Equal(1, events)
				s.Require().Len(cache.setAccounts, 1)
				s.Require().Equal(account.ID, cache.setAccounts[0].ID)
				s.Require().Equal(stored.Extra, cache.setAccounts[0].Extra)
			} else {
				s.Require().Equal(before.Extra, stored.Extra)
				s.Require().Zero(events)
				s.Require().Empty(cache.setAccounts)
			}
			other, err := s.repo.GetByID(s.ctx, peer.ID)
			s.Require().NoError(err)
			s.Require().True(other.IsSchedulableForModel(model))
		})
	}
}

func (s *AccountRepoSuite) TestOpenAIModelCooldownPreservesOtherLimitsAndRearmsExpiredModel() {
	const reason = string(service.OpenAIModelUnavailableReason)
	const model = "vendor/model:beta"
	now := time.Now().UTC()
	expired := now.Add(-time.Hour).Format(time.RFC3339Nano)
	longer := now.Add(2 * time.Hour).In(time.FixedZone("offset", 8*60*60)).Format(time.RFC3339Nano)
	limits := map[string]any{
		model:               map[string]any{"rate_limit_reset_at": expired, "reason": reason},
		"old-unknown-model": map[string]any{"rate_limit_reset_at": expired, "reason": reason},
		"active-model":      map[string]any{"rate_limit_reset_at": longer, "reason": reason},
		"provider-limited":  map[string]any{"rate_limit_reset_at": longer, "reason": "provider"},
		"provider-expired":  map[string]any{"rate_limit_reset_at": expired, "reason": "provider"},
	}
	account := mustCreateAccount(s.T(), s.client, &service.Account{
		Name: "model deadline", Platform: service.PlatformOpenAI, Type: service.AccountTypeAPIKey,
		Extra: map[string]any{"model_rate_limits": limits, "unrelated": true},
	})
	cache := &schedulerCacheRecorder{}
	s.repo.schedulerCache = cache
	until := now.Add(30 * time.Minute)
	for _, key := range []string{"provider-limited", "active-model"} {
		applied, err := s.repo.SetOpenAIModelCooldownIfUnchanged(s.ctx, account, key, until, reason)
		s.Require().NoError(err)
		s.Require().False(applied)
	}
	s.Require().Empty(cache.setAccounts)
	applied, err := s.repo.SetOpenAIModelCooldownIfUnchanged(s.ctx, account, model, until, reason)
	s.Require().NoError(err)
	s.Require().True(applied)
	s.Require().Len(cache.setAccounts, 1)
	stored := cache.setAccounts[0]
	s.Require().Equal(true, stored.Extra["unrelated"])
	current := stored.Extra["model_rate_limits"].(map[string]any)
	s.Require().Equal(until.Format(time.RFC3339Nano), current[model].(map[string]any)["rate_limit_reset_at"])
	s.Require().NotContains(current, "old-unknown-model")
	for _, key := range []string{"provider-limited", "provider-expired", "active-model"} {
		s.Require().Equal(limits[key], current[key])
	}
}

func (s *AccountRepoSuite) TestOpenAIModelCooldownRejectsInvalidWritesAndTreatsKeysLiterally() {
	const reason = string(service.OpenAIModelUnavailableReason)
	until := time.Now().Add(15 * time.Minute)
	account := mustCreateAccount(s.T(), s.client, &service.Account{
		Name: "model key", Platform: service.PlatformOpenAI, Type: service.AccountTypeAPIKey,
	})
	cache := &schedulerCacheRecorder{}
	s.repo.schedulerCache = cache
	for _, key := range []string{"", " ", "gpt\x00invalid", "openai:image_generation", strings.Repeat("x", 257)} {
		applied, err := s.repo.SetOpenAIModelCooldownIfUnchanged(s.ctx, account, key, until, reason)
		s.Require().NoError(err)
		s.Require().False(applied)
	}
	applied, err := s.repo.SetOpenAIModelCooldownIfUnchanged(s.ctx, account, "gpt-5.4", time.Now().Add(-time.Minute), reason)
	s.Require().NoError(err)
	s.Require().False(applied)
	s.Require().Empty(cache.setAccounts)

	const literal = "vendor/foo',{}[test]"
	s.Require().NoError(s.client.Account.UpdateOneID(account.ID).SetExtra(map[string]any{
		"model_rate_limits": map[string]any{literal: map[string]any{"rate_limit_reset_at": "2026-02-30T00:00:00Z"}},
	}).Exec(s.ctx))
	applied, err = s.repo.SetOpenAIModelCooldownIfUnchanged(s.ctx, account, literal, until, reason)
	s.Require().NoError(err)
	s.Require().True(applied)
	s.Require().Len(cache.setAccounts, 1)
	limits := cache.setAccounts[0].Extra["model_rate_limits"].(map[string]any)
	s.Require().Len(limits, 1)
	s.Require().Equal(reason, limits[literal].(map[string]any)["reason"])
}

func (s *AccountRepoSuite) TestOpenAIModelCooldownStaleAccountEdit() {
	const model = "gpt-5.4"
	const reason = string(service.OpenAIModelUnavailableReason)
	until := time.Now().UTC().Add(30 * time.Minute)
	form := mustCreateAccount(s.T(), s.client, &service.Account{
		Name: "before rejection", Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth,
		Credentials: map[string]any{"access_token": "original"},
	})
	applied, err := s.repo.SetOpenAIModelCooldownIfUnchanged(s.ctx, form, model, until, reason)
	s.Require().NoError(err)
	s.Require().True(applied)
	form.Name = "edited after rejection"
	s.Require().NoError(s.repo.Update(s.ctx, form))
	cooling, err := s.repo.GetByID(s.ctx, form.ID)
	s.Require().NoError(err)
	s.Require().Equal(form.Name, cooling.Name)
	s.Require().False(cooling.IsSchedulableForModel(model))
	original := cooling.Extra["model_rate_limits"].(map[string]any)
	s.Require().Equal(until.Format(time.RFC3339Nano), original[model].(map[string]any)["rate_limit_reset_at"])

	// An old form cannot extend the deadline or introduce another rejection.
	edited := map[string]any{"reason": reason, "rate_limit_reset_at": until.Add(time.Hour).Format(time.RFC3339)}
	cooling.Extra["model_rate_limits"] = map[string]any{model: edited, "gpt-5.5": edited}
	s.Require().NoError(s.repo.Update(s.ctx, cooling))
	stored, err := s.repo.GetByID(s.ctx, form.ID)
	s.Require().NoError(err)
	s.Require().Equal(original, stored.Extra["model_rate_limits"])

	// Explicit recovery wins against an edit submitted after it.
	s.Require().NoError(s.repo.ClearModelRateLimits(s.ctx, form.ID))
	s.Require().NoError(s.repo.Update(s.ctx, stored))
	cleared, err := s.repo.GetByID(s.ctx, form.ID)
	s.Require().NoError(err)
	s.Require().NotContains(cleared.Extra, "model_rate_limits")

	// A later provider limit on the same model also wins against the old form.
	s.Require().NoError(s.repo.SetModelRateLimit(s.ctx, form.ID, model, until.Add(2*time.Hour), "provider"))
	provider, err := s.repo.GetByID(s.ctx, form.ID)
	s.Require().NoError(err)
	cleared.Extra["model_rate_limits"] = original
	s.Require().NoError(s.repo.Update(s.ctx, cleared))
	stored, err = s.repo.GetByID(s.ctx, form.ID)
	s.Require().NoError(err)
	s.Require().Equal(provider.Extra["model_rate_limits"], stored.Extra["model_rate_limits"])
	s.Require().Equal(reason, original[model].(map[string]any)["reason"], "the submitted map may be shared")
}

func (s *AccountRepoSuite) TestOpenAIModelCooldownAccountEditScope() {
	const model = "gpt-5.4"
	until := time.Now().UTC().Add(time.Hour).Format(time.RFC3339)
	rejection := map[string]any{"reason": string(service.OpenAIModelUnavailableReason), "rate_limit_reset_at": until}
	ordinary := map[string]any{"reason": "provider", "rate_limit_reset_at": until}
	for _, mode := range []string{"credentials", "mapping", "proxy", "passthrough", "legacy passthrough", "filter", "compatible", "unrelated platform"} {
		s.Run(mode, func() {
			platform := service.PlatformOpenAI
			switch mode {
			case "compatible":
				platform = service.PlatformDeepseek
			case "unrelated platform":
				platform = service.PlatformAnthropic
			}
			form := mustCreateAccount(s.T(), s.client, &service.Account{
				Name: "edited route", Platform: platform, Type: service.AccountTypeAPIKey,
				Credentials: map[string]any{"api_key": "original"},
				Extra: map[string]any{"model_rate_limits": map[string]any{
					model: rejection, "other": ordinary,
				}},
			})
			switch mode {
			case "credentials", "unrelated platform":
				form.Credentials["api_key"] = "replacement"
			case "mapping":
				form.Credentials["model_mapping"] = map[string]any{"alias": model}
			case "proxy":
				proxy := mustCreateProxy(s.T(), s.client, &service.Proxy{Name: "edited route proxy"})
				form.ProxyID = &proxy.ID
			case "passthrough":
				form.Extra["openai_passthrough"] = true
			case "legacy passthrough":
				form.Extra["openai_oauth_passthrough"] = true
			case "filter":
				form.Extra["openai_passthrough_model_filter"] = true
			case "compatible":
				delete(form.Extra["model_rate_limits"].(map[string]any), model)
			}
			s.Require().NoError(s.repo.Update(s.ctx, form))
			stored, err := s.repo.GetByID(s.ctx, form.ID)
			s.Require().NoError(err)
			expected := map[string]any{"other": ordinary}
			if mode == "compatible" || mode == "unrelated platform" {
				expected[model] = rejection
			}
			s.Require().Equal(expected, stored.Extra["model_rate_limits"])
		})
	}
}

func TestOpenAIModelCooldownRefreshesWarmSchedulerAfterCommit(t *testing.T) {
	ctx := context.Background()
	client := testEntClient(t)
	account := mustCreateAccount(t, client, &service.Account{
		Name: "scheduler model rejection", Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth,
		Credentials: map[string]any{"plan_type": "pro"},
	})
	t.Cleanup(func() {
		_, err := integrationDB.ExecContext(ctx, "DELETE FROM scheduler_outbox WHERE account_id = $1", account.ID)
		require.NoError(t, err)
		_, err = integrationDB.ExecContext(ctx, "DELETE FROM accounts WHERE id = $1", account.ID)
		require.NoError(t, err)
	})
	rdb := testRedis(t)
	repo := newAccountRepositoryWithSQL(client, integrationDB, NewSchedulerCache(rdb))
	reader := NewSchedulerCache(rdb)
	bucket := service.SchedulerBucket{GroupID: 2, Platform: account.Platform, Mode: service.SchedulerModeSingle}
	token, err := reader.CaptureBucketWriteToken(ctx, bucket)
	require.NoError(t, err)
	require.NoError(t, reader.SetSnapshot(ctx, bucket, token, []service.Account{*account}))
	check := func(available bool) {
		t.Helper()
		snapshot, hit, err := reader.GetSnapshot(ctx, bucket)
		require.NoError(t, err)
		require.True(t, hit)
		require.Len(t, snapshot, 1)
		full, err := reader.GetAccount(ctx, account.ID)
		require.NoError(t, err)
		require.NotNil(t, full)
		for _, cached := range []*service.Account{snapshot[0], full} {
			require.Equal(t, available, cached.IsSchedulableForModel("gpt-5.4"))
			require.True(t, cached.IsSchedulableForModel("gpt-5.5"))
		}
	}
	check(true)
	tx := testEntTx(t)
	applied, err := repo.SetOpenAIModelCooldownIfUnchanged(dbent.NewTxContext(ctx, tx), account, "gpt-5.4",
		time.Now().Add(15*time.Minute), string(service.OpenAIModelUnavailableReason))
	require.NoError(t, err)
	require.True(t, applied)
	check(true)
	require.NoError(t, tx.Commit())
	check(false)
}

func TestOpenAIModelCooldownConcurrentAndReauthorizedAttempts(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	client := testEntClient(t)
	account := mustCreateAccount(t, client, &service.Account{
		Name: "concurrent model rejection", Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth,
		Credentials: map[string]any{"access_token": "original"},
	})
	t.Cleanup(func() {
		_, err := integrationDB.ExecContext(context.Background(), "DELETE FROM scheduler_outbox WHERE account_id = $1", account.ID)
		require.NoError(t, err)
		_, err = integrationDB.ExecContext(context.Background(), "DELETE FROM accounts WHERE id = $1", account.ID)
		require.NoError(t, err)
	})
	repo := newAccountRepositoryWithSQL(client, integrationDB, nil)
	attempt, err := repo.GetByID(ctx, account.ID)
	require.NoError(t, err)
	type outcome struct {
		applied bool
		err     error
	}
	const reason = string(service.OpenAIModelUnavailableReason)
	until := time.Now().Add(15 * time.Minute)
	models := []string{"gpt-5.3-codex", "gpt-5.4", "gpt-5.3-codex", "gpt-5.4"}
	start := make(chan struct{})
	results := make(chan outcome, len(models))
	for _, model := range models {
		go func() {
			<-start
			applied, err := repo.SetOpenAIModelCooldownIfUnchanged(ctx, attempt, model, until, reason)
			results <- outcome{applied, err}
		}()
	}
	close(start)
	appliedCount := 0
	for range models {
		result := <-results
		require.NoError(t, result.err)
		if result.applied {
			appliedCount++
		}
	}
	require.Equal(t, 2, appliedCount)
	stored, err := repo.GetByID(ctx, account.ID)
	require.NoError(t, err)
	require.False(t, stored.IsSchedulableForModel("gpt-5.3-codex"))
	require.False(t, stored.IsSchedulableForModel("gpt-5.4"))
	require.True(t, stored.IsSchedulableForModel("gpt-5.5"))
	countEvents := func() int {
		t.Helper()
		var events int
		require.NoError(t, integrationDB.QueryRowContext(ctx, "SELECT COUNT(*) FROM scheduler_outbox WHERE account_id = $1 AND event_type = $2",
			account.ID, service.SchedulerOutboxEventAccountChanged).Scan(&events))
		return events
	}
	require.Equal(t, 2, countEvents())

	require.NoError(t, client.Account.UpdateOneID(account.ID).SetStatus(service.AccountStatusInactive).SetSchedulable(false).Exec(ctx))
	disabled, err := repo.GetByID(ctx, account.ID)
	require.NoError(t, err)
	require.NoError(t, client.Account.UpdateOneID(account.ID).SetStatus(service.StatusActive).SetSchedulable(true).Exec(ctx))
	applied, err := repo.SetOpenAIModelCooldownIfUnchanged(ctx, disabled, "gpt-5.5", until, reason)
	require.NoError(t, err)
	require.False(t, applied, "a stale inactive snapshot must not undo an explicit reactivation")
	require.NoError(t, client.Account.UpdateOneID(account.ID).SetCredentials(map[string]any{"access_token": "reauthorized"}).Exec(ctx))
	applied, err = repo.SetOpenAIModelCooldownIfUnchanged(ctx, attempt, "gpt-5.5", until, reason)
	require.NoError(t, err)
	require.False(t, applied, "an earlier response must not affect the new credential")
	reauthorized, err := repo.GetByID(ctx, account.ID)
	require.NoError(t, err)
	require.True(t, reauthorized.IsSchedulableForModel("gpt-5.5"))
	require.Equal(t, 2, countEvents())

	applied, err = repo.SetOpenAIModelCooldownIfUnchanged(ctx, reauthorized, "gpt-5.5", until, reason)
	require.NoError(t, err)
	require.True(t, applied, "a fresh rejection can cool down the model for the current credential")
	require.Equal(t, 3, countEvents())
}

func (s *AccountRepoSuite) TestOpenAIFreePlanObservationCAS() {
	for _, mode := range []string{"downgrade", "rotated credential", "changed proxy"} {
		s.Run(mode, func() {
			account := &service.Account{
				Name: "observed-free-plan", Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth,
				Status: service.StatusActive, Schedulable: true,
				Credentials: map[string]any{
					"access_token": "observed", "refresh_token": "original",
					"plan_type": "plus", "subscription_expires_at": "2026-12-10T00:00:00Z", "subscription_is_delinquent": true,
				},
			}
			s.Require().NoError(s.repo.Create(s.ctx, account))
			observed, err := s.repo.GetByID(s.ctx, account.ID)
			s.Require().NoError(err)
			switch mode {
			case "rotated credential":
				s.Require().NoError(s.repo.UpdateCredentials(s.ctx, account.ID,
					map[string]any{"access_token": "observed", "refresh_token": "rotated", "plan_type": "plus"}))
			case "changed proxy":
				proxy, err := s.client.Proxy.Create().SetName("observed-free-proxy").SetProtocol("http").
					SetHost("127.0.0.1").SetPort(12346).SetStatus(service.StatusActive).Save(s.ctx)
				s.Require().NoError(err)
				_, err = s.repo.sql.ExecContext(s.ctx, "UPDATE accounts SET proxy_id = $1 WHERE id = $2", proxy.ID, account.ID)
				s.Require().NoError(err)
			}
			cache := &schedulerCacheRecorder{}
			s.repo.schedulerCache = cache
			applied, err := s.repo.ApplyOpenAIFreePlanIfUnchanged(s.ctx, observed)
			s.Require().NoError(err)
			current, err := s.repo.GetByID(s.ctx, account.ID)
			s.Require().NoError(err)

			if mode != "downgrade" {
				s.Require().False(applied)
				s.Require().True(current.IsSchedulable())
				s.Require().Equal("plus", current.GetCredential("plan_type"))
				s.Require().Empty(cache.setAccounts)
				return
			}
			s.Require().True(applied)
			s.Require().True(current.IsOpenAIFreePlan())
			s.Require().Equal(service.AccountStatusInactive, current.Status)
			s.Require().False(current.Schedulable)
			s.Require().Equal("original", current.GetCredential("refresh_token"))
			s.Require().Empty(current.GetCredential("subscription_expires_at"))
			s.Require().Nil(current.Credentials["subscription_is_delinquent"])
			s.Require().Len(cache.setAccounts, 1)
			s.Require().False(cache.setAccounts[0].IsSchedulable())
			applied, err = s.repo.ApplyOpenAIFreePlanIfUnchanged(s.ctx, current)
			s.Require().NoError(err)
			s.Require().False(applied)
			s.Require().Len(cache.setAccounts, 1)
		})
	}
}

func (s *AccountRepoSuite) TestOpenAIOAuthSuccessCAS_RefreshOrConcurrentEdit() {
	for _, mode := range []string{"success", "same_owner_reauthorization", "different_owner", "proxy"} {
		s.Run(mode, func() {
			account := mustCreateAccount(s.T(), s.client, &service.Account{Name: "openai-success-cas-" + mode, Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth, Status: service.StatusActive, Schedulable: true, Credentials: map[string]any{"access_token": "observed", "refresh_token": "observed-refresh", "chatgpt_account_id": "workspace", "chatgpt_user_id": "user"}})
			observed, err := s.repo.GetByID(s.ctx, account.ID)
			s.Require().NoError(err)
			switch mode {
			case "same_owner_reauthorization", "different_owner":
				current := map[string]any{"access_token": "admin-access", "refresh_token": "admin-refresh", "chatgpt_account_id": "workspace", "chatgpt_user_id": "user"}
				if mode == "different_owner" {
					current["chatgpt_user_id"] = "other-user"
				}
				s.Require().NoError(s.repo.UpdateCredentials(s.ctx, account.ID, current))
			case "proxy":
				proxy, createErr := s.client.Proxy.Create().SetName("openai-cas-proxy").SetProtocol("http").SetHost("127.0.0.1").SetPort(12345).SetStatus(service.StatusActive).Save(s.ctx)
				s.Require().NoError(createErr)
				_, err = s.repo.sql.ExecContext(s.ctx, "UPDATE accounts SET proxy_id = $1 WHERE id = $2", proxy.ID, account.ID)
				s.Require().NoError(err)
			}
			cache := &schedulerCacheRecorder{}
			s.repo.schedulerCache = cache
			_, err = s.repo.sql.ExecContext(s.ctx, "DELETE FROM scheduler_outbox WHERE account_id = $1", account.ID)
			s.Require().NoError(err)
			applied, err := s.repo.UpdateOpenAIOAuthCredentialsIfUnchanged(s.ctx, account.ID, observed.Credentials, observed.ProxyID, map[string]any{"access_token": "rotated", "refresh_token": "rotated-refresh", "chatgpt_account_id": "workspace", "chatgpt_user_id": "user"})
			s.Require().NoError(err)
			s.Require().Equal(mode == "success", applied)
			got, err := s.repo.GetByID(s.ctx, account.ID)
			s.Require().NoError(err)
			var count int
			err = scanSingleRow(s.ctx, s.repo.sql, "SELECT COUNT(*) FROM scheduler_outbox WHERE event_type = $1 AND account_id = $2", []any{service.SchedulerOutboxEventAccountChanged, account.ID}, &count)
			s.Require().NoError(err)
			if mode == "success" {
				s.Require().Equal("rotated-refresh", got.GetOpenAIRefreshToken())
				s.Require().Len(cache.setAccounts, 1)
				s.Require().Equal(1, count)
			} else {
				s.Require().NotEqual("rotated-refresh", got.GetOpenAIRefreshToken())
				s.Require().Empty(cache.setAccounts)
				s.Require().Zero(count)
			}
		})
	}
}

func (s *AccountRepoSuite) TestOpenAIOAuthRefreshErrorCAS_PreservesSchedulingAndRecovery() {
	for _, mode := range []string{"enabled", "admin_disabled", "reauthorized"} {
		s.Run(mode, func() {
			account := mustCreateAccount(s.T(), s.client, &service.Account{
				Name: "openai-refresh-error-" + mode, Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth,
				Credentials: map[string]any{"access_token": "observed", "refresh_token": "observed-refresh"},
			})
			observed, err := s.repo.GetByID(s.ctx, account.ID)
			s.Require().NoError(err)
			switch mode {
			case "admin_disabled":
				s.Require().NoError(s.repo.SetSchedulable(s.ctx, account.ID, false))
			case "reauthorized":
				s.Require().NoError(s.repo.UpdateCredentials(s.ctx, account.ID, map[string]any{"access_token": "rotated", "refresh_token": "rotated-refresh"}))
			}
			applied, err := s.repo.SetOpenAIOAuthRefreshErrorIfCredentialsUnchanged(s.ctx, account.ID, observed.Credentials, observed.ProxyID, "refresh rejected")
			s.Require().NoError(err)
			latest, err := s.repo.GetByID(s.ctx, account.ID)
			s.Require().NoError(err)
			if mode == "reauthorized" {
				s.Require().False(applied)
				s.Require().True(latest.IsSchedulable())
				s.Require().Equal("rotated-refresh", latest.GetOpenAIRefreshToken())
				return
			}

			s.Require().True(applied)
			s.Require().Equal(service.StatusError, latest.Status)
			s.Require().False(latest.IsSchedulable())
			s.Require().Equal(mode == "enabled", latest.Schedulable)
			limiter := service.NewRateLimitService(s.repo, nil, nil, nil)
			result, err := limiter.RecoverAccountAfterSuccessfulTest(s.ctx, account.ID)
			s.Require().NoError(err)
			s.Require().True(result.ClearedError)
			latest, err = s.repo.GetByID(s.ctx, account.ID)
			s.Require().NoError(err)
			s.Require().Equal(service.StatusActive, latest.Status)
			s.Require().Equal(mode == "enabled", latest.IsSchedulable())
		})
	}
}

func (s *AccountRepoSuite) TestOpenAIInferenceAuthErrorCAS() {
	for _, mode := range []string{"oauth", "api_key", "rotated", "disabled"} {
		s.Run(mode, func() {
			accountType := service.AccountTypeOAuth
			credentials := map[string]any{"access_token": "observed", "refresh_token": "observed-refresh"}
			if mode == "api_key" {
				accountType, credentials = service.AccountTypeAPIKey, map[string]any{"api_key": "observed"}
			}
			status := service.StatusActive
			if mode == "disabled" {
				status = service.StatusDisabled
			}
			account := mustCreateAccount(s.T(), s.client, &service.Account{
				Name: "openai-inference-auth-error-" + mode, Platform: service.PlatformOpenAI, Type: accountType,
				Status: status, Schedulable: true, Credentials: credentials,
			})
			observed, err := s.repo.GetByID(s.ctx, account.ID)
			s.Require().NoError(err)
			if mode == "rotated" {
				s.Require().NoError(s.repo.UpdateCredentials(s.ctx, account.ID, map[string]any{"access_token": "observed", "refresh_token": "new-refresh"}))
			}
			_, err = s.repo.sql.ExecContext(s.ctx, "DELETE FROM scheduler_outbox WHERE account_id = $1", account.ID)
			s.Require().NoError(err)
			const message = "OpenAI upstream authentication failed (401)"
			applied, err := s.repo.SetOpenAIInferenceAuthErrorIfUnchanged(s.ctx, observed, message)
			s.Require().NoError(err)
			wantApplied := mode == "oauth" || mode == "api_key"
			s.Require().Equal(wantApplied, applied)
			current, err := s.repo.GetByID(s.ctx, account.ID)
			s.Require().NoError(err)
			var outboxCount int
			err = scanSingleRow(s.ctx, s.repo.sql, "SELECT COUNT(*) FROM scheduler_outbox WHERE event_type = $1 AND account_id = $2", []any{service.SchedulerOutboxEventAccountChanged, account.ID}, &outboxCount)
			s.Require().NoError(err)
			if wantApplied {
				s.Require().Equal(service.StatusError, current.Status)
				s.Require().False(current.Schedulable)
				s.Require().Equal(message, current.ErrorMessage)
				s.Require().Equal(1, outboxCount)
			} else {
				s.Require().Equal(status, current.Status)
				s.Require().Empty(current.ErrorMessage)
				s.Require().Zero(outboxCount)
			}
		})
	}
}

func (s *AccountRepoSuite) TestOpenAIAccessProbeStartupPagesOnlyRecoverableErrors() {
	const message = "Token refresh failed (non-retryable): OpenAI OAuth credentials permanently rejected; sign in again"
	add := func(name string, mutate func(*dbent.AccountCreate)) int64 {
		create := s.client.Account.Create().SetName(name).SetPlatform(service.PlatformOpenAI).
			SetType(service.AccountTypeOAuth).SetStatus(service.StatusError).
			SetSchedulable(true).SetErrorMessage(message)
		if mutate != nil {
			mutate(create)
		}
		row, err := create.Save(s.ctx)
		s.Require().NoError(err)
		return row.ID
	}

	cursor := add("before-cursor", nil)
	first := add("first-matching", nil)
	add("manual-stop", func(b *dbent.AccountCreate) { b.SetSchedulable(false) })
	add("other-failure", func(b *dbent.AccountCreate) { b.SetErrorMessage("operator isolation") })
	add("active", func(b *dbent.AccountCreate) { b.SetStatus(service.StatusActive) })
	add("other-platform", func(b *dbent.AccountCreate) { b.SetPlatform(service.PlatformAnthropic) })
	add("api-key", func(b *dbent.AccountCreate) { b.SetType(service.AccountTypeAPIKey) })
	add("deleted", func(b *dbent.AccountCreate) { b.SetDeletedAt(time.Now()) })
	second := add("second-matching", nil)
	for _, expected := range []int64{first, second} {
		page, err := s.repo.ListOpenAIOAuthRefreshErrors(s.ctx, cursor, 1, message)
		s.Require().NoError(err)
		s.Require().Len(page, 1)
		s.Require().Equal(expected, page[0].ID)
		cursor = page[0].ID
	}
	page, err := s.repo.ListOpenAIOAuthRefreshErrors(s.ctx, cursor, 1, message)
	s.Require().NoError(err)
	s.Require().Empty(page)
}

func (s *AccountRepoSuite) TestOpenAIAccessProbeCAS_RecoversOnlyMatchingRefreshError() {
	const refreshMessage = "Token refresh failed (non-retryable): OpenAI OAuth credentials permanently rejected; sign in again"
	for _, mode := range []string{"matching", "new_credentials", "new_proxy", "new_error", "manually_stopped", "already_active"} {
		s.Run(mode, func() {
			account := mustCreateAccount(s.T(), s.client, &service.Account{
				Name: "openai-access-probe-" + mode, Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth,
				Credentials: map[string]any{"access_token": "observed", "refresh_token": "observed-refresh"},
				Status:      service.StatusError, ErrorMessage: refreshMessage, Schedulable: true,
			})
			observed, err := s.repo.GetByID(s.ctx, account.ID)
			s.Require().NoError(err)
			// Persist a separate cooldown that a credential check cannot clear.
			_, err = s.repo.sql.ExecContext(s.ctx, "UPDATE accounts SET rate_limit_reset_at = now() + interval '1 hour' WHERE id = $1", account.ID)
			s.Require().NoError(err)
			switch mode {
			case "new_credentials":
				s.Require().NoError(s.repo.UpdateCredentials(s.ctx, account.ID, map[string]any{"access_token": "rotated", "refresh_token": "new-refresh"}))
			case "new_proxy":
				proxy, proxyErr := s.client.Proxy.Create().SetName("openai-access-probe-proxy").SetProtocol("http").SetHost("127.0.0.1").SetPort(12345).SetStatus(service.StatusActive).Save(s.ctx)
				s.Require().NoError(proxyErr)
				_, err = s.repo.sql.ExecContext(s.ctx, "UPDATE accounts SET proxy_id = $1 WHERE id = $2", proxy.ID, account.ID)
				s.Require().NoError(err)
			case "new_error":
				_, err = s.repo.sql.ExecContext(s.ctx, "UPDATE accounts SET error_message = 'operator isolation' WHERE id = $1", account.ID)
				s.Require().NoError(err)
			case "manually_stopped":
				s.Require().NoError(s.repo.SetSchedulable(s.ctx, account.ID, false))
			case "already_active":
				s.Require().NoError(s.repo.ClearError(s.ctx, account.ID))
			}
			before, err := s.repo.GetByID(s.ctx, account.ID)
			s.Require().NoError(err)
			_, err = s.repo.sql.ExecContext(s.ctx, "DELETE FROM scheduler_outbox WHERE account_id = $1", account.ID)
			s.Require().NoError(err)
			applied, err := s.repo.ClearOpenAIOAuthRefreshErrorIfCredentialsUnchanged(s.ctx, account.ID, observed.Credentials, observed.ProxyID, refreshMessage)
			s.Require().NoError(err)
			s.Require().Equal(mode == "matching", applied)
			after, err := s.repo.GetByID(s.ctx, account.ID)
			s.Require().NoError(err)
			s.Require().Equal(before.Schedulable, after.Schedulable)
			s.Require().Equal(before.Credentials, after.Credentials)
			s.Require().Equal(before.RateLimitResetAt, after.RateLimitResetAt)
			var events int
			err = scanSingleRow(s.ctx, s.repo.sql, "SELECT COUNT(*) FROM scheduler_outbox WHERE event_type = $1 AND account_id = $2", []any{service.SchedulerOutboxEventAccountChanged, account.ID}, &events)
			s.Require().NoError(err)
			if applied {
				s.Require().Equal(service.StatusActive, after.Status)
				s.Require().Empty(after.ErrorMessage)
				s.Require().Equal(1, events)
			} else {
				s.Require().Equal(before.Status, after.Status)
				s.Require().Equal(before.ErrorMessage, after.ErrorMessage)
				s.Require().Zero(events)
			}
		})
	}
}

func TestAccountRepoOpenAIOAuthSuccessCAS_OuterTransactionPublication(t *testing.T) {
	client := testEntClient(t)
	parentCtx := context.Background()
	for _, commit := range []bool{false, true} {
		t.Run(map[bool]string{false: "rollback", true: "commit"}[commit], func(t *testing.T) {
			repo := newAccountRepositoryWithSQL(client, integrationDB, nil)
			account := mustCreateAccount(t, client, &service.Account{Name: "openai-transaction-cas", Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth, Status: service.StatusActive, Credentials: map[string]any{"access_token": "observed"}})
			t.Cleanup(func() {
				_, _ = integrationDB.ExecContext(context.Background(), "DELETE FROM scheduler_outbox WHERE account_id = $1", account.ID)
				_ = client.Account.DeleteOneID(account.ID).Exec(context.Background())
			})
			observed, err := repo.GetByID(parentCtx, account.ID)
			require.NoError(t, err)
			_, err = repo.sql.ExecContext(parentCtx, "DELETE FROM scheduler_outbox WHERE account_id = $1", account.ID)
			require.NoError(t, err)
			cache := &schedulerCacheRecorder{}
			repo.schedulerCache = cache
			tx, err := client.Tx(parentCtx)
			require.NoError(t, err)
			t.Cleanup(func() { _ = tx.Rollback() })
			ctx := dbent.NewTxContext(parentCtx, tx)
			applied, err := repo.UpdateOpenAIOAuthCredentialsIfUnchanged(ctx, account.ID, observed.Credentials, observed.ProxyID, map[string]any{"access_token": "rotated"})
			require.NoError(t, err)
			require.True(t, applied)
			require.Empty(t, cache.setAccounts)
			if commit {
				require.NoError(t, tx.Commit())
			} else {
				require.NoError(t, tx.Rollback())
			}
			got, err := repo.GetByID(parentCtx, account.ID)
			require.NoError(t, err)
			var count int
			err = scanSingleRow(parentCtx, repo.sql, "SELECT COUNT(*) FROM scheduler_outbox WHERE event_type = $1 AND account_id = $2", []any{service.SchedulerOutboxEventAccountChanged, account.ID}, &count)
			require.NoError(t, err)
			if commit {
				require.Equal(t, "rotated", got.GetOpenAIAccessToken())
				require.Len(t, cache.setAccounts, 1)
				require.Equal(t, 1, count)
			} else {
				require.Equal(t, "observed", got.GetOpenAIAccessToken())
				require.Empty(t, cache.setAccounts)
				require.Zero(t, count)
			}
		})
	}
}

func TestOpenAIOAuthSuccessCAS_AtomicOutboxFailureRollsBackCredentials(t *testing.T) {
	client := testEntClient(t)
	account := mustCreateAccount(t, client, &service.Account{Name: "openai-cas-atomic-failure", Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth, Status: service.StatusActive, Credentials: map[string]any{"access_token": "observed", "refresh_token": "observed-refresh"}})
	t.Cleanup(func() {
		_, _ = integrationDB.ExecContext(context.Background(), "DELETE FROM scheduler_outbox WHERE account_id = $1", account.ID)
		_ = client.Account.DeleteOneID(account.ID).Exec(context.Background())
	})
	repo := newAccountRepositoryWithSQL(client, &failAtomicSchedulerOutboxSQLExecutor{sqlExecutor: integrationDB}, nil)
	applied, err := repo.UpdateOpenAIOAuthCredentialsIfUnchanged(context.Background(), account.ID, account.Credentials, account.ProxyID, map[string]any{"access_token": "rotated", "refresh_token": "rotated-refresh"})
	require.Error(t, err)
	require.False(t, applied)
	got, err := repo.GetByID(context.Background(), account.ID)
	require.NoError(t, err)
	require.Equal(t, "observed-refresh", got.GetOpenAIRefreshToken())
	var count int
	require.NoError(t, integrationDB.QueryRowContext(context.Background(), "SELECT COUNT(*) FROM scheduler_outbox WHERE account_id = $1", account.ID).Scan(&count))
	require.Zero(t, count)
}
