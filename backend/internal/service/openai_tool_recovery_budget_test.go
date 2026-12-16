//go:build unit

package service

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

type toolBudgetFixture struct {
	c        *gin.Context
	account  *Account
	upstream *httpUpstreamRecorder
	budget   *OpenAIRecoveryBudget
	endpoint string
	send     func() (*OpenAIForwardResult, error)
}

func newToolBudgetFixture(t *testing.T, route string) *toolBudgetFixture {
	t.Helper()
	upstream := &httpUpstreamRecorder{}
	svc := newOpenAIImagesTestService(upstream)
	f := &toolBudgetFixture{account: newOpenAIImagesAPIKeyAccount(), upstream: upstream, budget: &OpenAIRecoveryBudget{}}
	ctx := f.budget.Bind(context.WithValue(t.Context(), ctxkey.RequestID, "test-tool-turn"))
	if route == "images" {
		body := []byte(`{"model":"gpt-image-2.5","prompt":"draw a cat"}`)
		f.c, _ = newOpenAIImagesTestContext(t, body)
		f.c.Request = f.c.Request.WithContext(ctx)
		parsed, err := svc.ParseOpenAIImagesRequest(f.c, body)
		require.NoError(t, err)
		f.endpoint = "https://api.openai.com/v1/images/generations"
		f.send = func() (*OpenAIForwardResult, error) {
			return svc.ForwardImages(ctx, f.c, f.account, body, parsed, "")
		}
		return f
	}
	body := []byte(`{"id":"search-session","model":"gpt-5.6-sol","commands":{"search_query":[{"q":"news"}]}}`)
	f.c, _ = gin.CreateTestContext(httptest.NewRecorder())
	f.c.Request = httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/alpha/search", bytes.NewReader(body))
	delete(f.account.Credentials, "base_url")
	f.endpoint = openAIPlatformAlphaSearchURL
	if route == "pat" {
		f.account.Type = AccountTypeOAuth
		f.account.Concurrency = 1
		f.account.Credentials = map[string]any{"access_token": "at-test-token", "auth_mode": OpenAIAuthModePersonalAccessToken, "chatgpt_account_id": "chatgpt-account"}
		f.endpoint = chatgptCodexURL
	}
	f.send = func() (*OpenAIForwardResult, error) {
		return svc.ForwardAlphaSearch(ctx, f.c, f.account, body)
	}
	return f
}

func (f *toolBudgetFixture) reject(t *testing.T, status int, after, body string) *UpstreamFailoverError {
	t.Helper()
	headers := http.Header{"Content-Type": {"application/json"}, "X-Request-Id": {"test-tool-request"}}
	if after != "" {
		headers.Set("Retry-After", after)
	}
	f.upstream.resp = &http.Response{StatusCode: status, Header: headers, Body: io.NopCloser(strings.NewReader(body))}
	result, err := f.send()
	require.Nil(t, result)
	var failure *UpstreamFailoverError
	require.ErrorAs(t, err, &failure)
	require.Equal(t, status, failure.StatusCode)
	require.False(t, f.c.Writer.Written())
	require.Equal(t, f.endpoint, f.upstream.lastReq.URL.String())
	require.Equal(t, len(f.upstream.requests), OpenAIRecoveryAttempt(f.c.Request.Context()))
	return failure
}

