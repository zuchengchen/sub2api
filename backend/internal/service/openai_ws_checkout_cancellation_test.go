//go:build unit

package service

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

// Model the interval after the checkout deadline but before the context's
// timer callback closes Done. The waiter's own timer fires at the deadline.
type checkoutDelayedCancellation struct {
	context.Context
	deadline time.Time
}

func (c checkoutDelayedCancellation) Deadline() (time.Time, bool) { return c.deadline, true }

func TestOpenAIWSEdgeHTTPCheckoutPreservesMaskedCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pool := oauthReliabilityEdgePool(t)
		dialer := &openAIWSCountingDialer{}
		pool.setClientDialerForTest(dialer)
		_, _, info := newEdgeConfirmationFixture()
		req := info.Request
		req.Headers = info.Headers
		req.BeforeFreshDial = func(ctx context.Context, _ openAIWSFreshDialInfo) (*openAIWSEdgeDialLease, error) {
			return nil, &openAIWSEdgeWait{http: true, opts: newOpenAIWSEdgeWaitOptions(ctx),
				decision: OpenAIWSRecoveryDetail{Cause: OpenAIWSEdgeConfirmationPending}}
		}
		ctx := checkoutDelayedCancellation{t.Context(), time.Now().Add(30 * time.Millisecond)}
		before := processOpenAIWSPool.snapshot().Foreground
		lease, err := pool.Acquire(ctx, req)
		after := processOpenAIWSPool.snapshot().Foreground
		require.True(t, time.Now().Equal(ctx.deadline))
		require.NoError(t, ctx.Err())
		require.Nil(t, lease)
		var failure *UpstreamFailoverError
		require.ErrorAs(t, err, &failure)
		require.Equal(t, NextAccountStop, failure.NextAccountAction)
		require.Equal(t, http.StatusServiceUnavailable, failure.ClientStatusCode)
		require.NotNil(t, failure.WSRecovery)
		require.Equal(t, "budget_exhausted", failure.WSRecovery.BridgeDenied)
		require.NotErrorIs(t, err, context.DeadlineExceeded)
		require.False(t, openAIWSSessionFallbackActionFor(openAIWSSessionFallbackReason(err)).fallbackHTTP)
		require.Equal(t, before.Canceled+1, after.Canceled)
		require.Equal(t, before.Failed, after.Failed)
		require.Equal(t, before.Delivered, after.Delivered)
		require.Zero(t, dialer.DialCount())
	})
}

func TestOpenAIWSEdgeHTTPCheckoutFailureAtDeadlineRemainsFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pool := oauthReliabilityEdgePool(t)
		dialer := &openAIWSCountingDialer{}
		pool.setClientDialerForTest(dialer)
		_, _, info := newEdgeConfirmationFixture()
		req := info.Request
		req.Headers = info.Headers
		rejected := errors.New("independent admission rejection")
		req.BeforeFreshDial = func(ctx context.Context, _ openAIWSFreshDialInfo) (*openAIWSEdgeDialLease, error) {
			<-ctx.Done()
			return nil, rejected
		}
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
		defer cancel()
		before := processOpenAIWSPool.snapshot().Foreground
		lease, err := pool.Acquire(ctx, req)
		after := processOpenAIWSPool.snapshot().Foreground
		require.ErrorIs(t, ctx.Err(), context.DeadlineExceeded)
		require.Nil(t, lease)
		require.ErrorIs(t, err, rejected)
		require.Equal(t, before.Canceled, after.Canceled)
		require.Equal(t, before.Failed+1, after.Failed)
		require.Equal(t, before.Delivered, after.Delivered)
		require.Zero(t, dialer.DialCount())
	})
}
