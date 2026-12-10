//go:build unit

package service

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type openAICredentialDisableTestRepo struct {
	AccountRepository
	disable func(*Account) (bool, error)
}

func (r openAICredentialDisableTestRepo) DisableOpenAICredentialIfUnchanged(_ context.Context, attempted *Account) (bool, error) {
	return r.disable(attempted)
}

func TestOpenAIOAuthCredentialFailureDoesNotRetryCancellationOrUnclassifiedErrors(t *testing.T) {
	account, _, _, _ := newOpenAIRecoveryFixture()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for _, tc := range []struct {
		name string
		ctx  context.Context
		err  error
	}{
		{"canceled", ctx, &openai.RefreshTokenError{Permanent: true}},
		{"transient", context.Background(), &openai.RefreshTokenError{StatusCode: http.StatusServiceUnavailable}},
		{"unclassified", context.Background(), errors.New("credential store unavailable")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			svc := &OpenAIGatewayService{accountRepo: openAICredentialDisableTestRepo{disable: func(*Account) (bool, error) {
				t.Fatal("unclassified or canceled credential failures must not close scheduling")
				return false, nil
			}}}
			err := svc.openAICredentialFailoverError(tc.ctx, c, account, withOpenAICredentialFailureAccount(tc.err, account))
			var failure *UpstreamFailoverError
			require.False(t, errors.As(err, &failure))
			if tc.ctx.Err() != nil {
				require.ErrorIs(t, err, tc.ctx.Err())
			} else {
				require.ErrorIs(t, err, tc.err)
			}
			_, hasEvents := c.Get(OpsUpstreamErrorsKey)
			require.False(t, hasEvents)
		})
	}
}

func TestOpenAIOAuthCredentialFailureEntersFailoverAndRecordsCause(t *testing.T) {
	account, repo, executor, provider := newOpenAIRecoveryFixture()
	account.Credentials["access_token"] = codexTestJWTExpiry(time.Now().Add(-time.Minute).Unix())
	repo.account = snapshotOAuthRefreshAccount(account)
	executor.refresh = func(context.Context, *Account) (map[string]any, error) {
		return nil, openai.NewRefreshTokenError(http.StatusBadRequest, []byte(`{"error":{"code":"refresh_token_reused","message":"secret-must-not-leak"}}`))
	}
	svc := &OpenAIGatewayService{openAITokenProvider: provider}
	for range 2 {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		token, _, err := svc.GetRequestCredential(context.Background(), c, account)
		require.Empty(t, token)
		var failure *UpstreamFailoverError
		require.ErrorAs(t, err, &failure)
		require.True(t, failure.IsCredentialFailure())
		require.True(t, failure.ShouldRetryNextAccount())
		require.False(t, failure.RetryableOnSameAccount)
		require.Equal(t, GatewayFailureScopeAccount, failure.Scope)
		require.EqualValues(t, "openai_oauth_reauth_required", failure.Reason)
		require.Equal(t, http.StatusServiceUnavailable, failure.ClientStatusCode)
		require.Empty(t, failure.ResponseBody)
		require.False(t, c.Writer.Written(), "the handler must still be able to try another account")
		events := c.MustGet(OpsUpstreamErrorsKey).([]*OpsUpstreamErrorEvent)
		require.Len(t, events, 1)
		require.Equal(t, "account_auth", events[0].Stage)
		require.Equal(t, "credential_failover", events[0].Kind)
		require.Equal(t, account.ID, events[0].AccountID)
		require.Nil(t, events[0].ProxyID)
		require.Equal(t, opsProxyNameUnknown, events[0].ProxyName)
		require.Contains(t, events[0].Message, "sign in again")
		require.NotContains(t, events[0].Message, "secret")
	}
	require.Equal(t, int32(1), executor.calls.Load(), "do not refresh a known rejected credential again")
	require.Zero(t, repo.setError, "an unguarded status update cannot identify the failed credential")
	require.Equal(t, account.Credentials, repo.account.Credentials)
}