func TestOpenAIToolFailoverRecoveryBudget(t *testing.T) {
	const overload = `{"error":{"code":"server_is_overloaded","message":"retry later"}}`
	for _, route := range []string{"images", "search", "pat"} {
		t.Run(route+"/429_long", func(t *testing.T) {
			f := newToolBudgetFixture(t, route)
			f.account.Credentials["pool_mode"] = true
			failure := f.reject(t, 429, "90", `{"error":{"message":"rate limited"}}`)
			require.Equal(t, 90*time.Second, failure.UpstreamRetryAfter)
			require.Equal(t, "90", failure.ResponseHeaders.Get("Retry-After"))
			require.False(t, failure.RequestScopedTransient)
			require.False(t, f.budget.ReserveRetry(f.c.Request.Context(), failure, failure.UpstreamRetryAfter))
			require.False(t, f.budget.ReserveRetry(f.c.Request.Context(), failure, 0))
			require.Len(t, f.upstream.requests, 1)
			require.Equal(t, 1, OpenAIAttemptEvents(f.c))
			require.False(t, OpenAIAttemptOverloaded(f.c, 0, f.account.ID))
		})
		if route != "pat" {
			t.Run(route+"/pool_policy", func(t *testing.T) {
				f := newToolBudgetFixture(t, route)
				f.account.Credentials["pool_mode"] = true
				f.account.Credentials["pool_mode_retry_status_codes"] = []any{503}
				failure := f.reject(t, 503, "1", overload)
				require.True(t, failure.RetryableOnSameAccount)
				require.True(t, f.budget.ReserveRetry(f.c.Request.Context(), failure, time.Second))
				failure = f.reject(t, 429, "", `{"error":{"message":"rate limited"}}`)
				require.Nil(t, failure.ResponseHeaders)
				require.False(t, failure.RetryableOnSameAccount)
				require.False(t, OpenAIAttemptOverloaded(f.c, 1, f.account.ID), "an earlier overload must not carry over")
				require.Len(t, f.upstream.requests, 2)
			})
		}
		t.Run(route+"/overload", func(t *testing.T) {
			f := newToolBudgetFixture(t, route)
			for attempt := 1; attempt <= 3; attempt++ {
				failure := f.reject(t, 503, "2", overload)
				require.False(t, failure.RecoveryDenied)
				require.True(t, failure.IsOpenAICapacityShed())
				require.True(t, failure.RequestScopedTransient)
				require.False(t, failure.RetryableOnSameAccount, "a tool without same-account retry permission must not gain it")
				require.False(t, failure.ShouldReportAccountScheduleFailure())
				require.Equal(t, 2*time.Second, failure.UpstreamRetryAfter)
				require.Equal(t, 503, failure.ClientStatusCode)
				require.Equal(t, "test-tool-request", failure.ResponseHeaders.Get("X-Request-Id"))
				require.Len(t, f.upstream.requests, attempt)
				require.Equal(t, attempt, OpenAIAttemptEvents(f.c))
				require.True(t, OpenAIAttemptOverloaded(f.c, attempt-1, f.account.ID))
				event := f.c.MustGet(OpsUpstreamErrorsKey).([]*OpsUpstreamErrorEvent)[attempt-1]
				require.Equal(t, "test-tool-request", event.UpstreamRequestID)
				require.Equal(t, 503, event.UpstreamStatusCode)
				require.NotNil(t, event.Billing)
				require.Equal(t, "skip_estimate", event.Billing.Decision)
				require.Equal(t, "not_submitted", event.Billing.Outcome)
				require.Empty(t, event.Billing.UsageRequestIDSHA256)
				require.Equal(t, attempt, event.Billing.Attempt)
				require.Equal(t, attempt < 3, f.budget.ReserveRetry(f.c.Request.Context(), failure, 2*time.Second))
				f.account.ID++
			}
			// Bypass the handler guard to exercise the final transport check.
			blocked := f.reject(t, 503, "2", overload)
			require.True(t, blocked.RecoveryDenied)
			require.False(t, blocked.ShouldRetryNextAccount())
			require.False(t, blocked.ShouldReportAccountScheduleFailure())
			require.Len(t, f.upstream.requests, 3)
			require.Equal(t, 3, OpenAIAttemptEvents(f.c))
		})
		t.Run(route+"/credential", func(t *testing.T) {
			f := newToolBudgetFixture(t, route)
			failure := f.reject(t, 403, "", `{"error":{"code":"account_disabled","message":"disabled"}}`)
			require.Equal(t, OpenAIUpstreamAccessStateReason, failure.Reason)
			require.True(t, failure.IsCredentialFailure())
			require.True(t, failure.ShouldReportAccountScheduleFailure())
			require.False(t, failure.RetryableOnSameAccount)
			require.False(t, OpenAIAttemptOverloaded(f.c, 0, f.account.ID))
		})
		t.Run(route+"/hard_quota", func(t *testing.T) {
			f := newToolBudgetFixture(t, route)
			f.account.Credentials["pool_mode"] = true
			failure := f.reject(t, 429, "120", `{"error":{"type":"usage_limit_reached","message":"usage limit reached","resets_in_seconds":120}}`)
			require.Equal(t, OpenAIQuotaExhaustedReason, failure.Reason)
			require.Equal(t, f.account.ID, failure.QuotaAccountID)
			require.Equal(t, GatewayFailureScopeAccount, failure.Scope)
			require.True(t, failure.QuotaResetAt.After(time.Now()))
			require.False(t, failure.RetryableOnSameAccount)
			require.False(t, failure.RequestScopedTransient)
			require.False(t, OpenAIAttemptOverloaded(f.c, 0, f.account.ID))
		})
		t.Run(route+"/ordinary_503", func(t *testing.T) {
			f := newToolBudgetFixture(t, route)
			failure := f.reject(t, 503, "", `{"error":{"message":"service unavailable"},"input":"server is overloaded"}`)
			require.False(t, failure.IsOpenAICapacityShed())
			require.True(t, failure.ShouldReportAccountScheduleFailure())
			require.False(t, OpenAIAttemptOverloaded(f.c, 0, f.account.ID))
		})
		t.Run(route+"/already_executed", func(t *testing.T) {
			for _, evidence := range []string{`"usage":{"input_tokens":5,"output_tokens":0}`, `"tool_usage":{"web_search":{"calls":1}}`} {
				f := newToolBudgetFixture(t, route)
				failure := f.reject(t, 503, "", `{"error":{"code":"server_is_overloaded"},`+evidence+`}`)
				require.False(t, failure.ShouldRetryNextAccount())
				require.False(t, failure.RetryableOnSameAccount)
				require.Len(t, f.upstream.requests, 1)
			}
		})
	}
}

