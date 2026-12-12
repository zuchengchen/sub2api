//go:build unit

package service

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestOpenAIReportsFreePlan(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
		want   bool
	}{
		{"quota", 429, `{"error":{"type":"usage_limit_reached","plan_type":"free"}}`, true},
		{"rate limit", 429, `{"error":{"code":"rate_limit_exceeded","plan_type":" Free "}}`, true},
		{"terminal event", 429, `{"type":"response.failed","response":{"status":"failed","error":{"type":"usage_limit_reached","plan_type":"free"}}}`, true},
		{"different workspace SKU", 429, `{"error":{"type":"usage_limit_reached","plan_type":"free_workspace"}}`, false},
		{"missing plan", 429, `{"error":{"type":"usage_limit_reached","message":"Free"}}`, false},
		{"unexpected error type", 429, `{"error":{"type":"server_error","plan_type":"free"}}`, false},
		{"unexpected status", 403, `{"error":{"type":"usage_limit_reached","plan_type":"free"}}`, false},
		{"ambiguous plan", 429, `{"error":{"type":"usage_limit_reached","plan_type":"pro","plan_type":"free"}}`, false},
		{"ambiguous status", 429, `{"error":{"type":"usage_limit_reached","status_code":503,"plan_type":"free"}}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, openAIReportsFreePlan(tc.status, []byte(tc.body)))
		})
	}
}

func TestOpenAIFreePlanRejectsActualHTTPAttempt(t *testing.T) {
	ctx := context.Background()
	original := &Account{ID: 126, Platform: PlatformOpenAI, Type: AccountTypeOAuth,
		Credentials: map[string]any{"plan_type": "plus", "access_token": "original"}}
	attempt := snapshotOAuthRefreshAccount(original)
	attempt.Credentials["access_token"] = "rotated"
	request := httptest.NewRequest(http.MethodPost, "https://chatgpt.com/backend-api/codex/responses", nil)
	request.Header.Set("Authorization", "Bearer rotated")
	body := []byte(`{"error":{"type":"rate_limit_exceeded","plan_type":"free"}}`)

	repo := &openAI429SnapshotRepo{}
	svc := &OpenAIGatewayService{accountRepo: repo}
	response := &http.Response{StatusCode: http.StatusTooManyRequests, Request: request}
	markOpenAIUpstreamAttempt(response, request, attempt, true, "gpt-5")
	require.True(t, svc.handleOpenAIHTTPAccountUpstreamError(ctx, original, response, body))
	require.Same(t, attempt, repo.freePlanAttempt)
	require.False(t, svc.shouldRetryOpenAIOAuth429OnSameAccountWithResponse(original, response.StatusCode, false, nil, body))

	repo.freePlanAttempt = nil
	response.Request = httptest.NewRequest(http.MethodPost, "https://chatgpt.com/redirected", nil)
	markOpenAIUpstreamAttempt(response, request, attempt, true, "gpt-5")
	require.True(t, svc.handleOpenAIHTTPAccountUpstreamError(ctx, original, response, body))
	require.Nil(t, repo.freePlanAttempt)
}

func TestOpenAIFreePlanSkipsInferenceCredential(t *testing.T) {
	for _, accountType := range []string{AccountTypeOAuth, AccountTypeSetupToken} {
		t.Run(accountType, func(t *testing.T) {
			account := &Account{Platform: PlatformOpenAI, Type: accountType, Status: StatusActive, Schedulable: true,
				Credentials: map[string]any{"plan_type": "Free", "access_token": "unused"}}
			require.False(t, account.IsSchedulable())
			svc := &OpenAIGatewayService{}
			token, _, err := svc.GetRequestCredential(context.Background(), nil, account)
			require.Empty(t, token)
			var failover *UpstreamFailoverError
			require.ErrorAs(t, err, &failover)
			require.True(t, failover.ShouldRetryNextAccount())
			require.False(t, failover.RetryableOnSameAccount)
		})
	}
}
