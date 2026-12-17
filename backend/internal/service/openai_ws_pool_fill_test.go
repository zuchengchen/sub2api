//go:build unit

package service

import (
	"context"
	"errors"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
)

func newOpenAIWSFillFixture(t *testing.T, limit, minimum int) (*openAIWSConnPool, openAIWSAcquireRequest, *openAIWSEdgeBackoff, openAIWSEdgeBackoffKey) {
	t.Helper()
	cfg := &config.Config{}
	cfg.Gateway.OpenAIWS.Enabled = true
	cfg.Gateway.OpenAIWS.APIKeyEnabled = true
	cfg.Gateway.OpenAIWS.ResponsesWebsocketsV2 = true
	cfg.Gateway.OpenAIWS.MaxConnsPerAccount = limit
	cfg.Gateway.OpenAIWS.MaxIdlePerAccount = limit
	cfg.Gateway.OpenAIWS.MinIdlePerAccount = minimum
	cfg.Gateway.OpenAIWS.PoolTargetUtilization = 0.5
	pool := newOpenAIWSConnPool(cfg)
	t.Cleanup(pool.Close)
	registry := newOpenAIWSEdgeBackoff(openAIWSEdgeBackoffSettings{BaseDelay: time.Second})
	key := openAIWSEdgeBackoffKey{1}
	account := &Account{Extra: map[string]any{"responses_websockets_v2_enabled": true}, ID: 5108, Type: AccountTypeAPIKey, Platform: PlatformOpenAI, Status: StatusActive, Schedulable: true, Credentials: map[string]any{"api_key": "synthetic", "base_url": "https://fixture.invalid"}}
	pool.fillService = &OpenAIGatewayService{accountRepo: openAIWSFillRepo{current: func(context.Context, int64) (*Account, error) {
		return snapshotOpenAIInferenceAttemptAccount(account), nil
	}}}
	req := openAIWSAcquireRequest{Account: account, WSURL: "wss://fixture.invalid/v1/responses",
		fillEligibility: newOpenAIWSFillEligibility(&APIKey{ID: 1, UserID: 1}, "model-one"),
		oauthReuseScope: hashOpenAIWSEdgeDialParts("scope-one"), reuseModelProtocol: hashOpenAIWSEdgeDialParts("model-one", "http_responses"),
		Headers:         http.Header{"Authorization": {"Bearer synthetic"}},
		BeforeFreshDial: oauthReliabilityPoolEdgeHook(registry, key)}
	return pool, req, registry, key
}

func assertOpenAIWSFillReleased(t *testing.T, p *openAIWSConnPool, accountID int64, want int) {
	t.Helper()
	ap := p.getOrCreateAccountPool(accountID)
	require.Eventually(t, func() bool {
		ap.mu.Lock()
		defer ap.mu.Unlock()
		return !ap.prewarmActive && ap.fill == nil && ap.creating == 0 && len(ap.conns) == want
	}, 3*time.Second, time.Millisecond)
}

func TestOpenAIWSConnPoolFillEdgeRejectStopsBatch(t *testing.T) {
	pool, req, registry, key := newOpenAIWSFillFixture(t, 6, 6)
	var calls, headers atomic.Int32
	req.HeadersFactory = func(_ context.Context, h http.Header) (http.Header, *Account, error) {
		headers.Add(1)
		return h, req.Account, nil
	}
	pool.clientDialer = &oauthReliabilityEdgePoolDialer{dial: func(_ context.Context, _ http.Header) (openAIWSClientConn, int, http.Header, error) {
		if calls.Add(1) == 1 {
			return &openAIWSFakeConn{}, http.StatusSwitchingProtocols, nil, nil
		}
		return nil, 403, http.Header{"Cf-Mitigated": {"challenge"}}, &openAIWSHandshakeError{Body: []byte("<html>edge fixture</html>"), Err: errors.New("rejected")}
	}}
	lease, err := pool.Acquire(t.Context(), req)
	require.NoError(t, err)
	defer lease.Release()
	assertOpenAIWSFillReleased(t, pool, req.Account.ID, 1)
	require.EqualValues(t, 2, calls.Load(), "stop after the first rejected fill")
	require.EqualValues(t, 1, headers.Load(), "request authentication closure does not escape to a background worker")
	ap := pool.getOrCreateAccountPool(req.Account.ID)
	ap.mu.Lock()
	snapshot := *ap.lastAcquire
	rejected := ap.fillRestrictedLocked(openAIWSAcquireRequest{fillGuard: lease.conn.fillGuard, fillTarget: lease.conn.fillTarget}, time.Now())
	other := openAIWSAcquireRequest{fillGuard: openAIWSFillGuard{registry: registry, key: openAIWSEdgeBackoffKey{2}}}
	independent := !ap.fillRestrictedLocked(other, time.Now())
	ap.rejectedFillUntil[other.fillRejectionKey()] = time.Now().Add(time.Second)
	stillRejected := ap.fillRestrictedLocked(openAIWSAcquireRequest{fillGuard: lease.conn.fillGuard, fillTarget: lease.conn.fillTarget}, time.Now())
	ap.mu.Unlock()
	require.True(t, rejected)
	require.True(t, independent)
	require.True(t, stillRejected)
	require.Nil(t, snapshot.BeforeFreshDial)
	require.Nil(t, snapshot.HeadersFactory)
	require.Nil(t, snapshot.Headers)
	require.Nil(t, snapshot.Account.Credentials)
	require.Empty(t, snapshot.WSURL)
	registry.mu.Lock()
	_, exists := registry.entries[key]
	registry.mu.Unlock()
	require.False(t, exists, "background failures cannot arm a foreground probe")
}

