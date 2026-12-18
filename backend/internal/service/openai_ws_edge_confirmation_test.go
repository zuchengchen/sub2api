//go:build unit

package service

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
)

func newEdgeConfirmationFixture() (*OpenAIGatewayService, openAIWSFreshDialHook, openAIWSFreshDialInfo) {
	svc := &OpenAIGatewayService{cfg: &config.Config{}}
	key := &APIKey{ID: 22, UserID: 11}
	info := openAIWSFreshDialInfo{
		Request: openAIWSAcquireRequest{
			Account:              &Account{ID: 9031, Platform: PlatformOpenAI, Type: AccountTypeOAuth},
			WSURL:                "wss://fixture.invalid/responses",
			httpOrigin:           true,
			safeHTTPConfirmation: true,
			adaptiveEligible:     true,
		},
		Headers: http.Header{"Authorization": {"Bearer synthetic"}},
		Dialer:  newDefaultOpenAIWSClientDialer(),
		Config:  svc.cfg,
	}
	return svc, svc.openAIWSEdgeDialHook(key, "gpt-fixture", true), info
}

func TestOpenAIWSEdgeHTTPConfirmationConcurrent(t *testing.T) {
	for _, n := range []int{20, 64} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			svc, hook, info := newEdgeConfirmationFixture()
			ctx := t.Context()
			first, err := hook(ctx, info)
			require.NoError(t, err)
			require.NotNil(t, first)
			require.False(t, first.confirm)
			first.Finish(oauthReliabilityEdge403("<html>fixture</html>"), time.Now())

			type outcome struct {
				lease *openAIWSEdgeDialLease
				err   error
			}
			start := make(chan struct{})
			results := make(chan outcome, n)
			for range n {
				go func() {
					<-start
					lease, err := hook(ctx, info)
					results <- outcome{lease, err}
				}()
			}
			close(start)
			var confirming *openAIWSEdgeDialLease
			for range n {
				result := <-results
				if result.lease != nil {
					require.NoError(t, result.err)
					require.Nil(t, confirming)
					confirming = result.lease
					require.True(t, confirming.confirm)
					require.False(t, confirming.probe)
					continue
				}
				var blocked *openAIWSEdgeBlocked
				require.ErrorAs(t, result.err, &blocked)
				require.Equal(t, OpenAIWSEdgeConfirmationPending, blocked.detail.Cause)
				require.Zero(t, blocked.detail.RetryAfterMS)
			}
			require.NotNil(t, confirming)
			require.Equal(t, 1, confirming.entry.inFlight)
			require.Equal(t, 1, confirming.entry.failures)
			confirming.Finish(nil, time.Now())
			require.Empty(t, svc.getOpenAIWSEdgeBackoff().entries)
		})
	}
}

func TestOpenAIWSEdgeHTTPConfirmationInFlight(t *testing.T) {
	_, hook, info := newEdgeConfirmationFixture()
	ctx := t.Context()
	first, err := hook(ctx, info)
	require.NoError(t, err)
	concurrent, err := hook(ctx, info)
	require.NoError(t, err)
	require.False(t, concurrent.confirm)
	require.Equal(t, 2, first.entry.inFlight)
	first.Finish(oauthReliabilityEdge403("<html>fixture</html>"), time.Now())
	_, err = hook(ctx, info)
	require.ErrorIs(t, err, errOpenAIWSEdgeBackoff)
	require.Equal(t, 1, first.entry.inFlight)
	native := info
	native.native = true
	native.Request.httpOrigin = false
	other, err := hook(ctx, native)
	require.NoError(t, err)
	require.NotEqual(t, first.key, other.key)
	other.Finish(nil, time.Now())
	concurrent.Finish(context.Canceled, time.Now())
	confirming, err := hook(ctx, info)
	require.NoError(t, err)
	require.True(t, confirming.confirm)
	confirming.Finish(oauthReliabilityEdge403("<html>fixture</html>"), time.Now())
	require.True(t, confirming.tripped)
	require.Zero(t, confirming.entry.inFlight)
}

