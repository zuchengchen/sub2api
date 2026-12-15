//go:build unit

package service

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestOpenAISameAccountRetryRequiresOriginalOwnerAndFreshAdmission(t *testing.T) {
	ctx := t.Context()
	a := &Account{ID: 1, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Status: StatusActive, Schedulable: true,
		Credentials: map[string]any{"api_key": "synthetic-a"}}
	b := *a
	b.ID = 2
	f := &UpstreamFailoverError{StatusCode: 503, RetryableOnSameAccount: true}
	retry := NewOpenAISameAccountRetry(a, f)
	retryCtx := retry.SelectionContext(ctx)
	require.True(t, openAISchedulingPlatformMatchesAccount(ctx, &b, PlatformOpenAI))
	require.False(t, openAISchedulingPlatformMatchesAccount(retryCtx, &b, PlatformOpenAI))
	require.True(t, openAISchedulingPlatformMatchesAccount(retryCtx, a, PlatformOpenAI))
	// The original request remains eligible for a separately authorized switch.
	require.True(t, openAISchedulingPlatformMatchesAccount(ctx, &b, PlatformOpenAI))
	require.Same(t, f, retry.RejectSelection(nil, ErrNoAvailableAccounts))
	require.Same(t, f, retry.RejectSelection(nil, nil))

	releases := 0
	selection := &AccountSelectionResult{Account: &b, Acquired: true, ReleaseFunc: func() { releases++ }}
	require.Same(t, f, retry.RejectSelection(selection, nil))
	require.Equal(t, 1, releases)
	b.ID = a.ID
	b.Credentials = map[string]any{"api_key": "synthetic-other-owner"}
	require.Same(t, f, retry.RejectSelection(selection, nil))
	require.Equal(t, 2, releases)

	selection.Account = a
	selection.TryAcquireAlternative = func(context.Context) *AccountSelectionResult { return nil }
	require.Nil(t, retry.RejectSelection(selection, nil))
	require.Nil(t, selection.TryAcquireAlternative)
	require.Equal(t, 2, releases, "accepted owner keeps the slot for normal admission")
	require.Nil(t, retry.RejectAfterAdmission(a, selection.ReleaseFunc))
	require.Equal(t, 2, releases)
	require.Same(t, f, retry.RejectAfterAdmission(&b, selection.ReleaseFunc))
	require.Equal(t, 3, releases, "a changed snapshot releases only the final slot")
}

func TestOpenAISameAccountRetrySurvivesRefreshButNotReauthorization(t *testing.T) {
	a := &Account{ID: 1, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Credentials: map[string]any{
		"chatgpt_account_id": "workspace", "chatgpt_user_id": "synthetic-user", "access_token": "synthetic-before",
	}}
	f := &UpstreamFailoverError{StatusCode: 429, RetryableOnSameAccount: true}
	retry := NewOpenAISameAccountRetry(a, f)
	a.Credentials["access_token"] = "synthetic-after"
	require.Nil(t, retry.RejectSelection(&AccountSelectionResult{Account: a}, nil))
	a.Credentials["chatgpt_user_id"] = "synthetic-new-user"
	require.Same(t, f, retry.RejectSelection(&AccountSelectionResult{Account: a}, nil))

	a.Type = AccountTypeSetupToken
	retry = NewOpenAISameAccountRetry(a, f)
	require.Nil(t, retry.RejectSelection(&AccountSelectionResult{Account: a}, nil))
	a.Credentials["access_token"] = "synthetic-rotated"
	require.Same(t, f, retry.RejectSelection(&AccountSelectionResult{Account: a}, nil))
}
