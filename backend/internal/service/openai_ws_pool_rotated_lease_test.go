//go:build unit

package service

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
)

// A local deferral permits a second checkout ignoring only the routing hint.
// Authentication may have observed a newer credential since the initial miss.
// A confirmation or cooldown for that revision cannot authorize either an old
// socket or a fallback using the request's original credentials.
func TestOpenAIWSConnPoolRotatedCredentialDeferral(t *testing.T) {
	for _, mode := range []string{"http_responses", OpenAIWSIngressModeCtxPool} {
		for _, cause := range []string{OpenAIWSEdgeCooldown, OpenAIWSEdgeConfirmationPending} {
			for _, change := range []string{"unchanged", "refresh_only", "access_and_refresh"} {
				// Native ingress bypasses edge admission when its initial bearer
				// changes. Its fresh-dial control is exercised below.
				if mode == OpenAIWSIngressModeCtxPool && change == "access_and_refresh" {
					continue
				}
				t.Run(mode+"/"+cause+"/"+change+"/other_hint", func(t *testing.T) {
					testOpenAIWSRotatedLease(t, mode, cause, change, true)
				})
				if change != "unchanged" {
					t.Run(mode+"/"+cause+"/"+change+"/empty_pool", func(t *testing.T) {
						testOpenAIWSRotatedLease(t, mode, cause, change, false)
					})
				}
			}
		}
		for _, change := range []string{"refresh_only", "access_and_refresh"} {
			t.Run(mode+"/healthy/"+change, func(t *testing.T) {
				testOpenAIWSRotatedLease(t, mode, "", change, true)
			})
		}
	}
}