func TestOpenAIWSConnPoolFillCompatibleDemand(t *testing.T) {
	pool, req, registry, _ := newOpenAIWSFillFixture(t, 7, 0)
	dialer := &openAIWSCountingDialer{}
	pool.setClientDialerForTest(dialer)
	a, err := pool.Acquire(t.Context(), req)
	require.NoError(t, err)
	defer a.Release()
	other := req
	other.oauthReuseScope = hashOpenAIWSEdgeDialParts("scope-two")
	other.BeforeFreshDial = oauthReliabilityPoolEdgeHook(registry, openAIWSEdgeBackoffKey{2})
	b, err := pool.Acquire(t.Context(), other)
	require.NoError(t, err)
	defer b.Release()
	assertOpenAIWSFillReleased(t, pool, req.Account.ID, 2)
	require.Equal(t, 2, dialer.DialCount(), "incompatible busy socket must not create demand")
	c, err := pool.Acquire(t.Context(), other)
	require.NoError(t, err)
	defer c.Release()
	assertOpenAIWSFillReleased(t, pool, req.Account.ID, 5)
	require.Equal(t, 5, dialer.DialCount(), "two compatible busy sockets at 50% target utilization need two spares")
	d, err := pool.Acquire(t.Context(), other)
	require.NoError(t, err)
	defer d.Release()
	require.True(t, d.Reused())
	require.Equal(t, b.conn.fillTarget, d.conn.fillTarget)
	require.Equal(t, b.conn.fillGuard, d.conn.fillGuard)
}

func TestOpenAIWSConnPoolFillHonorsForegroundEdgeProtection(t *testing.T) {
	for _, state := range []string{"first", "cooldown", "due", "probing"} {
		t.Run(state, func(t *testing.T) {
			pool, req, registry, key := newOpenAIWSFillFixture(t, 5, 0)
			dialer := &openAIWSCountingDialer{}
			pool.setClientDialerForTest(dialer)
			original, err := pool.Acquire(t.Context(), req)
			require.NoError(t, err)
			original.Release()
			at := time.Now()
			if state == "due" || state == "probing" {
				at = at.Add(-10 * time.Second)
			}
			n := 2
			if state == "first" {
				n = 1
			}
			for i := 0; i < n; i++ {
				edge, blocked := registry.Acquire(t.Context(), key, at)
				require.False(t, blocked)
				edge.Finish(oauthReliabilityEdge403("<html>edge fixture</html>"), at)
			}
			var probe *openAIWSEdgeDialLease
			if state == "probing" {
				var blocked bool
				probe, blocked = registry.Acquire(t.Context(), key, time.Now())
				require.False(t, blocked)
				require.True(t, probe.probe)
				defer probe.Finish(nil, time.Now())
			}
			ap := pool.getOrCreateAccountPool(req.Account.ID)
			ap.mu.Lock()
			// Real demand grows in the exact scope while its healthy
			// socket remains usable. A background job must not confirm.
			original.conn.waiters.Store(2)
			ap.mu.Unlock()
			req.Headers.Set(openAICodexRoutingHintHeader, "model=fixture;tier=priority")
			next, err := pool.Acquire(t.Context(), req)
			require.NoError(t, err)
			defer next.Release()
			require.True(t, next.Reused())
			assertOpenAIWSFillReleased(t, pool, req.Account.ID, 1)
			original.conn.waiters.Store(0)
			require.Equal(t, 1, dialer.DialCount())
			require.Zero(t, pool.SnapshotMetrics().ScaleUpTotal)
			if state == "due" {
				lease, blocked := registry.Acquire(t.Context(), key, time.Now())
				require.False(t, blocked)
				require.True(t, lease.probe)
				lease.Finish(nil, time.Now())
			}
		})
	}
}