func TestOpenAIAlphaSearchOverloadKeepsSearchResultsTerminal(t *testing.T) {
	f := newToolBudgetFixture(t, "search")
	failure := f.reject(t, 503, "", `{"error":{"code":"server_is_overloaded","message":"sensitive query"},"output":"search answer"}`)
	require.False(t, failure.ShouldRetryNextAccount())
	event := f.c.MustGet(OpsUpstreamErrorsKey).([]*OpsUpstreamErrorEvent)[0]
	require.Equal(t, http.StatusText(503), event.Message)
	require.Empty(t, event.Detail)
	require.NotNil(t, event.Billing)
	require.True(t, event.Billing.EffectiveOutput)
	require.True(t, event.Billing.ReviewRequired)
	require.Equal(t, "not_submitted", event.Billing.Outcome)
	require.Empty(t, event.Billing.UsageRequestIDSHA256)
}

func TestOpenAIImagesOverloadKeepsExistingOutputProtection(t *testing.T) {
	f := newToolBudgetFixture(t, "images")
	f.account.Credentials["pool_mode"] = true
	f.account.Credentials["pool_mode_retry_status_codes"] = []any{503}
	failure := f.reject(t, 503, "", `{"error":{"code":"server_is_overloaded"},"data":[{"b64_json":"aGVsbG8="}]}`)
	require.False(t, failure.ShouldRetryNextAccount())
	require.False(t, failure.RetryableOnSameAccount)
	require.Len(t, f.upstream.requests, 1)

	f = newToolBudgetFixture(t, "images")
	f.upstream.resp = openAIImagesJSONResponse()
	result, err := f.send()
	require.NoError(t, err)
	require.Equal(t, 1, result.ImageCount)
	require.Equal(t, "gpt-image-2.5", result.Model)
	require.Equal(t, "gpt-image-2.5-sunburst", result.UpstreamModel)
	require.Equal(t, result.UpstreamModel, gjson.GetBytes(f.upstream.lastBody, "model").Str)
	require.Len(t, f.upstream.requests, 1)
	require.Equal(t, 1, OpenAIRecoveryAttempt(f.c.Request.Context()))
	require.Zero(t, OpenAIAttemptEvents(f.c))
}
