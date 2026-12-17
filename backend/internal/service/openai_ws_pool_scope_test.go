//go:build unit

package service

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestOpenAIWSPoolAuthenticatedReuseAcrossCredentialKinds(t *testing.T) {
	agent, encoded := newTestAgentIdentityKey(t)
	for _, tc := range []struct {
		name  string
		kind  string
		agent bool
	}{
		{"api_key", AccountTypeAPIKey, false},
		{"oauth", AccountTypeOAuth, false},
		{"setup_token", AccountTypeSetupToken, false},
		{"agent_identity", AccountTypeOAuth, true},
	} {
		for _, mode := range []string{OpenAIWSIngressModeCtxPool, "http_responses"} {
			t.Run(tc.name+"/"+mode, func(t *testing.T) {
				pool := oauthReliabilityEdgePool(t)
				ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
				defer cancel()
				account := &Account{ID: 9344, Platform: PlatformOpenAI, Type: tc.kind}
				if tc.agent {
					account.Credentials = map[string]any{
						openAIAuthModeCredentialKey: OpenAIAuthModeAgentIdentity,
						"agent_runtime_id":          agent.runtimeID, "task_id": agent.taskID, "agent_private_key": encoded,
					}
				}
				c, _ := httpBridgeContext("synthetic")
				const endpoint = "wss://fixture.invalid/responses"
				scope := func(user, id, group int64, url, proxy, model, protocol string) string {
					c.Set("api_key", &APIKey{ID: id, UserID: user, GroupID: &group})
					return openAIWSOAuthReuseScope(c, account, url, proxy, model, protocol)
				}
				original := scope(1, 2, 3, endpoint, "", "gpt-5.5", mode)
				req := openAIWSAcquireRequest{Account: account, WSURL: endpoint, oauthReuseScope: original, Headers: make(http.Header)}
				if tc.agent {
					s := &OpenAIGatewayService{}
					req.HeadersFactory = func(ctx context.Context, h http.Header) (http.Header, *Account, error) {
						return s.refreshOpenAIWSAuthHeaders(ctx, account, h)
					}
				} else {
					req.Headers.Set("Authorization", "Bearer synthetic")
				}
				var wire http.Header
				pool.clientDialer = &oauthReliabilityEdgePoolDialer{dial: func(_ context.Context, headers http.Header) (openAIWSClientConn, int, http.Header, error) {
					wire = headers
					return &openAIWSFakeConn{}, http.StatusSwitchingProtocols, nil, nil
				}}
				first, err := pool.Acquire(ctx, req)
				require.NoError(t, err)
				id := first.ConnID()
				first.Release()
				require.NotEmpty(t, wire.Get("Authorization"), "pool lookup must preserve wire credentials")

				req.BeforeFreshDial = func(context.Context, openAIWSFreshDialInfo) (*openAIWSEdgeDialLease, error) {
					return nil, errOpenAIWSEdgeBackoff
				}
				deny := func(other openAIWSAcquireRequest) {
					t.Helper()
					other.PreferredConnID, other.ForcePreferredConn = id, true
					lease, err := pool.Acquire(ctx, other)
					require.ErrorIs(t, err, errOpenAIWSPreferredConnUnavailable)
					require.Nil(t, lease)
					other.PreferredConnID, other.ForcePreferredConn = "", false
					lease, err = pool.Acquire(ctx, other)
					require.ErrorIs(t, err, errOpenAIWSEdgeBackoff)
					require.Nil(t, lease)
				}
				otherMode := OpenAIWSIngressModeCtxPool
				if mode == otherMode {
					otherMode = "http_responses"
				}
				for _, other := range []string{
					scope(4, 2, 3, endpoint, "", "gpt-5.5", mode),
					scope(1, 4, 3, endpoint, "", "gpt-5.5", mode),
					scope(1, 2, 4, endpoint, "", "gpt-5.5", mode),
					scope(1, 2, 3, endpoint+"/other", "", "gpt-5.5", mode),
					scope(1, 2, 3, endpoint, "http://proxy.invalid", "gpt-5.5", mode),
					scope(1, 2, 3, endpoint, "", "gpt-5.6", mode),
					scope(1, 2, 3, endpoint, "", "gpt-5.5", otherMode),
					scope(0, 2, 3, endpoint, "", "gpt-5.5", mode),
					scope(1, 0, 3, endpoint, "", "gpt-5.5", mode),
				} {
					r := cloneOpenAIWSAcquireRequest(req)
					r.oauthReuseScope = other
					deny(r)
				}
				if tc.agent {
					_, replacement := newTestAgentIdentityKey(t)
					for field, value := range map[string]string{"agent_runtime_id": "other", "task_id": "other", "agent_private_key": replacement} {
						r := cloneOpenAIWSAcquireRequest(req)
						r.Account = cloneAgentIdentityTestAccount(account)
						r.Account.Credentials[field] = value
						deny(r)
					}
				} else {
					r := cloneOpenAIWSAcquireRequest(req)
					r.Headers.Set("Authorization", "Bearer rotated")
					deny(r)
				}
				req.oauthReuseScope = scope(1, 2, 3, endpoint, "", "gpt-5.5", mode)
				// An admin may update only Extra without rotating the bearer.
				for _, profile := range []string{"rustls", "none", "nodejs24"} {
					r := cloneOpenAIWSAcquireRequest(req)
					r.Account = snapshotOpenAIInferenceAttemptAccount(account)
					r.Account.Extra = map[string]any{"codex_tls_profile": profile}
					r.oauthReuseScope = openAIWSOAuthReuseScope(c, r.Account, endpoint, "", "gpt-5.5", mode)
					if account.UsesOpenAICodexProtocol() && profile != "rustls" {
						deny(r)
					} else {
						require.Equal(t, original, r.oauthReuseScope)
					}
				}
				for _, preferred := range []bool{false, true} {
					req.ForcePreferredConn = preferred
					if preferred {
						req.PreferredConnID = id
					}
					lease, err := pool.Acquire(ctx, req)
					require.NoError(t, err)
					require.True(t, lease.Reused())
					require.Equal(t, id, lease.ConnID())
					lease.Release()
				}
			})
		}
	}
}

