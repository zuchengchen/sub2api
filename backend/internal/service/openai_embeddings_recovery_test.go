package service

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestForwardEmbeddingsRecoveryClassification(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, tc := range []struct {
		name            string
		status          int
		body            string
		capacity, quota bool
	}{
		{"temporary 429", http.StatusTooManyRequests, `{"error":{"message":"rate limited"}}`, false, false},
		{"overload", http.StatusServiceUnavailable, `{"error":{"code":"server_is_overloaded","message":"Our servers are currently overloaded."}}`, true, false},
		{"account quota", http.StatusTooManyRequests, `{"error":{"code":"usage_limit_reached","resets_in_seconds":600}}`, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var budget OpenAIRecoveryBudget
			ctx := budget.Bind(t.Context())
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			body := `{"model":"text-embedding-3-small","input":"synthetic"}`
			c.Request = httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/embeddings", strings.NewReader(body))
			upstream := &httpUpstreamRecorder{resp: &http.Response{
				StatusCode: tc.status,
				Header:     http.Header{"Retry-After": {"60"}},
				Body:       io.NopCloser(strings.NewReader(tc.body)),
			}}
			gateway := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream}
			account := &Account{ID: 44, Platform: PlatformOpenAI, Type: AccountTypeAPIKey,
				Credentials: map[string]any{"api_key": "synthetic"}}
			result, err := gateway.ForwardEmbeddings(ctx, c, account, []byte(body), "")
			require.Nil(t, result)
			var f *UpstreamFailoverError
			require.ErrorAs(t, err, &f)
			require.Equal(t, tc.status, f.StatusCode)
			require.Equal(t, tc.capacity, f.IsOpenAICapacityShed())
			require.Equal(t, tc.quota, f.Reason == OpenAIQuotaExhaustedReason)
			require.Equal(t, "60", f.ResponseHeaders.Get("Retry-After"))
			require.False(t, c.Writer.Written())
			require.Equal(t, 1, OpenAIRecoveryAttempt(ctx))
			if tc.quota {
				require.Equal(t, account.ID, f.QuotaAccountID)
				require.True(t, f.QuotaResetAt.After(time.Now().Add(5*time.Minute)))
				require.Zero(t, f.UpstreamRetryAfter)
				require.True(t, budget.ReserveRetry(ctx, f, 0))
			} else {
				require.Equal(t, time.Minute, f.UpstreamRetryAfter)
				require.False(t, budget.ReserveRetry(ctx, f, 0))
				require.False(t, budget.ReserveRetry(ctx, f, f.UpstreamRetryAfter))
			}
			if tc.capacity {
				require.False(t, f.ShouldReportAccountScheduleFailure())
			}
		})
	}
}

func TestForwardEmbeddingsRecoveryDeniedBeforeSend(t *testing.T) {
	gin.SetMode(gin.TestMode)
	var budget OpenAIRecoveryBudget
	ctx := budget.Bind(t.Context())
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	body := `{"model":"text-embedding-3-small","input":"synthetic"}`
	c.Request = httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/embeddings", strings.NewReader(body))
	upstream := &httpUpstreamRecorder{}
	gateway := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream}
	account := &Account{ID: 44, Platform: PlatformOpenAI, Type: AccountTypeAPIKey,
		Credentials: map[string]any{"api_key": "synthetic"}}
	// An already admitted switch reaches the send point after its deadline.
	failure := &UpstreamFailoverError{StatusCode: http.StatusTooManyRequests}
	require.True(t, budget.reserveAt(ctx, failure, 0, time.Now().Add(-openAIRecoveryWindow)))
	result, err := gateway.ForwardEmbeddings(ctx, c, account, []byte(body), "")
	require.Nil(t, result)
	var denied *UpstreamFailoverError
	require.ErrorAs(t, err, &denied)
	require.True(t, denied.RecoveryDenied)
	require.Equal(t, failure.StatusCode, denied.StatusCode)
	require.False(t, denied.ShouldRetryNextAccount())
	require.False(t, denied.ShouldReportAccountScheduleFailure())
	require.False(t, c.Writer.Written())
	require.Empty(t, upstream.requests)
	require.Zero(t, OpenAIRecoveryAttempt(ctx))
}
