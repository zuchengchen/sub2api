//go:build unit

package service

import (
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestOpenAIWSEdgeEffectiveGroupIsolation(t *testing.T) {
	svc := &OpenAIGatewayService{}
	account := &Account{ID: 9207, Platform: PlatformOpenAI, Type: AccountTypeOAuth}
	info := openAIWSFreshDialInfo{
		Request: openAIWSAcquireRequest{Account: account, WSURL: "wss://fixture.invalid/responses"},
		Headers: http.Header{"Authorization": {"Bearer synthetic"}},
		Dialer:  newDefaultOpenAIWSClientDialer(),
	}
	const model = "model-fixture"
	scope := func(key *APIKey) string {
		c, _ := httpBridgeContext("test-group")
		c.Set("api_key", key)
		return openAIWSOAuthReuseScope(c, account, info.Request.WSURL, "", model, "http_responses")
	}
	first, second, zero, negative := int64(37), int64(38), int64(0), int64(-1)
	key := func(id *int64, group *Group) *APIKey {
		return &APIKey{ID: 22, UserID: 11, GroupID: id, Group: group}
	}
	// The original dial, a hydrated auth snapshot, and a group-only caller
	// must all see the same cooldown and socket identity.
	grouped := key(&first, nil)
	hydrated := key(&first, &Group{ID: first})
	objectOnly := key(nil, &Group{ID: first})
	want := scope(grouped)
	require.Equal(t, want, scope(hydrated))
	require.Equal(t, want, scope(objectOnly))
	for i, k := range []*APIKey{grouped, hydrated} {
		// Per-turn identifiers alone must not split the authenticated scope.
		if i == 1 {
			info.Headers.Set("Session-Id", "session-b")
			info.Headers.Set("X-Client-Request-Id", "request-b")
		}
		hook := svc.openAIWSEdgeDialHook(k, model, true)
		require.NotNil(t, hook)
		lease, err := hook(t.Context(), info)
		require.NoError(t, err)
		require.NotNil(t, lease)
		lease.Finish(oauthReliabilityEdge403("<html>fixture</html>"), time.Now())
	}
	hook := svc.openAIWSEdgeDialHook(objectOnly, model, true)
	require.NotNil(t, hook)
	lease, err := hook(t.Context(), info)
	require.Nil(t, lease)
	require.ErrorIs(t, err, errOpenAIWSEdgeBackoff)

	ungrouped := key(nil, nil)
	other := key(nil, &Group{ID: second})
	require.NotEqual(t, scope(ungrouped), scope(other))
	for _, k := range []*APIKey{ungrouped, other} {
		require.NotEqual(t, want, scope(k))
		firstScope := scope(k)
		require.Equal(t, firstScope, scope(k))
		hook := svc.openAIWSEdgeDialHook(k, model, true)
		require.NotNil(t, hook)
		lease, err := hook(t.Context(), info)
		require.NoError(t, err)
		require.NotNil(t, lease)
		require.NotNil(t, lease.registry)
		lease.Finish(nil, time.Now())
	}
	for _, k := range []*APIKey{
		key(&first, &Group{ID: second}), key(&zero, nil), key(&negative, nil),
		key(nil, &Group{}), key(nil, &Group{ID: negative}), key(&first, &Group{}),
	} {
		require.Nil(t, svc.openAIWSEdgeDialHook(k, model, true))
		private := scope(k)
		require.NotEqual(t, private, scope(k), "ambiguous group must receive a private socket")
	}
}

func TestOpenAIWSEdgeHTTPBackoffAttribution(t *testing.T) {
	registry := newOpenAIWSEdgeBackoff(openAIWSEdgeBackoffSettings{})
	key := openAIWSEdgeBackoffKey{7}
	now := time.Now()
	acquire := func() *openAIWSEdgeDialLease {
		lease, bypass := registry.Acquire(t.Context(), key, now)
		require.False(t, bypass)
		require.NotNil(t, lease)
		return lease
	}
	reject := func(lease *openAIWSEdgeDialLease, state string) {
		t.Helper()
		dial := oauthReliabilityEdge403("<html>fixture</html>").(*openAIWSDialError)
		dial.ResponseHeaders.Set("Retry-After", "5")
		lease.Finish(dial, now)
		dial.setHTTPEdgeRecovery(lease)
		require.NotNil(t, dial.edgeRecovery)
		require.Equal(t, state, dial.edgeRecovery.HTTPBackoff)
		require.Empty(t, dial.edgeRecovery.BridgeDenied)
		require.Equal(t, lease != nil && lease.probe, dial.edgeRecovery.Probe)
		require.Zero(t, dial.edgeRecovery.RetryAfterSeconds(now))
		require.False(t, dial.edgeBackoffActivated)
		require.Equal(t, "5", dial.ResponseHeaders.Get("Retry-After"))
		raw := marshalOpsUpstreamErrors([]*OpsUpstreamErrorEvent{{WSRecovery: dial.edgeRecovery}})
		require.NotNil(t, raw)
		require.Contains(t, *raw, `"http_backoff":"`+state+`"`)
		require.NotContains(t, *raw, "bridge_denied")
	}
	reject(nil, "unscoped")
	// All three dials were already in flight when the first rejection arrived.
	first, confirming, late := acquire(), acquire(), acquire()
	reject(first, "observed")
	reject(confirming, "cooldown_started")
	reject(late, "ignored")
	now = confirming.blockedUntil
	probe := acquire()
	require.True(t, probe.probe)
	reject(probe, "cooldown_started")
	structured := oauthReliabilityStructured403().(*openAIWSDialError)
	structured.setHTTPEdgeRecovery(nil)
	require.Nil(t, structured.edgeRecovery)
	native := oauthReliabilityEdge403("<html>fixture</html>").(*openAIWSDialError)
	native.setEdgeRecovery(nil)
	require.Equal(t, "unscoped", native.edgeRecovery.BridgeDenied)
	require.Empty(t, native.edgeRecovery.HTTPBackoff)
}
