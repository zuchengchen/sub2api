//go:build unit

package service

import (
	"context"
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/stretchr/testify/require"
)

func TestRustCodexAuxiliaryQuotaOwnership(t *testing.T) {
	ordinary := &Account{ID: 7, Platform: PlatformOpenAI, Type: AccountTypeOAuth}
	repo := &stubQuotaAccountRepo{accounts: map[int64]*Account{7: ordinary}}
	s := &OpenAIQuotaService{accountRepo: repo}
	active := WithCodexAuxiliaryAccount(t.Context(), ordinary)
	require.Equal(t, int64(7), CodexAuxiliaryAccountFromContext(active))
	require.Zero(t, CodexAuxiliaryAccountFromContext(openai.WithCodexAuthAccount(active, 8)))
	require.Zero(t, CodexAuxiliaryAccountFromContext(openai.WithCodexAuthAccount(t.Context(), 7)))
	_, _, readCtx, err := s.codexQuotaReadHeaders(active, 7, "token", "workspace", false)
	require.NoError(t, err)
	require.Equal(t, int64(7), CodexAuxiliaryAccountFromContext(readCtx))

	for name, mutate := range map[string]func(*Account){
		"siwc": func(a *Account) { a.Extra = map[string]any{OpenAISIWCEnabledKey: true} },
		"managed": func(a *Account) {
			a.AuthConnectionID = "conn"
			a.Extra = map[string]any{"openai_connection_kind": "bps"}
		},
		"api-key":  func(a *Account) { a.Type = AccountTypeAPIKey },
		"platform": func(a *Account) { a.Platform = PlatformAnthropic },
		"personal": func(a *Account) { a.Credentials = map[string]any{"access_token": "at-test"} },
		"excel":    func(a *Account) { a.Credentials = map[string]any{"client_id": openai.ExcelClientID} },
		"registration": func(a *Account) {
			a.Credentials = map[string]any{"oauth_client_registration": openai.KeyPouchClientRegistration}
		},
	} {
		t.Run(name, func(t *testing.T) {
			other := *ordinary
			mutate(&other)
			denied := WithCodexAuxiliaryAccount(active, &other)
			require.Zero(t, CodexAuxiliaryAccountFromContext(denied))
			// Check the account that acquired the token and the one reloaded
			// while preparing headers. Either can lose its eligibility.
			repo.accounts[7] = &other
			_, _, callCtx, err := s.codexQuotaReadHeaders(active, 7, "token", "workspace", false)
			require.NoError(t, err)
			require.Zero(t, CodexAuxiliaryAccountFromContext(callCtx))
			repo.accounts[7] = ordinary
			_, _, callCtx, err = s.codexQuotaReadHeaders(denied, 7, "token", "workspace", false)
			require.NoError(t, err)
			require.Zero(t, CodexAuxiliaryAccountFromContext(callCtx))
		})
	}
}

func TestRustCodexAuxiliaryRefreshUnknownDoesNotReplay(t *testing.T) {
	for _, expireAttempt := range []bool{false, true} {
		t.Run(fmt.Sprintf("timeout=%t", expireAttempt), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a := openAIRefreshTestAccount()
				repo := &tokenRefreshAccountRepo{snapshotReads: true, accountsByID: map[int64]*Account{a.ID: a}}
				svc := &TokenRefreshService{refreshAPI: NewOAuthRefreshAPI(repo, nil), accountRepo: repo,
					cfg: &config.TokenRefreshConfig{MaxRetries: 3}, refreshPolicy: DefaultBackgroundRefreshPolicy(),
					attemptTimeoutOverride: 10 * time.Millisecond}
				executor := &refreshAPIExecutorStub{needsRefresh: true, err: ErrCodexOAuthDeliveryUnknown}
				if expireAttempt {
					executor.onRefreshContext = func(ctx context.Context) { <-ctx.Done() }
				}
				err := svc.refreshWithRetry(context.Background(), a, executor, executor, time.Hour)
				require.ErrorIs(t, err, ErrCodexOAuthDeliveryUnknown)
				require.Equal(t, 1, executor.refreshCalls)
				require.Zero(t, repo.openAISuccessCASCalls)
				require.Equal(t, "old-refresh", repo.accountsByID[a.ID].GetOpenAIRefreshToken())
			})
		})
	}
}