func TestOpenAIWSEdgeHTTPConfirmationNoUnsafeFallback(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		_, hook, info := newEdgeConfirmationFixture()
		ctx := context.Background()
		first, err := hook(ctx, info)
		require.NoError(t, err)
		first.Finish(oauthReliabilityEdge403("<html>fixture</html>"), time.Now())
		confirmer, err := hook(ctx, info)
		require.NoError(t, err)
		info.Request.safeHTTPConfirmation = false
		// No context marker means no permission to wait or fall back.
		_, err = hook(ctx, info)
		require.NotErrorIs(t, err, errOpenAIWSEdgeBackoff)
		var failure *UpstreamFailoverError
		require.ErrorAs(t, err, &failure)
		require.Equal(t, NextAccountStop, failure.NextAccountAction)
		ctx = withOpenAIWSEdgeHTTPWait((&OpenAIRecoveryBudget{}).Bind(ctx), time.Now().Add(time.Second))
		start := time.Now()
		for _, cause := range []string{OpenAIWSEdgeConfirmationTimeout, OpenAIWSEdgeConfirmationPending} {
			_, err = hook(ctx, info)
			var wait *openAIWSEdgeWait
			require.ErrorAs(t, err, &wait)
			err = wait.resume(ctx)
			require.ErrorAs(t, err, &failure)
			require.NotErrorIs(t, err, errOpenAIWSEdgeBackoff)
			require.Equal(t, http.StatusServiceUnavailable, failure.ClientStatusCode)
			require.Equal(t, NextAccountStop, failure.NextAccountAction)
			require.Equal(t, GatewayFailureScopeRequest, failure.Scope)
			require.Equal(t, cause, failure.WSRecovery.Cause)
			require.Equal(t, "confirmation_required", failure.WSRecovery.BridgeDenied)
		}
		require.Equal(t, openAIWSEdgeWaitLimit, time.Since(start))
		require.Equal(t, 1, confirmer.entry.inFlight)
		confirmer.Finish(nil, time.Now())
	})
}

func TestOpenAIWSEdgeNativeWaitTurnAndLifecycle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		svc, hook, info := newEdgeConfirmationFixture()
		info.native = true
		info.Request.httpOrigin = false
		lifecycle, cancel := context.WithCancel(context.Background())
		defer cancel()
		b := &OpenAIRecoveryBudget{}
		ctx := withOpenAIWSEdgeWait(b.Bind(context.Background()), svc, &OpenAIWSIngressHooks{ClientLifecycleContext: lifecycle}, nil)
		dial := func() *openAIWSEdgeDialLease {
			lease, err := hook(ctx, info)
			require.NoError(t, err)
			require.NotNil(t, lease)
			return lease
		}
		waitForResult := func() error {
			_, err := hook(ctx, info)
			var wait *openAIWSEdgeWait
			require.ErrorAs(t, err, &wait)
			return wait.resume(ctx)
		}
		reject := func() {
			dial().Finish(oauthReliabilityEdge403("<html>fixture</html>"), time.Now())
		}
		reject()
		confirming := dial()
		time.AfterFunc(15*time.Millisecond, func() {
			confirming.Finish(oauthReliabilityEdge403("<html>fixture</html>"), time.Now())
		})
		require.NoError(t, waitForResult())
		synctest.Wait()
		require.Equal(t, 15*time.Millisecond, b.waited)
		time.Sleep(time.Until(confirming.entry.blockedUntil) - 100*time.Millisecond)
		// Re-entry during the same turn cannot wait a second time.
		require.ErrorIs(t, waitForResult(), errOpenAIWSEdgeBackoff)
		require.Equal(t, 15*time.Millisecond, b.waited)
		b.NewTurn()
		require.NoError(t, waitForResult())
		require.Equal(t, 100*time.Millisecond, b.waited)
		probe := dial()
		require.True(t, probe.probe)
		b.NewTurn()
		time.AfterFunc(10*time.Millisecond, cancel)
		require.ErrorIs(t, waitForResult(), context.Canceled)
		require.Equal(t, 10*time.Millisecond, b.waited)
		require.Equal(t, 1, probe.entry.inFlight)
		probe.Finish(nil, time.Now())
		require.Empty(t, svc.getOpenAIWSEdgeBackoff().entries)
	})
}