func TestOpenAIWSPoolAgentIdentityRejectsMismatchedDialAssertion(t *testing.T) {
	agent, encoded := newTestAgentIdentityKey(t)
	account := &Account{ID: 9345, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Credentials: map[string]any{
		openAIAuthModeCredentialKey: OpenAIAuthModeAgentIdentity,
		"agent_runtime_id":          agent.runtimeID, "task_id": agent.taskID, "agent_private_key": encoded,
	}}
	other, _ := newTestAgentIdentityKey(t)
	foreign, err := buildAgentAssertion(other, time.Now())
	require.NoError(t, err)
	for name, actual := range map[string]string{"other_signer": foreign, "missing": "", "invalid": "AgentAssertion malformed"} {
		t.Run(name, func(t *testing.T) {
			pool := oauthReliabilityEdgePool(t)
			pool.clientDialer = &oauthReliabilityEdgePoolDialer{dial: func(_ context.Context, _ http.Header) (openAIWSClientConn, int, http.Header, error) {
				return &openAIWSFakeConn{}, http.StatusSwitchingProtocols, nil, nil
			}}
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			req := openAIWSAcquireRequest{Account: account, WSURL: "wss://fixture.invalid/responses", oauthReuseScope: "caller", Headers: make(http.Header),
				HeadersFactory: func(_ context.Context, h http.Header) (http.Header, *Account, error) {
					h.Set("Authorization", actual)
					return h, nil, nil
				}}
			lease, err := pool.Acquire(ctx, req)
			require.NoError(t, err)
			req.PreferredConnID, req.ForcePreferredConn = lease.ConnID(), true
			lease.Release()
			next, err := pool.Acquire(ctx, req)
			require.ErrorIs(t, err, errOpenAIWSPreferredConnUnavailable)
			require.Nil(t, next)
		})
	}
}

func TestOpenAIWSPoolMissingCallerCannotShareAnonymousScope(t *testing.T) {
	account := &Account{ID: 9346, Platform: PlatformOpenAI, Type: AccountTypeAPIKey}
	c, _ := httpBridgeContext("synthetic")
	for _, key := range []*APIKey{nil, {ID: 2}, {UserID: 1}} {
		c.Set("api_key", key)
		scope := func() string {
			return openAIWSOAuthReuseScope(c, account, "wss://fixture.invalid/responses", "", "gpt-5.5", OpenAIWSIngressModeCtxPool)
		}
		require.NotEmpty(t, scope())
		require.NotEqual(t, scope(), scope())
	}
}

func TestOpenAIWSPoolUsesFactoryCredentialVersionWithUnchangedBearer(t *testing.T) {
	pool := oauthReliabilityEdgePool(t)
	dialer := &openAIWSQueueDialer{conns: []openAIWSClientConn{&openAIWSCaptureConn{}}}
	pool.setClientDialerForTest(dialer)
	original := newOpenAIOAuthNamespaceTestAccount()
	original.Credentials["chatgpt_user_id"] = "model-user"
	current := snapshotOAuthRefreshAccount(original)
	current.Credentials["refresh_token"] = "new-refresh-token"
	req := openAIWSAcquireRequest{
		Account: original, WSURL: "wss://fixture.invalid/responses", oauthReuseScope: "caller",
		Headers: http.Header{"Authorization": {"Bearer " + original.GetOpenAIAccessToken()}},
		HeadersFactory: func(_ context.Context, headers http.Header) (http.Header, *Account, error) {
			return headers, current, nil
		},
		captureUnauthorizedAttempt: &openAIWSUnauthorizedAttemptCapture{resolve: func(context.Context, *Account, http.Header) *Account {
			return snapshotOpenAIInferenceAttemptAccount(original)
		}},
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	first, err := pool.Acquire(ctx, req)
	require.NoError(t, err)
	require.Equal(t, openAIWSModelAttemptDigest(current), first.conn.modelAttempt)
	req.PreferredConnID, req.ForcePreferredConn = first.ConnID(), true
	first.Release()

	req.HeadersFactory, req.captureUnauthorizedAttempt = nil, nil
	stale, err := pool.Acquire(ctx, req)
	require.ErrorIs(t, err, errOpenAIWSPreferredConnUnavailable)
	require.Nil(t, stale)
	req.Account = current
	next, err := pool.Acquire(ctx, req)
	require.NoError(t, err)
	defer next.Release()
	require.True(t, next.Reused())
	require.Equal(t, req.PreferredConnID, next.ConnID())
	require.Equal(t, 1, dialer.DialCount())
}