func testOpenAIWSRotatedLease(t *testing.T, mode, cause, change string, seedIdle bool) {
	t.Helper()
	const model = "gpt-5.5"
	native := mode == OpenAIWSIngressModeCtxPool
	cfg := &config.Config{}
	cfg.Gateway.OpenAIWS.MaxConnsPerAccount = 3
	cfg.Gateway.OpenAIWS.MaxIdlePerAccount = 3
	cfg.Gateway.OpenAIWS.PoolTargetUtilization = 1
	cfg.Gateway.OpenAIWS.SessionDisableEnabled = true
	cfg.Gateway.OpenAIWS.AdaptiveHTTPEnabled = true
	pool := newOpenAIWSConnPool(cfg)
	defer pool.Close()
	// The real registry accepts only built-in transport fingerprints. Keep
	// that dialer for fingerprinting only. All actual dials go to the fake.
	fingerprint := pool.clientDialer
	dialer := &openAIWSCountingDialer{}
	pool.setClientDialerForTest(dialer)

	selected := &Account{
		ID: 9207, Platform: PlatformOpenAI, Type: AccountTypeOAuth,
		Status: StatusActive, Schedulable: true, Concurrency: 3,
		Credentials: map[string]any{
			"chatgpt_account_id": "workspace-fixture", "chatgpt_user_id": "user-fixture",
			"access_token": "synthetic-access-a", "refresh_token": "synthetic-refresh-a",
		},
	}
	latest := snapshotOpenAIInferenceAttemptAccount(selected)
	if change != "unchanged" {
		latest.Credentials["refresh_token"] = "synthetic-refresh-b"
	}
	if change == "access_and_refresh" {
		latest.Credentials["access_token"] = "synthetic-access-b"
	}
	require.True(t, sameOpenAIOAuthOwner(selected, latest))
	require.True(t, sameOpenAIModelAttemptRoute(selected, latest))
	require.Equal(t, change == "unchanged", openAICredentialAttemptDigest(selected) == openAICredentialAttemptDigest(latest))
	reads := 0
	repo := openAIWSFillRepo{current: func(_ context.Context, id int64) (*Account, error) {
		reads++
		require.Equal(t, selected.ID, id)
		return snapshotOpenAIInferenceAttemptAccount(latest), nil
	}}
	svc := &OpenAIGatewayService{cfg: cfg, accountRepo: repo, openAITokenProvider: NewOpenAITokenProvider(repo, nil, nil)}
	c, _ := httpBridgeContext("rotated-lease")
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	ctx = (&OpenAIRecoveryBudget{}).Bind(ctx)
	if native {
		SetOpenAIClientTransport(c, OpenAIClientTransportWS)
		ctx = withOpenAIWSEdgeWait(ctx, svc, nil, []byte(nativeEdgeRequest))
	} else {
		ctx = withOpenAIWSEdgeHTTPWait(ctx, time.Time{})
	}
	c.Request = c.Request.WithContext(ctx)
	req := openAIWSAcquireRequest{
		Account: selected, WSURL: "wss://fixture.invalid/responses", Headers: make(http.Header),
		httpOrigin: !native, safeHTTPConfirmation: !native, adaptiveEligible: !native,
		reuseModelProtocol: hashOpenAIWSEdgeDialParts(model, mode),
	}
	req.oauthReuseScope = openAIWSOAuthReuseScope(c, selected, req.WSURL, "", model, mode)
	req.Headers.Set("Authorization", "Bearer "+selected.GetOpenAIAccessToken())
	req.Headers.Set("Chatgpt-Account-Id", selected.GetChatGPTAccountID())
	req.Headers.Set(openAICodexRoutingHintHeader, "model="+model+";tier=priority")
	var old *openAIWSConn
	if seedIdle {
		// A reconnect can leave a transparent, healthy socket without an
		// edge guard. Only the hint differs, so the first scan must miss.
		seed := cloneOpenAIWSAcquireRequest(req)
		seed.reconnecting = true
		seed.safeHTTPConfirmation, seed.adaptiveEligible = false, false
		seed.Headers.Set(openAICodexRoutingHintHeader, "model="+model)
		idle, err := pool.Acquire(ctx, seed)
		require.NoError(t, err)
		old = idle.conn
		idle.Release()
		require.Nil(t, old.fillGuard.registry)
		require.False(t, old.isLeased())
		require.True(t, old.matchesHandshakeCompatibility(req.handshakeCompatibility()))
		require.False(t, old.matchesRoutingAffinity(normalizeOpenAIWSRoutingAffinity(req.Headers)))
		require.Equal(t, 1, dialer.DialCount())
	}
	before := dialer.DialCount()

	hookFor := func(headers http.Header) openAIWSFreshDialHook {
		if native {
			return svc.nativeOpenAIWSEdgeDialHook(c, model, mode, headers)
		}
		return svc.openAIWSEdgeDialHook(getAPIKeyFromContext(c), model, true)
	}
	// The other request that hit the edge selected B from the outset.
	// Seed its real key using B in both the selection and the dial result.
	current := cloneOpenAIWSAcquireRequest(req)
	current.Account = latest
	current.Headers.Set("Authorization", "Bearer "+latest.GetOpenAIAccessToken())
	require.Equal(t, req.oauthReuseScope, openAIWSOAuthReuseScope(c, latest, current.WSURL, "", model, mode))
	if cause != "" {
		arm := hookFor(current.Headers)
		info := openAIWSFreshDialInfo{Request: current, Headers: current.Headers, credentialOwner: latest, Config: cfg, Dialer: fingerprint}
		first, err := arm(ctx, info)
		require.NoError(t, err)
		require.NotNil(t, first)
		first.Finish(oauthReliabilityEdge403("<html>synthetic</html>"), time.Now())
		require.True(t, first.observed)
		confirm, err := arm(ctx, info)
		require.NoError(t, err)
		require.NotNil(t, confirm)
		require.True(t, confirm.confirm)
		require.Equal(t, first.key, confirm.key)
		if cause == OpenAIWSEdgeCooldown {
			confirm.Finish(oauthReliabilityEdge403("<html>synthetic</html>"), time.Now())
			require.True(t, confirm.tripped)
			require.Greater(t, time.Until(confirm.blockedUntil), openAIWSEdgeWaitLimit)
		} else {
			defer func() { confirm.Finish(nil, time.Now()) }()
		}
	}

	req.HeadersFactory = func(ctx context.Context, h http.Header) (http.Header, *Account, error) {
		return svc.refreshOpenAIWSAuthHeaders(ctx, selected, h)
	}
	actualHook := hookFor(req.Headers)
	admissions := 0
	req.BeforeFreshDial = func(ctx context.Context, info openAIWSFreshDialInfo) (*openAIWSEdgeDialLease, error) {
		admissions++
		require.NotNil(t, info.credentialOwner)
		require.Equal(t, openAICredentialAttemptDigest(latest), openAICredentialAttemptDigest(info.credentialOwner))
		require.True(t, openAIInferenceBearerMatches(latest, info.Headers))
		require.Equal(t, current.handshakeCompatibility(), info.Request.compatibilityAtDial(info.credentialOwner, info.Headers))
		info.Dialer = fingerprint
		return actualHook(ctx, info)
	}
	got, err := svc.acquireOpenAIWSWithAuthRecovery(ctx, pool, &req)
	if got != nil {
		defer got.Release()
	}
	require.NoError(t, ctx.Err())
	require.Equal(t, 1, reads, "the fresh checkout must reload credentials")
	require.Equal(t, 1, admissions, "the initial pass must miss the idle socket")
	switch {
	case cause == "":
		require.NoError(t, err)
		require.NotNil(t, got)
		require.False(t, got.Reused())
		require.Equal(t, before+1, dialer.DialCount())
		require.True(t, got.conn.matchesHandshakeCompatibility(current.handshakeCompatibility()))
		require.False(t, got.conn.matchesHandshakeCompatibility(req.handshakeCompatibility()))
	case change == "unchanged":
		require.NoError(t, err)
		require.NotNil(t, got)
		require.True(t, got.Reused())
		require.Same(t, old, got.conn)
		require.Equal(t, before, dialer.DialCount())
	default:
		require.Equal(t, before, dialer.DialCount(), "a deferred checkout cannot dial")
		require.Nil(t, got, "must not lease the original revision on a second scan")
		require.NotErrorIs(t, err, errOpenAIWSEdgeBackoff, "the native bridge must stay closed")
		var denied *UpstreamFailoverError
		require.ErrorAs(t, err, &denied)
		require.Equal(t, OpenAIWSEdgeForbiddenReason, denied.Reason)
		require.NotNil(t, denied.WSRecovery)
		require.Equal(t, cause, denied.WSRecovery.Cause)
		require.Equal(t, "account_ineligible", denied.WSRecovery.BridgeDenied)
		require.False(t, openAIWSSessionFallbackActionFor(openAIWSSessionFallbackReason(err)).fallbackHTTP)
		if !native {
			require.Equal(t, NextAccountStop, denied.NextAccountAction)
			require.Equal(t, http.StatusServiceUnavailable, denied.ClientStatusCode)
		}
	}
}