func TestOpenAIWSEdgeWaitLimits(t *testing.T) {
	for _, tc := range []struct {
		name     string
		duration time.Duration
		cancel   error
	}{
		{"first_output", 50 * time.Millisecond, nil},
		{"recovery", 40 * time.Millisecond, nil},
		{"same_account", 25 * time.Millisecond, nil},
		{"remaining_wait", 30 * time.Millisecond, nil},
		{"client", 20 * time.Millisecond, context.Canceled},
		{"checkout", 10 * time.Millisecond, context.DeadlineExceeded},
		{"turn_changed", 5 * time.Millisecond, context.Canceled},
		{"send_limit", 0, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				svc := &OpenAIGatewayService{cfg: &config.Config{}}
				b := &OpenAIRecoveryBudget{failure: &UpstreamFailoverError{}}
				client, cancel := context.WithCancel(context.Background())
				defer cancel()
				ctx := context.WithoutCancel(b.Bind(client))
				hooks := &OpenAIWSIngressHooks{}
				switch tc.name {
				case "first_output":
					svc.cfg.Gateway.OpenAIFirstOutputTimeoutSeconds = 5
					svc.cfg.Gateway.OpenAIHighEffortFirstOutputTimeoutSeconds = 2
					hooks.InitialTurnStartedAt = time.Now().Add(-2*time.Second + tc.duration)
				case "recovery":
					b.deadline = time.Now().Add(tc.duration)
				case "same_account":
					b.failure.SameAccountRetryDeadline = time.Now().Add(tc.duration)
				case "remaining_wait":
					b.waited = openAIRecoveryWait - tc.duration
				case "client":
					time.AfterFunc(tc.duration, cancel)
				case "checkout":
					var stop context.CancelFunc
					ctx, stop = context.WithTimeout(ctx, tc.duration)
					defer stop()
				case "turn_changed":
					time.AfterFunc(tc.duration, b.NewTurn)
				case "send_limit":
					b.sends = openAIRecoveryMaxSends
				}
				ctx = withOpenAIWSEdgeWait(ctx, svc, hooks, []byte(`{"reasoning":{"effort":"high"}}`))
				notification := make(chan struct{})
				if tc.name == "turn_changed" {
					time.AfterFunc(tc.duration+time.Millisecond, func() { close(notification) })
				}
				wait := openAIWSEdgeWait{
					opts:     ctx.Value(openAIWSEdgeWaitKey{}).(openAIWSEdgeWaitOptions),
					decision: OpenAIWSRecoveryDetail{Cause: OpenAIWSEdgeProbePending}, changed: notification,
				}
				start := time.Now()
				err := wait.resume(ctx)
				if tc.name == "turn_changed" {
					require.Equal(t, time.Duration(0), b.waited)
					require.False(t, b.edgeWaitUsed)
				} else {
					require.Equal(t, tc.duration, time.Since(start))
				}
				require.LessOrEqual(t, b.waited, openAIRecoveryWait)
				if tc.cancel != nil {
					require.ErrorIs(t, err, tc.cancel)
				} else if tc.name == "remaining_wait" {
					require.ErrorIs(t, err, errOpenAIWSEdgeBackoff)
				} else {
					var failure *UpstreamFailoverError
					require.ErrorAs(t, err, &failure)
					require.Equal(t, "budget_exhausted", failure.WSRecovery.BridgeDenied)
				}
			})
		})
	}
}