func TestOpenAICredentialUnavailableClosesOnlyTheFailedAccount(t *testing.T) {
	for _, plan := range []string{"pro", ""} {
		t.Run("plan="+plan, func(t *testing.T) {
			account, repo, executor, provider := newOpenAIRecoveryFixture()
			healthy := snapshotOAuthRefreshAccount(account)
			healthy.ID++
			if plan != "" {
				account.Credentials["plan_type"] = plan
			}
			account.Credentials["access_token"] = codexTestJWTExpiry(time.Now().Add(-time.Minute).Unix())
			repo.account = snapshotOAuthRefreshAccount(account)
			executor.refresh = func(context.Context, *Account) (map[string]any, error) {
				return nil, &openai.RefreshTokenError{StatusCode: http.StatusUnauthorized, Permanent: true}
			}
			writes := 0
			svc := &OpenAIGatewayService{openAITokenProvider: provider, accountRepo: openAICredentialDisableTestRepo{
				AccountRepository: repo,
				disable: func(attempted *Account) (bool, error) {
					require.Equal(t, account.ID, attempted.ID)
					require.Equal(t, account.Credentials, attempted.Credentials)
					if repo.account.Status == AccountStatusInactive && !repo.account.Schedulable {
						return false, nil
					}
					repo.account.Status, repo.account.Schedulable = AccountStatusInactive, false
					writes++
					return true, nil
				},
			}}
			ctx := context.Background()
			for attempt := range 2 {
				token, _, err := svc.GetRequestCredential(ctx, nil, account)
				var failure *UpstreamFailoverError
				require.Empty(t, token)
				require.ErrorAs(t, err, &failure)
				require.Equal(t, OpenAICredentialUnavailableClientMessage, failure.ClientMessage)
				require.True(t, failure.ShouldRetryNextAccount())
				require.False(t, failure.RetryableOnSameAccount)
				require.Equal(t, 1, writes, "after attempt %d", attempt+1)
				require.False(t, repo.account.IsSchedulable(), "closed on the first failure")
			}
			require.Equal(t, int32(1), executor.calls.Load())
			require.Equal(t, plan, repo.account.GetCredential("plan_type"))
			token, _, err := svc.GetRequestCredential(ctx, nil, healthy)
			require.NoError(t, err)
			require.NotEmpty(t, token)
			require.True(t, healthy.IsSchedulable())
		})
	}
}

func TestOpenAICredentialUnavailableStopsInactiveSetupToken(t *testing.T) {
	account := &Account{ID: 42, Platform: PlatformOpenAI, Type: AccountTypeSetupToken, Status: AccountStatusInactive, Schedulable: true}
	var attemptedID int64
	svc := &OpenAIGatewayService{accountRepo: openAICredentialDisableTestRepo{disable: func(a *Account) (bool, error) {
		attemptedID = a.ID
		return true, nil
	}}}
	_, _, err := svc.GetRequestCredential(context.Background(), nil, account)
	var failure *UpstreamFailoverError
	require.ErrorAs(t, err, &failure)
	require.Equal(t, OpenAICredentialUnavailableClientMessage, failure.ClientMessage)
	require.Equal(t, account.ID, attemptedID)
}

