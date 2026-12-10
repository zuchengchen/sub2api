//go:build unit

package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/stretchr/testify/require"
)

func TestOpenAIInferenceCredentialFailureCapturesRefreshAttempt(t *testing.T) {
	selected, repo, executor, provider := newOpenAIRecoveryFixture()
	selected.Credentials["access_token"] = codexTestJWTExpiry(time.Now().Add(-time.Minute).Unix())
	current := snapshotOAuthRefreshAccount(selected)
	current.Credentials["refresh_token"] = "replacement-before-request"
	proxy := int64(17)
	current.ProxyID = &proxy
	repo.account = current
	denial := &openai.RefreshTokenError{Permanent: true}
	executor.refresh = func(_ context.Context, attempted *Account) (map[string]any, error) {
		require.Equal(t, current.Credentials, attempted.Credentials)
		require.Equal(t, current.ProxyID, attempted.ProxyID)
		return nil, denial
	}
	for range 2 {
		token, err := provider.getAccessToken(context.Background(), selected, true)
		require.Empty(t, token)
		require.ErrorIs(t, err, denial)
		var failure *openAICredentialFailureAccountError
		require.ErrorAs(t, err, &failure)
		require.Equal(t, current.Credentials, failure.account.Credentials)
		require.Equal(t, current.ProxyID, failure.account.ProxyID)
	}
	require.EqualValues(t, 1, executor.calls.Load())
	_, err := provider.GetAccessToken(context.Background(), selected)
	require.Same(t, denial, err)
}

func TestOpenAIInferenceCredentialFailureDiscardsReplacedAttempt(t *testing.T) {
	for _, field := range []string{"proxy", "credential version", "refresh token"} {
		t.Run(field, func(t *testing.T) {
			selected, repo, executor, provider := newOpenAIRecoveryFixture()
			selected.Credentials["access_token"] = codexTestJWTExpiry(time.Now().Add(-time.Minute).Unix())
			denial := &openai.RefreshTokenError{Permanent: true}
			provider.refreshAPI.recordOpenAIRefreshFailure(selected, denial)
			current := snapshotOAuthRefreshAccount(selected)
			switch field {
			case "proxy":
				proxy := int64(41)
				current.ProxyID = &proxy
			case "credential version":
				current.Credentials["_token_version"] = int64(2)
			case "refresh token":
				current.Credentials["refresh_token"] = "reauthorized"
			}
			repo.account = current
			gateway := &OpenAIGatewayService{openAITokenProvider: provider}
			require.True(t, gateway.isOpenAIAccountRequestRuntimeBlocked(selected, "gpt-6-astra", false))
			require.False(t, gateway.isOpenAIAccountRequestRuntimeBlocked(current, "gpt-6-astra", false))
			if field != "refresh token" {
				_, err := provider.GetAccessToken(context.Background(), selected)
				require.Same(t, denial, err, "diagnostic callers keep the refresh-token rejection")
			}
			token, err := provider.getAccessToken(context.Background(), selected, true)
			require.NoError(t, err)
			require.Equal(t, "repaired-access", token)
			require.EqualValues(t, 1, executor.calls.Load())
		})
	}
}

func TestOpenAIInferenceCredentialFailureCapturesDisabledReread(t *testing.T) {
	selected, repo, _, provider := newOpenAIRecoveryFixture()
	provider.refreshAPI.recordOpenAIRefreshFailure(selected, &openai.RefreshTokenError{Permanent: true})
	current := snapshotOAuthRefreshAccount(selected)
	current.Status = AccountStatusInactive
	current.Credentials["_token_version"] = int64(4)
	repo.account = current
	_, err := provider.getAccessToken(context.Background(), selected, true)
	require.ErrorIs(t, err, errOpenAIInferenceAccountDisabled)
	var failure *openAICredentialFailureAccountError
	require.ErrorAs(t, err, &failure)
	require.Equal(t, current.Credentials, failure.account.Credentials)
	require.Equal(t, AccountStatusInactive, failure.account.Status)

	current.Credentials["chatgpt_user_id"] = "other-owner"
	_, err = provider.getAccessToken(context.Background(), selected, true)
	require.Error(t, err)
	require.False(t, errors.As(err, &failure))
}

func TestOpenAIInferenceCredentialFailureCapturesRejectedBearerAfterRefresh(t *testing.T) {
	ctx := context.Background()
	account, repo, executor, provider := newOpenAIRecoveryFixture()
	// The caller knew the previous credential, and only saw the bearer of
	// the rejected replay after rotation.
	previous := snapshotOAuthRefreshAccount(account)
	previous.Credentials["access_token"] = "previous-access"
	previous.Credentials["refresh_token"] = "previous-refresh"
	provider.RecordUnauthorizedAfterRefresh(ctx, previous, account.GetOpenAIAccessToken())
	gateway := &OpenAIGatewayService{openAITokenProvider: provider}
	require.True(t, gateway.isOpenAIAccountRequestRuntimeBlocked(account, "gpt-6-astra", false))

	token, err := provider.getAccessToken(ctx, account, true)
	require.Empty(t, token)
	var denial *openai.RefreshTokenError
	require.ErrorAs(t, err, &denial)
	var failure *openAICredentialFailureAccountError
	require.ErrorAs(t, err, &failure)
	require.Equal(t, account.Credentials, failure.account.Credentials)
	result, err := provider.refreshAPI.refreshIfNeeded(withOAuthRefreshRequestPath(ctx), account, executor, 0, true)
	require.ErrorIs(t, err, denial)
	require.Equal(t, account.Credentials, result.Account.Credentials)
	require.Zero(t, executor.calls.Load())

	current := snapshotOAuthRefreshAccount(account)
	current.Credentials["refresh_token"] = "reauthorized-refresh"
	repo.account = current
	require.False(t, gateway.isOpenAIAccountRequestRuntimeBlocked(current, "gpt-6-astra", false))
	token, err = provider.getAccessToken(ctx, current, true)
	require.NoError(t, err)
	require.Equal(t, current.GetOpenAIAccessToken(), token)
}

func TestOpenAIInferenceCredentialFailureMatchesRestoredRow(t *testing.T) {
	ctx := context.Background()
	account, repo, _, provider := newOpenAIRecoveryFixture()
	stored := snapshotOAuthRefreshAccount(account)
	stored.Status = StatusError
	stored.ErrorMessage = nonRetryableTokenRefreshMessage(&openai.RefreshTokenError{Permanent: true})
	provider.refreshAPI = NewOAuthRefreshAPI(&openAIAccessProbeStartupRepo{AccountRepository: repo, accounts: []Account{*stored}}, nil)
	provider.refreshAPI.restoreOpenAIAccessProbes(ctx)
	gateway := &OpenAIGatewayService{openAITokenProvider: provider}
	require.True(t, gateway.isOpenAIAccountRequestRuntimeBlocked(account, "gpt-6-astra", false))
	token, err := provider.getAccessToken(ctx, account, true)
	require.Empty(t, token)
	var failure *openAICredentialFailureAccountError
	require.ErrorAs(t, err, &failure)
	require.Equal(t, stored.Credentials, failure.account.Credentials)

	proxy := int64(11)
	repo.account.ProxyID = &proxy
	require.False(t, gateway.isOpenAIAccountRequestRuntimeBlocked(repo.account, "gpt-6-astra", false))
	token, err = provider.getAccessToken(ctx, account, true)
	require.NoError(t, err)
	require.Equal(t, account.GetOpenAIAccessToken(), token)
}