func TestOpenAIWSEdgeAdaptiveHTTPProtection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		svc, hook, info := newEdgeConfirmationFixture()
		svc.cfg.Gateway.OpenAIWS.AdaptiveHTTPEnabled = true
		ctx := context.Background()
		reject := func(probe bool) *openAIWSEdgeBackoffEntry {
			t.Helper()
			lease, err := hook(ctx, info)
			require.NoError(t, err)
			require.Equal(t, probe, lease.probe)
			require.True(t, lease.adaptive)
			lease.Finish(oauthReliabilityEdge403("<html>fixture</html>"), time.Now())
			return lease.entry
		}
		first := reject(false)
		require.Zero(t, first.blockedUntil)
		second := reject(false)
		require.Zero(t, second.adaptiveUntil)
		require.GreaterOrEqual(t, time.Until(second.blockedUntil), 24*time.Second)
		require.LessOrEqual(t, time.Until(second.blockedUntil), 36*time.Second)
		time.Sleep(time.Until(second.blockedUntil))
		for _, step := range []uint8{1, 2, 2} {
			entry := reject(true)
			require.Equal(t, step, entry.adaptiveStep)
			require.Greater(t, entry.adaptiveUntil.Sub(entry.blockedUntil), time.Duration(0))
			if step == 1 {
				require.GreaterOrEqual(t, time.Until(entry.adaptiveUntil), 36*time.Second)
				require.LessOrEqual(t, time.Until(entry.adaptiveUntil), 54*time.Second)
			} else {
				require.Equal(t, time.Minute, time.Until(entry.adaptiveUntil))
			}
			time.Sleep(time.Until(entry.blockedUntil))
			lease, err := hook(ctx, info)
			require.Nil(t, lease)
			var blocked *openAIWSEdgeBlocked
			require.ErrorAs(t, err, &blocked)
			require.Equal(t, "adaptive", blocked.detail.HTTPBackoff)
			require.Zero(t, blocked.detail.RetryAfterMS)
			require.Zero(t, blocked.detail.RetryAfterSeconds(time.Now()))
			require.Zero(t, entry.inFlight)
			time.Sleep(time.Until(entry.adaptiveUntil))
		}
		probe, err := hook(ctx, info)
		require.NoError(t, err)
		require.True(t, probe.probe)
		_, err = hook(ctx, info)
		var pending *openAIWSEdgeBlocked
		require.ErrorAs(t, err, &pending)
		require.Equal(t, OpenAIWSEdgeProbePending, pending.detail.Cause)
		probe.Finish(nil, time.Now())
		require.Empty(t, svc.getOpenAIWSEdgeBackoff().entries)
		next, err := hook(ctx, info)
		require.NoError(t, err)
		require.False(t, next.probe)
		require.False(t, next.confirm)
		next.Finish(nil, time.Now())
	})
}

func TestOpenAIWSEdgeAdaptiveHTTPRequiresEligibility(t *testing.T) {
	for _, mode := range []string{"off", "unsafe", "ineligible", "native", "unknown_origin"} {
		t.Run(mode, func(t *testing.T) {
			svc, hook, info := newEdgeConfirmationFixture()
			svc.cfg.Gateway.OpenAIWS.AdaptiveHTTPEnabled = mode != "off"
			switch mode {
			case "unsafe":
				info.Request.safeHTTPConfirmation = false
			case "ineligible":
				info.Request.adaptiveEligible = false
			case "native":
				info.native = true
			case "unknown_origin":
				info.Request.httpOrigin = false
			}
			lease, err := hook(t.Context(), info)
			require.NoError(t, err)
			require.False(t, lease.adaptive)
			lease.Finish(nil, time.Now())
			registry := svc.getOpenAIWSEdgeBackoff()
			registry.entries[lease.key] = &openAIWSEdgeBackoffEntry{
				blockedUntil:  time.Now().Add(-time.Second),
				adaptiveUntil: time.Now().Add(time.Second * 15),
				adaptiveStep:  1,
			}
			// The ordinary probe opportunity must not be delayed by the
			// additional protection, including after an operator switch-off.
			probe, err := hook(t.Context(), info)
			require.NoError(t, err)
			require.True(t, probe.probe)
			probe.Finish(nil, time.Now())
			require.Empty(t, registry.entries)
		})
	}
}

