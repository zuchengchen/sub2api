//go:build unit

package service

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

func TestOpenAIWSConnPoolInterruptedHintRescanCannotAuthorizeFallback(t *testing.T) {
	for _, mode := range []string{"cancel", "timeout", "close", "clear"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				svc, hook, info := newEdgeConfirmationFixture()
				parent := (&OpenAIRecoveryBudget{}).Bind(t.Context())
				first, err := hook(parent, info)
				require.NoError(t, err)
				first.Finish(oauthReliabilityEdge403("<html>synthetic</html>"), time.Now())
				confirm, err := hook(parent, info)
				require.NoError(t, err)
				defer func() { confirm.Finish(nil, time.Now()) }()
				require.True(t, confirm.confirm)

				svc.cfg.Gateway.OpenAIWS.MaxConnsPerAccount = 2
				pool := newOpenAIWSConnPool(svc.cfg)
				defer pool.Close()
				dialer := &openAIWSCountingDialer{}
				pool.setClientDialerForTest(dialer)
				checkout, cancel := context.WithTimeout(parent, 30*time.Millisecond)
				defer cancel()
				req := info.Request
				req.Headers = info.Headers.Clone()
				req.Headers.Set(openAICodexRoutingHintHeader, "model=fixture;tier=priority")
				req.oauthReuseScope = "caller-a"
				req.safeHTTPConfirmation = false
				req.adaptiveEligible = false
				calls := 0
				req.BeforeFreshDial = func(ctx context.Context, _ openAIWSFreshDialInfo) (*openAIWSEdgeDialLease, error) {
					calls++
					pending := info
					pending.Request = req
					lease, err := hook(ctx, pending)
					var wait *openAIWSEdgeWait
					require.ErrorAs(t, err, &wait)
					require.True(t, wait.http)
					switch mode {
					case "cancel":
						cancel()
					case "timeout":
						<-checkout.Done()
					case "close":
						pool.Close()
					case "clear":
						pool.ClearAccount(req.Account.ID)
					}
					return lease, err
				}
				before := processOpenAIWSPool.snapshot().Foreground
				lease, err := pool.Acquire(withOpenAIWSEdgeHTTPWait(checkout, time.Time{}), req)
				after := processOpenAIWSPool.snapshot().Foreground
				require.Equal(t, before.Delivered, after.Delivered)
				require.Equal(t, mode == "cancel" || mode == "timeout", after.Canceled-before.Canceled == 1)
				require.EqualValues(t, 1, (after.Canceled-before.Canceled)+(after.Failed-before.Failed))
				require.Nil(t, lease)
				var failure *UpstreamFailoverError
				require.ErrorAs(t, err, &failure)
				require.Equal(t, NextAccountStop, failure.NextAccountAction)
				require.NotNil(t, failure.WSRecovery)
				if mode == "cancel" || mode == "timeout" {
					require.Equal(t, "budget_exhausted", failure.WSRecovery.BridgeDenied)
				} else {
					require.Equal(t, "confirmation_required", failure.WSRecovery.BridgeDenied)
				}
				require.False(t, openAIWSSessionFallbackActionFor(openAIWSSessionFallbackReason(err)).fallbackHTTP)
				require.NoError(t, parent.Err())
				require.Equal(t, 1, calls)
				require.Equal(t, 0, dialer.DialCount())
				require.Equal(t, 1, confirm.entry.inFlight)
				ap := pool.getOrCreateAccountPool(req.Account.ID)
				ap.mu.Lock()
				defer ap.mu.Unlock()
				require.Zero(t, ap.creating)
				require.Empty(t, ap.conns)
			})
		})
	}
}