func TestOpenAIOAuthCredentialFailureSchedulerSkipsOnlyRejectedVersion(t *testing.T) {
	for _, advanced := range []bool{false, true} {
		t.Run(map[bool]string{false: "legacy", true: "advanced"}[advanced], func(t *testing.T) {
			resetOpenAIAdvancedSchedulerSettingCacheForTest()
			defer resetOpenAIAdvancedSchedulerSettingCacheForTest()
			account, _, _, provider := newOpenAIRecoveryFixture()
			account.Extra = astraHealthyTestExtra(nil)
			provider.refreshAPI.recordOpenAIRefreshFailure(account, &openai.RefreshTokenError{Permanent: true})
			healthy := snapshotOAuthRefreshAccount(account)
			healthy.ID++
			repo := schedulerTestOpenAIAccountRepo{accounts: []Account{*account, *healthy}}
			cfg := &config.Config{}
			cfg.Gateway.Scheduling.LoadBatchEnabled = true
			svc := &OpenAIGatewayService{
				accountRepo: repo, openAITokenProvider: provider, cfg: cfg,
				cache:              &schedulerTestGatewayCache{},
				concurrencyService: NewConcurrencyService(schedulerTestConcurrencyCache{}),
			}
			if advanced {
				settings := &openAIAdvancedSchedulerSettingRepoStub{values: map[string]string{openAIAdvancedSchedulerSettingKey: "true"}}
				svc.rateLimitService = &RateLimitService{settingService: NewSettingService(settings, cfg)}
			}
			require.Equal(t, advanced, svc.isOpenAIAdvancedSchedulerEnabled(context.Background()))
			require.True(t, svc.isOpenAIAccountRequestRuntimeBlocked(account, "gpt-6-astra", false))
			groupID := int64(10106)
			selection, _, err := svc.SelectAccountWithScheduler(context.Background(), &groupID, "", "", "gpt-6-astra", nil, OpenAIUpstreamTransportAny, false)
			require.NoError(t, err)
			require.Equal(t, healthy.ID, selection.Account.ID)
			if selection.ReleaseFunc != nil {
				selection.ReleaseFunc()
			}
			// With the other account excluded, a verified token can now take
			// a queued request in either scheduler. A later 401 removes it again.
			api := provider.refreshAPI
			bearer := "Bearer " + account.GetOpenAIAccessToken()
			api.verifyOpenAIAccessAfterTest(context.Background(), account, api.openAIRejectionForAccount(account), bearer, nil)
			selection, _, err = svc.SelectAccountWithScheduler(context.Background(), &groupID, "", "", "gpt-6-astra", map[int64]struct{}{healthy.ID: {}}, OpenAIUpstreamTransportAny, false)
			require.NoError(t, err)
			require.Equal(t, account.ID, selection.Account.ID)
			if selection.ReleaseFunc != nil {
				selection.ReleaseFunc()
			}
			api.rejectVerifiedOpenAIAccess(account, bearer)
			require.True(t, svc.isOpenAIAccountRequestRuntimeBlocked(account, "gpt-6-astra", false))
			reauthorized := snapshotOAuthRefreshAccount(account)
			reauthorized.Credentials["access_token"] = "reauthorized-access"
			reauthorized.Credentials["refresh_token"] = "reauthorized-refresh"
			require.False(t, svc.isOpenAIAccountRequestRuntimeBlocked(reauthorized, "gpt-6-astra", false))
			require.True(t, svc.isOpenAIAccountRequestRuntimeBlocked(account, "gpt-6-astra", false), "stale snapshots remain ineligible")
			repo.accounts[0] = *reauthorized
			selection, _, err = svc.SelectAccountWithScheduler(context.Background(), &groupID, "", "", "gpt-6-astra", map[int64]struct{}{healthy.ID: {}}, OpenAIUpstreamTransportAny, false)
			require.NoError(t, err)
			require.Equal(t, reauthorized.ID, selection.Account.ID)
			if selection.ReleaseFunc != nil {
				selection.ReleaseFunc()
			}
		})
	}
}

func TestOpenAIOAuthCredentialFailureForwardPreservesFailover(t *testing.T) {
	account, _, _, provider := newOpenAIRecoveryFixture()
	account.Extra = astraHealthyTestExtra(nil)
	provider.refreshAPI.recordOpenAIRefreshFailure(account, &openai.RefreshTokenError{Permanent: true})
	upstream := &httpUpstreamRecorder{}
	svc := newOpenAIRejectedFieldTestService(upstream)
	svc.openAITokenProvider = provider
	body := []byte(`{"model":"gpt-6-astra","stream":true,"input":"hello"}`)
	c := newOpenAIRejectedFieldTestContext(body)
	_, err := svc.Forward(context.Background(), c, account, body)
	var failure *UpstreamFailoverError
	require.ErrorAs(t, err, &failure)
	require.EqualValues(t, "openai_oauth_reauth_required", failure.Reason)
	require.True(t, failure.ShouldRetryNextAccount())
	require.False(t, c.Writer.Written())
	require.Empty(t, upstream.bodies, "credential failures happen before inference")
}
