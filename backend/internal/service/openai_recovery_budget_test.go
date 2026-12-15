//go:build unit

package service

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestOpenAIRecoveryRetryAcrossAccountsAndTurns(t *testing.T) {
	var b OpenAIRecoveryBudget
	now := time.Now()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	bound := b.Bind(ctx)
	ctx = context.WithoutCancel(bound)
	f := &UpstreamFailoverError{StatusCode: http.StatusTooManyRequests, RetryableOnSameAccount: true}
	require.NoError(t, beginOpenAIRecoverySend(bound))
	require.True(t, b.reserveAt(bound, f, 2*time.Second, now))
	require.NoError(t, beginOpenAIRecoverySend(ctx))
	// A concurrent success can clear the shared account cooldown. Neither
	// that nor switching accounts buys another window for this request.
	second := *f
	second.SameAccountRetryDeadline = now.Add(time.Hour)
	require.False(t, b.reserveAt(bound, &second, time.Second, now.Add(29*time.Second)))
	require.Equal(t, now.Add(30*time.Second), b.deadline)
	require.Same(t, &second, b.denied(ctx, now.Add(30*time.Second)))
	require.True(t, b.reserveAt(bound, &second, time.Second, now.Add(29*time.Second-time.Nanosecond)))
	require.NoError(t, beginOpenAIRecoverySend(ctx))
	require.Error(t, beginOpenAIRecoverySend(ctx))
	require.False(t, b.Denied(ctx).ShouldRetryNextAccount())
	require.False(t, b.ReserveRetry(bound, f, 0))
	b.NewTurn()
	require.NoError(t, beginOpenAIRecoverySend(ctx))
	require.True(t, b.ReserveRetry(bound, f, 0))
	cancel()
	require.Error(t, beginOpenAIRecoverySend(ctx))
	require.False(t, allowOpenAIRecoveryWait(ctx, 0))
}

func TestOpenAIRecoveryWaitAndFairnessBoundaries(t *testing.T) {
	var b OpenAIRecoveryBudget
	now := time.Now()
	ctx := b.Bind(t.Context())
	f := &UpstreamFailoverError{StatusCode: http.StatusTooManyRequests, UpstreamRetryAfter: time.Second}
	require.Equal(t, 2*time.Second, b.QueueAllowance(now))
	b.ChargeQueue(1200 * time.Millisecond)
	require.Equal(t, 800*time.Millisecond, b.QueueAllowance(now))
	b.ChargeQueue(800 * time.Millisecond)
	require.Zero(t, b.QueueAllowance(now))
	require.False(t, b.reserveAt(ctx, f, time.Second-time.Nanosecond, now))
	require.False(t, b.reserveAt(ctx, f, 6*time.Second+1, now))
	require.True(t, b.reserveAt(ctx, f, 5*time.Second, now))
	require.True(t, allowOpenAIRecoveryWait(ctx, time.Second))
	require.False(t, allowOpenAIRecoveryWait(ctx, 1))
	require.False(t, b.reserveAt(ctx, f, time.Second, now))
	b.NewTurn()
	require.True(t, b.reserveAt(ctx, f, 8*time.Second, now))
	require.Zero(t, b.QueueAllowance(now))
	b.NewTurn()
	f.Reason = OpenAIQuotaExhaustedReason
	require.True(t, b.reserveAt(ctx, f, 0, now))
	require.Nil(t, b.failure)
}

func TestOpenAIRecoveryRetryHintCannotWrap(t *testing.T) {
	for _, name := range []string{"Retry-After", "Retry-After-Ms"} {
		headers := http.Header{name: {"1e20"}}
		delay, ok := parseUpstreamRetryAfterDelay(headers, nil)
		require.True(t, ok)
		require.Greater(t, delay, 8*time.Second)
		b := &OpenAIRecoveryBudget{}
		require.False(t, b.ReserveRetry(t.Context(), &UpstreamFailoverError{StatusCode: 429, UpstreamRetryAfter: delay}, delay))
		headers.Set(name, "0.0000000001")
		delay, ok = parseUpstreamRetryAfterDelay(headers, nil)
		require.True(t, ok)
		require.Equal(t, time.Nanosecond, delay)
	}
}