func TestOpenAIWSEdgeAdaptiveHTTPNoExtension(t *testing.T) {
	for _, cause := range []string{"cancel", "unknown", "permission", "retry_after", "changed_auth"} {
		t.Run(cause, func(t *testing.T) {
			registry := newOpenAIWSEdgeBackoff(openAIWSEdgeBackoffSettings{})
			key := openAIWSEdgeBackoffKey{19}
			now := time.Now()
			registry.entries[key] = &openAIWSEdgeBackoffEntry{
				blockedUntil: now.Add(-10 * time.Second), adaptiveUntil: now, adaptiveStep: 1,
			}
			probe, bypass, _ := registry.acquireTransport(t.Context(), key, now, false, true, nil)
			require.False(t, bypass)
			require.True(t, probe.probe)
			rejection := oauthReliabilityEdge403("<html>fixture</html>").(*openAIWSDialError)
			var err error = rejection
			switch cause {
			case "cancel":
				err = context.Canceled
			case "unknown":
				rejection.ResponseBody = []byte("unknown")
			case "permission":
				err = oauthReliabilityStructured403()
			case "retry_after":
				rejection.ResponseHeaders.Set("Retry-After", "90")
			case "changed_auth":
				rejection.Err = &openAIWSHandshakeError{authAttemptChanged: true}
			}
			probe.Finish(err, now)
			if cause != "retry_after" {
				require.Empty(t, registry.entries)
			}
			if entry := registry.entries[key]; entry != nil {
				require.Zero(t, entry.adaptiveStep)
				require.Zero(t, entry.adaptiveUntil)
				require.Zero(t, entry.inFlight)
			}
			if cause == "retry_after" {
				require.Equal(t, "90", rejection.ResponseHeaders.Get("Retry-After"))
			}
		})
	}
}

func TestOpenAIWSEdgeCapacityProtectsFillGuardAndConfirmation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newOpenAIWSEdgeBackoff(openAIWSEdgeBackoffSettings{MaxEntries: 1, ProbeTimeout: time.Second})
		key, unrelated := openAIWSEdgeBackoffKey{1}, openAIWSEdgeBackoffKey{2}
		guard := openAIWSFillGuard{registry: b, key: key}
		pressure := func() {
			t.Helper()
			other, bypass := b.Acquire(t.Context(), unrelated, time.Now())
			require.False(t, bypass)
			require.NotNil(t, other)
			require.Nil(t, other.registry)
			other.Finish(nil, time.Now())
			require.Len(t, b.entries, 1)
			require.True(t, guard.blocked())
		}
		acquire := func() *openAIWSEdgeDialLease {
			t.Helper()
			l, bypass, _ := b.acquireTransport(t.Context(), key, time.Now(), false, true, nil)
			require.False(t, bypass)
			require.NotNil(t, l)
			return l
		}
		reject := func(l *openAIWSEdgeDialLease) {
			l.Finish(oauthReliabilityEdge403("<html>synthetic</html>"), time.Now())
		}
		reject(acquire())
		pressure()
		first := acquire()
		require.True(t, first.confirm)
		pressure()
		time.Sleep(time.Second)
		synctest.Wait()
		require.ErrorIs(t, first.Context().Err(), context.DeadlineExceeded)
		active := acquire()
		require.True(t, active.confirm)
		first.Finish(nil, time.Now())
		pressure()
		reject(active)
		pressure()
		time.Sleep(time.Until(b.entries[key].blockedUntil))
		probe := acquire()
		require.True(t, probe.probe)
		pressure()
		reject(probe)
		time.Sleep(time.Until(b.entries[key].blockedUntil))
		require.True(t, b.entries[key].adaptiveUntil.After(time.Now()))
		pressure()
		time.Sleep(time.Until(b.entries[key].adaptiveUntil))
		other, bypass := b.Acquire(t.Context(), unrelated, time.Now())
		require.False(t, bypass)
		require.Same(t, b, other.registry)
		other.Finish(nil, time.Now())
		require.Empty(t, b.entries)
	})
}

