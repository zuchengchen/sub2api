//go:build unit

package service

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestGatewayOverloadBillingCounters(t *testing.T) {
	before := SnapshotGatewayRecovery()
	b := &OpenAIRecoveryBudget{}
	ctx := b.Bind(t.Context())
	require.NoError(t, beginOpenAIRecoverySend(ctx))
	require.NoError(t, checkOpenAIAuthResend(ctx))
	f := &UpstreamFailoverError{StatusCode: http.StatusTooManyRequests}
	for range 2 {
		require.True(t, b.ReserveRetry(ctx, f, 0))
		require.NoError(t, beginOpenAIRecoverySend(ctx))
	}
	require.Error(t, beginOpenAIRecoverySend(ctx))
	b.NewTurn()
	require.NoError(t, beginOpenAIRecoverySend(ctx))
	require.NoError(t, beginOpenAIRecoverySend(context.Background()))

	RecordOpenAIOverloadQueue(5*time.Millisecond, true, false)
	RecordOpenAIOverloadQueue(7*time.Millisecond, false, false)
	RecordOpenAIOverloadQueue(2*time.Millisecond, false, true)
	RecordUsageBalanceFailure("untrusted private failure")
	RecordUsageBalanceFailure("query_timeout")
	after := SnapshotGatewayRecovery()
	for k, delta := range map[string]uint64{
		"openai_first_send": 2, "openai_extra_send": 2, "openai_recovery_send": 2,
		"queue_wait_us": 14000, "queue_admitted": 1, "queue_denied": 1, "queue_canceled": 1,
		"usage_unknown": 1, "usage_query_timeout": 1,
	} {
		require.Equal(t, delta, after[k]-before[k], k)
	}
	require.NotContains(t, after, "usage_untrusted private failure")
	delete(after, "queue_wait_us")
	require.Contains(t, SnapshotGatewayRecovery(), "queue_wait_us")
}