func TestOpenAIRecoveryAuthResendAndPrewarm(t *testing.T) {
	require.True(t, openAIWSNonGeneratingPrewarm([]byte(`{"generate":false,"input":[]}`)))
	for _, frame := range []string{
		`{"generate":true,"input":"billable","request_kind":"prewarm"}`,
		`{"generate":"false","input":[]}`,
		`{"generate":false,"generate":true,"input":[]}`,
		`{"generate":false,"input":[{"type":"function_call_output"}]}`,
		`{"generate":false,"input":[],"previous_response_id":"resp_synthetic"}`,
		`{"client_metadata":{"request_kind":"prewarm"},"input":[]}`,
	} {
		require.False(t, openAIWSNonGeneratingPrewarm([]byte(frame)), frame)
	}
	original, cancel := context.WithCancel(t.Context())
	defer cancel()
	b := &OpenAIRecoveryBudget{}
	ctx := context.WithoutCancel(b.Bind(original))
	f := &UpstreamFailoverError{StatusCode: 429}
	require.NoError(t, beginOpenAIRecoverySend(ctx))
	for range 2 {
		require.True(t, b.ReserveRetry(ctx, f, 0))
		require.NoError(t, beginOpenAIRecoverySend(ctx))
	}
	require.NoError(t, checkOpenAIAuthResend(ctx))
	require.Equal(t, 3, OpenAIRecoveryAttempt(ctx))
	b.deadline = time.Now()
	var denial *UpstreamFailoverError
	require.ErrorAs(t, checkOpenAIAuthResend(ctx), &denial)
	require.True(t, denial.RecoveryDenied)
	require.False(t, denial.ShouldRetryNextAccount())
	cancel()
	require.ErrorIs(t, checkOpenAIAuthResend(ctx), context.Canceled)
}

func TestOpenAIRecoveryRetryHintSources(t *testing.T) {
	for _, raw := range []string{
		`{"error":{"headers":{"Retry-After":"315"}}}`,
		`{"error":{"retry_after_ms":315000}}`,
		`{"response":{"error":{"headers":{"RETRY_AFTER_ms":315000,"retry-after":"2"}}}}`,
		`{"response":{"error":{"retry_after":315}}}`,
	} {
		delay, ok := parseUpstreamRetryAfterDelay(http.Header{"retry-after-ms": {"1"}}, []byte(raw))
		require.True(t, ok)
		require.Equal(t, 315*time.Second, delay)
	}
	delay, ok := parseUpstreamRetryAfterDelay(http.Header{"retry-after-ms": {"1", "315000"}}, nil)
	require.True(t, ok)
	require.Equal(t, 315*time.Second, delay)
	_, ok = parseUpstreamRetryAfterDelay(nil, []byte(`{"retry_after":120,"response":{"metadata":{"headers":{"retry-after":300}}},"error":{"message":"retry-after: 315","retry_after":true,"headers":{"retry-after":["10"]}}}`))
	require.False(t, ok)
}

func TestOpenAIRecoveryAPIKey429RequiresExplicitQuotaAndReset(t *testing.T) {
	key := &Account{ID: 42, Platform: PlatformOpenAI, Type: AccountTypeAPIKey}
	s := &OpenAIGatewayService{}
	quota := `{"error":{"type":"usage_limit_reached","message":"The usage limit has been reached"}}`
	headers := http.Header{"Retry-After": {"600"}}
	now := time.Now()
	f := s.newOpenAIAccountFailoverError(key, http.StatusTooManyRequests, headers, []byte(quota), "", false, true)
	require.Equal(t, OpenAIQuotaExhaustedReason, f.Reason)
	require.Equal(t, key.ID, f.QuotaAccountID)
	require.WithinDuration(t, now.Add(600*time.Second), f.QuotaResetAt, 2*time.Second)
	require.False(t, f.RetryableOnSameAccount)
	require.Zero(t, f.UpstreamRetryAfter)
	require.Nil(t, key.RateLimitResetAt, "no OAuth cooldown state")
	f = s.newOpenAIAccountFailoverError(key, http.StatusTooManyRequests, nil, []byte(quota), "", false, false)
	require.NotEqual(t, OpenAIQuotaExhaustedReason, f.Reason)
	for _, body := range []string{
		`{"error":{"type":"rate_limit_exceeded","message":"usage_limit_reached"}}`,
		`{"error":{"type":"usage_limit_reached","type":"rate_limit_exceeded"}}`,
		`{"error":{"type":"usage_limit_reached","message":"rate limit for limit gpt-image"}}`,
	} {
		f = s.newOpenAIAccountFailoverError(key, http.StatusTooManyRequests, headers, []byte(body), "", false, true)
		require.NotEqual(t, OpenAIQuotaExhaustedReason, f.Reason)
		require.Equal(t, 600*time.Second, f.UpstreamRetryAfter)
		require.False(t, new(OpenAIRecoveryBudget).ReserveRetry(t.Context(), f, f.UpstreamRetryAfter))
	}
}