func TestOpenAIWSConnPoolFillCancellationReleasesSlot(t *testing.T) {
	for _, action := range []string{"clear", "close", "release", "foreground", "drift"} {
		t.Run(action, func(t *testing.T) {
			limit := 5
			if action == "foreground" {
				limit = 2
			}
			pool, req, _, _ := newOpenAIWSFillFixture(t, limit, limit)
			started := make(chan struct{})
			canceled := make(chan struct{})
			var dials atomic.Int32
			pool.clientDialer = &oauthReliabilityEdgePoolDialer{dial: func(ctx context.Context, _ http.Header) (openAIWSClientConn, int, http.Header, error) {
				if dials.Add(1) == 2 {
					close(started)
					<-ctx.Done()
					close(canceled)
					return nil, 0, nil, ctx.Err()
				}
				return &openAIWSFakeConn{}, 101, nil, nil
			}}
			lease, err := pool.Acquire(t.Context(), req)
			require.NoError(t, err)
			defer lease.Release()
			select {
			case <-started:
			case <-time.After(3 * time.Second):
				t.Fatal("fill did not start")
			}
			ap := pool.getOrCreateAccountPool(req.Account.ID)
			ap.mu.Lock()
			reserved := ap.creating
			changed := ap.changeChannelLocked()
			ap.mu.Unlock()
			require.Equal(t, 1, reserved)
			want := 1
			switch action {
			case "clear":
				pool.ClearAccount(req.Account.ID)
				want = 0
			case "close":
				pool.Close()
			case "release":
				lease.Release()
			case "foreground", "drift":
				req.ForceNewConn = true
				if action == "drift" {
					req.oauthReuseScope = hashOpenAIWSEdgeDialParts("new-scope")
				}
				ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
				defer cancel()
				next, err := pool.Acquire(ctx, req)
				require.NoError(t, err)
				defer next.Release()
				want = 2
			}
			select {
			case <-canceled:
			case <-time.After(3 * time.Second):
				t.Fatal("fill did not observe cancellation")
			}
			select {
			case <-changed:
			case <-time.After(3 * time.Second):
				t.Fatal("topology waiter not notified")
			}
			assertOpenAIWSFillReleased(t, pool, req.Account.ID, want)
			require.Equal(t, 1+max(1, want), int(dials.Load()))
		})
	}
}

type openAIWSFillRepo struct {
	AccountRepository
	current func(context.Context, int64) (*Account, error)
}

func (r openAIWSFillRepo) GetByID(ctx context.Context, id int64) (*Account, error) {
	return r.current(ctx, id)
}

func TestOpenAIWSConnPoolFillRevalidatesAfterAuthLookup(t *testing.T) {
	for _, scenario := range []string{"healthy", "revision", "inactive", "endpoint", "cooldown", "proxy", "canceled", "force_http", "ws_disabled"} {
		t.Run(scenario, func(t *testing.T) {
			pool, req, registry, key := newOpenAIWSFillFixture(t, 3, 3)
			dialer := &openAIWSCountingDialer{}
			pool.setClientDialerForTest(dialer)
			var reads atomic.Int32
			started := make(chan struct{})
			pool.fillService = &OpenAIGatewayService{accountRepo: openAIWSFillRepo{current: func(ctx context.Context, id int64) (*Account, error) {
				i := reads.Add(1)
				a := snapshotOpenAIInferenceAttemptAccount(req.Account)
				if i == 1 {
					close(started)
					switch scenario {
					case "force_http":
						a.Extra = map[string]any{"openai_ws_force_http": true, "responses_websockets_v2_enabled": true}
					case "ws_disabled":
						a.Extra = map[string]any{"responses_websockets_v2_enabled": false}
					case "revision":
						a.Credentials["api_key"] = "rotated"
					case "inactive":
						a.Schedulable = false
					case "endpoint":
						a.Credentials["base_url"] = "https://other.invalid"
					case "proxy":
						a.ProxyID = &id
					case "cooldown":
						for range 2 {
							l, _ := registry.Acquire(ctx, key, time.Now())
							l.Finish(oauthReliabilityEdge403("<html>edge fixture</html>"), time.Now())
						}
					case "canceled":
						<-ctx.Done()
						return nil, ctx.Err()
					}
				}
				return a, nil
			}}}
			lease, err := pool.Acquire(t.Context(), req)
			require.NoError(t, err)
			defer lease.Release()
			select {
			case <-started:
			case <-time.After(3 * time.Second):
				t.Fatal("no account recheck")
			}
			if scenario == "canceled" {
				lease.Release()
			}
			want := 1
			if scenario == "healthy" {
				want = 3
			}
			assertOpenAIWSFillReleased(t, pool, req.Account.ID, want)
			require.Equal(t, want, dialer.DialCount())
			require.Equal(t, max(1, want-1), int(reads.Load()))
		})
	}
}

