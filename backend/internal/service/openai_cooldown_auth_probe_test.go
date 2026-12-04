//go:build unit

package service

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func newOpenAICooldownAuthProbeFixture() (*Account, *openAIInferenceUnauthorizedHTTPRepo, *openAIRecoveryExecutor, *OpenAIGatewayService) {
	account, repo, executor, svc := newOpenAIInferenceUnauthorizedHTTPFixture()
	limitedAt := time.Now().Add(-time.Minute)
	resetAt := limitedAt.Add(time.Hour)
	account.RateLimitedAt = &limitedAt
	account.RateLimitResetAt = &resetAt
	repo.account = snapshotOAuthRefreshAccount(account)
	return account, repo, executor, svc
}

func TestOpenAICooldownAuthProbeHandlesFinalResponses(t *testing.T) {
	for _, tc := range []struct {
		name               string
		statuses           []int
		noRefreshToken     bool
		changeRefreshToken bool
		changeProxy        bool
		wantRefreshes      int32
		wantStateChecks    int
		wantError          bool
	}{
		{name: "final upstream 401", statuses: []int{401, 401, 401}, wantRefreshes: 1, wantStateChecks: 1, wantError: true},
		{name: "final upstream 401 without refresh token", statuses: []int{401}, noRefreshToken: true, wantStateChecks: 1, wantError: true},
		{name: "OAuth recovers on final replay", statuses: []int{401, 401, 200}, wantRefreshes: 1},
		{name: "genuine 429", statuses: []int{429}},
		{name: "late 401 for previous credential version", statuses: []int{401, 401, 401}, changeRefreshToken: true, wantRefreshes: 1, wantStateChecks: 1},
		{name: "late 401 through previous proxy endpoint", statuses: []int{401, 401, 401}, changeProxy: true, wantRefreshes: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			account, repo, executor, svc := newOpenAICooldownAuthProbeFixture()
			account.Proxy = &Proxy{ID: 1, Protocol: "http", Host: "localhost", Port: 8081, Status: StatusActive}
			account.ProxyID = &account.Proxy.ID
			if tc.noRefreshToken {
				delete(account.Credentials, "refresh_token")
			}
			repo.account = snapshotOAuthRefreshAccount(account)

			calls := 0
			svc.httpUpstream = &openAIRecoveryUpstream{do: func(req *http.Request, proxyURL string, id int64, _ int) (*http.Response, error) {
				require.Equal(t, account.ID, id)
				require.Equal(t, account.Proxy.URL(), proxyURL)
				require.Equal(t, http.MethodPost, req.Method)
				require.Equal(t, chatgptCodexURL, req.URL.String())
				require.Equal(t, account.GetChatGPTAccountID(), req.Header.Get("chatgpt-account-id"))
				require.Less(t, calls, len(tc.statuses))
				wantBearer := "Bearer rejected-access"
				if calls == 2 {
					wantBearer = "Bearer repaired-access"
				}
				require.Equal(t, wantBearer, req.Header.Get("Authorization"))
				body, err := io.ReadAll(req.Body)
				require.NoError(t, req.Body.Close())
				require.NoError(t, err)
				require.Equal(t, openAIAccessProbeModel, gjson.GetBytes(body, "model").String())
				require.Equal(t, "low", gjson.GetBytes(body, "reasoning.effort").String())
				require.True(t, gjson.GetBytes(body, "stream").Bool())
				require.Equal(t, gjson.False, gjson.GetBytes(body, "store").Type)
				require.Contains(t, string(body), "Reply only with OK.")
				require.Zero(t, repo.setError, "attempts must finish before the account is marked")

				status := tc.statuses[calls]
				calls++
				if tc.changeRefreshToken && calls == len(tc.statuses) {
					current, err := repo.GetByID(ctx, id)
					require.NoError(t, err)
					// A concurrent reauthorization can replace the refresh token
					// even if the access token stays the same.
					current.Credentials["refresh_token"] = "reauthorized-refresh"
					require.NoError(t, repo.UpdateCredentials(ctx, id, current.Credentials))
				}
				if tc.changeProxy && calls == len(tc.statuses) {
					proxy := *account.Proxy
					proxy.Port++
					repo.mu.Lock()
					repo.account.Proxy = &proxy
					repo.mu.Unlock()
				}
				var responseBody string
				switch status {
				case http.StatusUnauthorized:
					responseBody = `{"error":{"code":"token_revoked","message":"sensitive test message"}}`
				case http.StatusTooManyRequests:
					responseBody = `{"error":{"code":"rate_limit_exceeded"}}`
				default:
					responseBody = "data: {\"type\":\"response.completed\"}\n\n"
				}
				return &http.Response{
					Request: req, StatusCode: status, Body: io.NopCloser(strings.NewReader(responseBody)),
					Header: http.Header{"Retry-After": {"1"}},
				}, nil
			}}

			svc.probeOpenAICooldownAuth(ctx, account.ID)

			require.Equal(t, len(tc.statuses), calls)
			require.Equal(t, tc.wantRefreshes, executor.calls.Load())
			require.Len(t, repo.stateChecks, tc.wantStateChecks)
			current, err := repo.GetByID(ctx, account.ID)
			require.NoError(t, err)
			require.Equal(t, account.RateLimitedAt, current.RateLimitedAt)
			require.Equal(t, account.RateLimitResetAt, current.RateLimitResetAt)
			if tc.wantError {
				require.Equal(t, 1, repo.setError)
				require.Equal(t, StatusError, current.Status)
				require.False(t, current.Schedulable)
				require.Equal(t, "OpenAI upstream authentication failed (401): token_revoked", current.ErrorMessage)
				return
			}
			require.Zero(t, repo.setError)
			require.Equal(t, StatusActive, current.Status)
			require.True(t, current.Schedulable)
			if tc.wantRefreshes != 0 {
				require.Equal(t, "repaired-access", current.GetOpenAIAccessToken())
			}
			if tc.changeRefreshToken {
				require.Equal(t, "reauthorized-refresh", current.GetOpenAIRefreshToken())
			}
			if tc.changeRefreshToken || tc.changeProxy {
				require.Nil(t, svc.openAITokenProvider.refreshAPI.openAIRefreshFailure(current))
			}
		})
	}
}