func TestOpenAIWSEdgeHTTPCheckoutDeadlineCannotAuthorizeFallback(t *testing.T) {
	svc, hook, info := newEdgeConfirmationFixture()
	parent := (&OpenAIRecoveryBudget{}).Bind(t.Context())
	first, err := hook(parent, info)
	require.NoError(t, err)
	first.Finish(oauthReliabilityEdge403("<html>synthetic</html>"), time.Now())
	confirm, err := hook(parent, info)
	require.NoError(t, err)
	defer func() { confirm.Finish(nil, time.Now()) }()
	require.True(t, confirm.confirm)
	req := info.Request
	req.Headers = info.Headers
	req.BeforeFreshDial = hook
	req.safeHTTPConfirmation = false
	req.adaptiveEligible = false
	svc.cfg.Gateway.OpenAIWS.MaxConnsPerAccount = 2
	pool := newOpenAIWSConnPool(svc.cfg)
	defer pool.Close()
	// This test must never open an external connection. The synthetic
	// hook returns the actual pending admission before the dialer runs.
	req.BeforeFreshDial = func(ctx context.Context, _ openAIWSFreshDialInfo) (*openAIWSEdgeDialLease, error) {
		pending := info
		pending.Request = req
		return hook(ctx, pending)
	}
	pool.setClientDialerForTest(&openAIWSFakeDialer{})
	checkout, cancel := context.WithTimeout(parent, 30*time.Millisecond)
	defer cancel()
	before := processOpenAIWSPool.snapshot().Foreground
	_, err = pool.Acquire(withOpenAIWSEdgeHTTPWait(checkout, time.Time{}), req)
	after := processOpenAIWSPool.snapshot().Foreground
	require.Equal(t, before.Delivered, after.Delivered)
	require.Equal(t, before.Failed, after.Failed)
	require.Equal(t, before.Canceled+1, after.Canceled)
	var failure *UpstreamFailoverError
	require.ErrorAs(t, err, &failure)
	require.Equal(t, NextAccountStop, failure.NextAccountAction)
	require.Equal(t, "budget_exhausted", failure.WSRecovery.BridgeDenied)
	require.NoError(t, parent.Err())
	require.False(t, openAIWSSessionFallbackActionFor(openAIWSSessionFallbackReason(err)).fallbackHTTP)
}

func TestOpenAIWSEdgeExpiredProbeCannotReleaseReplacement(t *testing.T) {
	for _, late := range []string{"success", "rejection", "cancellation"} {
		t.Run(late, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				b := newOpenAIWSEdgeBackoff(openAIWSEdgeBackoffSettings{MaxEntries: 1, ProbeTimeout: time.Second})
				key, other := openAIWSEdgeBackoffKey{1}, openAIWSEdgeBackoffKey{2}
				acquire := func() *openAIWSEdgeDialLease {
					t.Helper()
					lease, blocked, _ := b.acquireTransport(t.Context(), key, time.Now(), false, true, nil)
					require.False(t, blocked)
					require.NotNil(t, lease)
					return lease
				}
				reject := oauthReliabilityEdge403("<html>synthetic</html>")
				acquire().Finish(reject, time.Now())
				first := acquire()
				first.Finish(reject, time.Now())
				time.Sleep(time.Until(first.entry.blockedUntil))
				expired := acquire()
				require.True(t, expired.probe)
				time.Sleep(time.Second)
				synctest.Wait()
				require.ErrorIs(t, expired.Context().Err(), context.DeadlineExceeded)
				active := acquire()
				require.True(t, active.probe)
				require.NotEqual(t, expired.epoch, active.epoch)
				require.Same(t, expired.entry, active.entry)

				// The old callback may arrive after the replacement owns the
				// same entry. It must not wake waiters, release that slot or
				// clear protection even when the registry is under pressure.
				changed := active.entry.changed()
				until := active.entry.probeUntil
				var result error
				switch late {
				case "rejection":
					result = reject
				case "cancellation":
					result = context.Canceled
				}
				expired.Finish(result, time.Now())
				select {
				case <-changed:
					t.Fatal("late probe notified current generation")
				default:
				}
				pressure, bypass := b.Acquire(t.Context(), other, time.Now())
				require.False(t, bypass)
				require.NotNil(t, pressure)
				require.Nil(t, pressure.registry)
				pressure.Finish(nil, time.Now())
				require.Same(t, active.entry, b.entries[key])
				require.Equal(t, active.epoch, active.entry.epoch)
				require.Equal(t, until, active.entry.probeUntil)
				require.Equal(t, 1, active.entry.inFlight)
				var decision OpenAIWSRecoveryDetail
				blocked, bypass, _ := b.acquireTransport(t.Context(), key, time.Now(), false, true, &decision)
				require.Nil(t, blocked)
				require.True(t, bypass)
				require.Equal(t, OpenAIWSEdgeProbePending, decision.Cause)

				active.Finish(reject, time.Now())
				require.True(t, active.tripped)
				require.Zero(t, active.entry.inFlight)
				require.True(t, active.entry.adaptiveUntil.After(active.entry.blockedUntil))
				time.Sleep(time.Until(active.entry.adaptiveUntil))
				recovery := acquire()
				require.True(t, recovery.probe)
				recovery.Finish(nil, time.Now())
				require.Empty(t, b.entries)
			})
		})
	}
}