func TestOpenAIWSConnPoolFillExpiredIsolatedStrikeAllowsNewDemand(t *testing.T) {
	pool, req, registry, key := newOpenAIWSFillFixture(t, 3, 3)
	at := time.Now().Add(-2 * registry.settings.FailureWindow)
	edge, blocked := registry.Acquire(t.Context(), key, at)
	require.False(t, blocked)
	edge.Finish(oauthReliabilityEdge403("<html>edge fixture</html>"), at)
	guard := openAIWSFillGuard{registry: registry, key: key}
	require.False(t, guard.blocked())
	registry.mu.Lock()
	before := *registry.entries[key]
	registry.mu.Unlock()
	require.Equal(t, 1, before.failures, "the guard must not mutate the foreground registry")
	pool.setClientDialerForTest(&openAIWSCountingDialer{})
	lease, err := pool.Acquire(t.Context(), req)
	require.NoError(t, err)
	defer lease.Release()
	assertOpenAIWSFillReleased(t, pool, req.Account.ID, 3)
}

func TestOpenAIWSConnPoolFillRejectsRequestSpecificHeaders(t *testing.T) {
	for _, name := range []string{openAIWSTurnMetadataHeader, openAIWSTurnStateHeader, "X-Ticket", "Cookie", "X-Unknown"} {
		t.Run(name, func(t *testing.T) {
			pool, req, _, _ := newOpenAIWSFillFixture(t, 3, 3)
			dialer := &openAIWSCountingDialer{}
			pool.setClientDialerForTest(dialer)
			req.Headers.Set(name, "request-only")
			lease, err := pool.Acquire(t.Context(), req)
			require.NoError(t, err)
			defer lease.Release()
			assertOpenAIWSFillReleased(t, pool, req.Account.ID, 1)
			require.Equal(t, 1, dialer.DialCount())
			ap := pool.getOrCreateAccountPool(req.Account.ID)
			ap.mu.Lock()
			snapshot := *ap.lastAcquire
			ap.mu.Unlock()
			require.Empty(t, snapshot.Headers)
			require.Nil(t, snapshot.HeadersFactory)
			require.Empty(t, snapshot.Account.Credentials)
		})
	}
}

func TestOpenAIWSConnPoolFillReuseMissClassification(t *testing.T) {
	pool, req, _, _ := newOpenAIWSFillFixture(t, 3, 0)
	pool.setClientDialerForTest(&openAIWSCountingDialer{})
	lease, err := pool.Acquire(t.Context(), req)
	require.NoError(t, err)
	defer lease.Release()
	conn := lease.conn
	match := req.handshakeCompatibility()
	require.Equal(t, "busy", openAIWSConnMismatch(conn, req, match))
	other := req
	other.oauthReuseScope = hashOpenAIWSEdgeDialParts("other-user")
	require.Equal(t, "identity", openAIWSConnMismatch(conn, other, other.handshakeCompatibility()))
	other.reuseModelProtocol = hashOpenAIWSEdgeDialParts("other-model")
	require.Equal(t, "model_protocol", openAIWSConnMismatch(conn, other, other.handshakeCompatibility()))
	other = cloneOpenAIWSAcquireRequest(req)
	other.Headers.Set("Authorization", "Bearer rotated")
	require.Equal(t, "credential_revision", openAIWSConnMismatch(conn, other, other.handshakeCompatibility()))
	other.sessionGeneration++
	require.Equal(t, "stale", openAIWSConnMismatch(conn, other, other.handshakeCompatibility()))
	lease.Release()
	require.Equal(t, "routing_affinity", openAIWSConnMismatch(conn, req, match))
}