func TestOpenAICooldownAuthProbeSkipsUnverifiedRoutes(t *testing.T) {
	for _, tc := range []struct {
		name      string
		setup     func(*Account, *OpenAIGatewayService)
		result    func(*http.Request) *http.Request
		wantSends int
	}{
		{
			name: "missing configured proxy",
			setup: func(account *Account, _ *OpenAIGatewayService) {
				proxyID := int64(1)
				account.ProxyID = &proxyID
			},
		},
		{
			name: "plugin route",
			setup: func(_ *Account, svc *OpenAIGatewayService) {
				svc.pluginManager = &PluginManager{}
				svc.pluginManager.route.Store(&pluginRoute{rolloutPercent: 100})
			},
		},
		{name: "unattributed response", wantSends: 1},
		{
			name: "redirected response", wantSends: 1,
			result: func(req *http.Request) *http.Request {
				redirected := req.Clone(req.Context())
				redirected.URL.Path = "/unrelated"
				return redirected
			},
		},
		{
			name: "ambiguous authorization", wantSends: 1,
			result: func(req *http.Request) *http.Request {
				ambiguous := req.Clone(req.Context())
				ambiguous.Header["authorization"] = []string{"Bearer unrelated-credential"}
				return ambiguous
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			account, repo, executor, svc := newOpenAICooldownAuthProbeFixture()
			if tc.setup != nil {
				tc.setup(account, svc)
				repo.account = snapshotOAuthRefreshAccount(account)
			}
			calls := 0
			svc.httpUpstream = &openAIRecoveryUpstream{do: func(req *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
				calls++
				var final *http.Request
				if tc.result != nil {
					final = tc.result(req)
				}
				return &http.Response{Request: final, StatusCode: http.StatusUnauthorized, Body: http.NoBody}, nil
			}}

			svc.probeOpenAICooldownAuth(context.Background(), account.ID)

			require.Equal(t, tc.wantSends, calls)
			require.Zero(t, executor.calls.Load())
			require.Empty(t, repo.stateChecks)
		})
	}
}

func TestOpenAICooldownAuthProbeDoesNotReplayThroughPreviousProxy(t *testing.T) {
	account, repo, executor, svc := newOpenAICooldownAuthProbeFixture()
	calls := 0
	svc.httpUpstream = &openAIRecoveryUpstream{do: func(req *http.Request, proxyURL string, _ int64, _ int) (*http.Response, error) {
		require.Empty(t, proxyURL)
		calls++
		proxy := &Proxy{ID: 24, Protocol: "http", Host: "localhost", Port: 8081, Status: StatusActive}
		repo.mu.Lock()
		repo.account.ProxyID = &proxy.ID
		repo.account.Proxy = proxy
		repo.mu.Unlock()
		return &http.Response{Request: req, StatusCode: http.StatusUnauthorized, Body: http.NoBody}, nil
	}}

	svc.probeOpenAICooldownAuth(context.Background(), account.ID)

	require.Equal(t, 1, calls)
	require.Zero(t, executor.calls.Load())
	require.Empty(t, repo.stateChecks)
}

func TestOpenAICooldownAuthProbeDoesNotRefreshIfProxyLookupFails(t *testing.T) {
	account, _, _, _ := newOpenAICooldownAuthProbeFixture()
	proxyID := int64(24)
	account.ProxyID = &proxyID
	route := openAICooldownAuthProbeRoute{proxyID: proxyID, proxyURL: "http://localhost:8081"}
	ctx := context.WithValue(context.Background(), openAICooldownAuthProbeKey{}, route)

	_, err := (&OpenAIOAuthService{}).RefreshAccountToken(ctx, account)

	require.ErrorContains(t, err, "proxy changed before token refresh")
}