func TestOpenAIWSEdgeWaitChecksLiveRouteBeforeResume(t *testing.T) {
	for _, change := range []string{"same", "group", "inactive", "credentials", "tls", "quota", "mode", "read_timeout", "probe_timeout"} {
		t.Run(change, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, hook, info := newEdgeConfirmationFixture()
				ws := &s.cfg.Gateway.OpenAIWS
				ws.Enabled, ws.OAuthEnabled, ws.ResponsesWebsocketsV2, ws.ModeRouterV2Enabled = true, true, true, true
				a := info.Request.Account
				a.Status, a.Schedulable, a.Concurrency = StatusActive, true, 2
				a.Credentials = map[string]any{"access_token": "synthetic"}
				const setting = "openai_oauth_responses_websockets_v2_mode"
				a.Extra = map[string]any{setting: OpenAIWSIngressModeCtxPool}
				info.native, info.nativeModel, info.Request.httpOrigin = true, "gpt-fixture", false
				reads := 0
				s.accountRepo = openAIWSFillRepo{current: func(ctx context.Context, id int64) (*Account, error) {
					reads++
					require.Equal(t, a.ID, id)
					fresh := snapshotOpenAIInferenceAttemptAccount(a)
					switch change {
					case "group":
						fresh.GroupIDs = []int64{9}
					case "inactive", "probe_timeout":
						fresh.Schedulable = false
					case "credentials":
						fresh.Credentials["refresh_token"] = "changed"
					case "tls":
						fresh.Extra["codex_tls_profile"] = "none"
					case "quota":
						until := time.Now().Add(time.Minute)
						fresh.RateLimitResetAt = &until
					case "mode":
						fresh.Extra[setting] = OpenAIWSIngressModePassthrough
					case "read_timeout":
						<-ctx.Done()
						return nil, ctx.Err()
					}
					return fresh, nil
				}}
				b := &OpenAIRecoveryBudget{}
				ctx := withOpenAIWSEdgeWait(b.Bind(t.Context()), s, nil, nil)
				dial := func() *openAIWSEdgeDialLease {
					t.Helper()
					l, err := hook(ctx, info)
					require.NoError(t, err)
					require.NotNil(t, l)
					return l
				}
				reject := oauthReliabilityEdge403("<html>synthetic</html>")
				dial().Finish(reject, time.Now())
				active := dial()
				if change == "probe_timeout" {
					active.Finish(reject, time.Now())
					time.Sleep(time.Until(active.entry.blockedUntil))
					active = dial()
					require.True(t, active.probe)
					defer func() { active.Finish(nil, time.Now()) }()
				} else {
					time.AfterFunc(10*time.Millisecond, func() { active.Finish(nil, time.Now()) })
				}
				_, err := hook(ctx, info)
				var pending *openAIWSEdgeWait
				require.ErrorAs(t, err, &pending)
				require.Zero(t, reads)
				start := time.Now()
				err = pending.resume(ctx)
				require.Equal(t, 1, reads)
				require.Equal(t, b.waited, time.Since(start))
				require.LessOrEqual(t, b.waited, openAIWSEdgeWaitLimit)
				if change == "same" {
					require.NoError(t, err)
					return
				}
				var f *UpstreamFailoverError
				require.ErrorAs(t, err, &f)
				require.Equal(t, "account_ineligible", f.WSRecovery.BridgeDenied)
				require.NotErrorIs(t, err, errOpenAIWSEdgeBackoff)
			})
		})
	}
}