func TestOpenAIWSConnPoolFillCodexStandardHeaders(t *testing.T) {
	svc, account, _ := httpBridgeFixture(t, "http://fixture.invalid")
	c, _ := httpBridgeContext("fill-header-proof")
	headers, _, err := svc.buildOpenAIWSHeaders(t.Context(), c, account, "synthetic",
		OpenAIWSProtocolDecision{Transport: OpenAIUpstreamTransportResponsesWebsocketV2}, true, "", "", "", "gpt-5.5", "")
	require.NoError(t, err)
	require.NotEmpty(t, headers.Get("Version"))
	require.True(t, openAIWSFillHeadersAllowed(headers))
	req := openAIWSAcquireRequest{Headers: headers, Account: account, oauthReuseScope: hashOpenAIWSEdgeDialParts("synthetic")}
	original := req.openAIWSFillTarget(req.handshakeCompatibility())
	headers.Set("Version", "future")
	require.NotEqual(t, original, req.openAIWSFillTarget(req.handshakeCompatibility()))
	headers.Set(openAIWSTurnMetadataHeader, "request")
	require.False(t, openAIWSFillHeadersAllowed(headers))
}

func TestOpenAIWSConnPoolFillCloseDuringForegroundAdmission(t *testing.T) {
	pool, req, _, _ := newOpenAIWSFillFixture(t, 2, 2)
	started := make(chan struct{})
	release := make(chan struct{})
	var dials atomic.Int32
	pool.clientDialer = &oauthReliabilityEdgePoolDialer{dial: func(context.Context, http.Header) (openAIWSClientConn, int, http.Header, error) {
		dials.Add(1)
		close(started)
		<-release
		return &openAIWSFakeConn{}, 101, nil, nil
	}}
	result := make(chan error, 1)
	go func() {
		lease, err := pool.Acquire(t.Context(), req)
		if lease != nil {
			lease.Release()
		}
		result <- err
	}()
	<-started
	pool.Close()
	close(release)
	require.ErrorIs(t, <-result, errOpenAIWSConnClosed)
	_, err := pool.Acquire(t.Context(), req)
	require.ErrorIs(t, err, errOpenAIWSConnClosed)
	assertOpenAIWSFillReleased(t, pool, req.Account.ID, 0)
	require.EqualValues(t, 1, dials.Load())
}

func TestOpenAIWSConnPoolFillGuardlessLeaseRecheckedOnLocalDeferral(t *testing.T) {
	pool, req, registry, key := newOpenAIWSFillFixture(t, 3, 0)
	dialer := &openAIWSCountingDialer{}
	pool.setClientDialerForTest(dialer)
	// A healthy socket from an ordinary reconnect has no foreground
	// admission hook, but retains the full handshake compatibility key.
	reconnect := req
	reconnect.BeforeFreshDial = nil
	reconnect.reconnecting = true
	lease, err := pool.Acquire(t.Context(), reconnect)
	require.NoError(t, err)
	lease.Release()
	require.Nil(t, lease.conn.fillGuard.registry)
	for range 2 {
		l, bypass := registry.Acquire(t.Context(), key, time.Now())
		require.False(t, bypass)
		l.Finish(oauthReliabilityEdge403("<html>synthetic</html>"), time.Now())
	}
	req.Headers.Set(openAICodexRoutingHintHeader, "model=fixture;tier=priority")
	// Carry the actual scoped decision, as the production hook does.
	req.BeforeFreshDial = func(ctx context.Context, _ openAIWSFreshDialInfo) (*openAIWSEdgeDialLease, error) {
		var detail OpenAIWSRecoveryDetail
		admission, blocked, _ := registry.acquireForDial(ctx, key, time.Now(), false, &detail)
		if blocked {
			return nil, &openAIWSEdgeBlocked{detail: &detail}
		}
		return admission, nil
	}
	next, err := pool.Acquire(t.Context(), req)
	require.NoError(t, err)
	require.True(t, next.Reused())
	require.Same(t, lease.conn, next.conn)
	next.Release()
	req.ForceNewConn = true
	_, err = pool.Acquire(t.Context(), req)
	require.ErrorIs(t, err, errOpenAIWSEdgeBackoff)
	require.Equal(t, 1, dialer.DialCount())
}

func TestOpenAIWSConnPoolFillRespectsIdleRetention(t *testing.T) {
	pool, req, _, _ := newOpenAIWSFillFixture(t, 8, 0)
	pool.cfg.Gateway.OpenAIWS.MaxIdlePerAccount = 2
	dialer := &openAIWSCountingDialer{}
	pool.setClientDialerForTest(dialer)
	var leases []*openAIWSConnLease
	for range 4 {
		l, err := pool.Acquire(t.Context(), req)
		require.NoError(t, err)
		leases = append(leases, l)
		defer l.Release()
	}
	assertOpenAIWSFillReleased(t, pool, req.Account.ID, len(leases))
	require.Equal(t, len(leases), dialer.DialCount())
	require.Zero(t, pool.SnapshotMetrics().ScaleUpTotal)
}
