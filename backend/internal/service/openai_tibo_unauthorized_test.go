//go:build unit

package service

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestOpenAITiboProbeRecords401WithoutChangingVerdict(t *testing.T) {
	account, repo, executor, gateway := newOpenAIInferenceUnauthorizedHTTPFixture()
	account.Proxy = &Proxy{ID: 1, Protocol: "http", Host: "localhost", Port: 8080}
	account.ProxyID = &account.Proxy.ID
	repo.account = snapshotOAuthRefreshAccount(account)
	gateway.tiboRouteDisabled = false
	calls := 0
	const upstreamError = `{"error":{"code":"token_revoked","message":"sensitive provider message"}}`
	body := &openAIRecoveryBody{Reader: strings.NewReader(upstreamError)}
	gateway.httpUpstream = &openAIRecoveryUpstream{do: func(req *http.Request, proxy string, id int64, _ int) (*http.Response, error) {
		calls++
		require.Equal(t, account.ID, id)
		require.Equal(t, account.Proxy.URL(), proxy)
		require.Equal(t, "Bearer rejected-access", req.Header.Get("Authorization"))
		return &http.Response{Request: req, StatusCode: http.StatusUnauthorized, Body: body}, nil
	}}

	ctx := context.Background()
	state := gateway.openAITiboAccountState(account.ID)
	state.http.verdict = openAITiboHealthy
	gateway.runOpenAITiboProbe(ctx, state, openAITiboRouteHTTP, account, false)

	require.Equal(t, 1, calls)
	require.True(t, body.closed)
	require.Zero(t, executor.calls.Load())
	require.Equal(t, http.StatusUnauthorized, state.http.lastSample.status)
	require.Equal(t, openAITiboUnknown, state.http.lastSample.verdict)
	require.Equal(t, openAITiboHealthy, state.http.verdict)
	require.Len(t, repo.stateChecks, 1)
	current, err := repo.GetByID(ctx, account.ID)
	require.NoError(t, err)
	require.Equal(t, StatusError, current.Status)
	require.False(t, current.Schedulable)
	require.True(t, gateway.isOpenAIAccountRuntimeBlocked(account))
	require.Equal(t, "OpenAI upstream authentication failed (401): token_revoked", current.ErrorMessage)
}

func TestOpenAITiboProbe401UsesCredentialFromSentRequest(t *testing.T) {
	for _, tc := range []struct {
		name        string
		changeFinal func(*http.Request)
		changeRow   func(*Account)
		noRequest   bool
		canceled    bool
		wantError   bool
	}{
		{name: "bare upstream 401", wantError: true},
		{name: "redirected response", changeFinal: func(req *http.Request) { req.URL.Path = "/different" }},
		{name: "other host", changeFinal: func(req *http.Request) { req.Host = "other.example" }},
		{name: "other workspace", changeFinal: func(req *http.Request) { req.Header.Set("Chatgpt-Account-Id", "other") }},
		{name: "other bearer", changeFinal: func(req *http.Request) { req.Header.Set("Authorization", "Bearer other") }},
		{name: "ambiguous bearer", changeFinal: func(req *http.Request) { req.Header["authorization"] = []string{"Bearer other"} }},
		{name: "missing final request", noRequest: true},
		{name: "probe canceled", canceled: true},
		{name: "refresh token rotated while probe ran", changeRow: func(account *Account) {
			account.Credentials["refresh_token"] = "replacement-refresh"
		}},
		{name: "proxy endpoint changed while probe ran", changeRow: func(account *Account) {
			proxy := *account.Proxy
			proxy.Port++
			account.Proxy = &proxy
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			account, repo, _, gateway := newOpenAIInferenceUnauthorizedHTTPFixture()
			account.Proxy = &Proxy{ID: 2, Protocol: "http", Host: "localhost", Port: 8081}
			account.ProxyID = &account.Proxy.ID
			repo.account = snapshotOAuthRefreshAccount(account)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			gateway.httpUpstream = &openAIRecoveryUpstream{do: func(req *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
				final := req.Clone(req.Context())
				if tc.noRequest {
					final = nil
				}
				if tc.changeFinal != nil {
					tc.changeFinal(final)
				}
				if tc.changeRow != nil {
					repo.mu.Lock()
					tc.changeRow(repo.account)
					repo.mu.Unlock()
				}
				if tc.canceled {
					cancel()
				}
				return &http.Response{Request: final, StatusCode: http.StatusUnauthorized}, nil
			}}
			sample := gateway.probeOpenAITiboHTTP(ctx, account)
			require.Equal(t, http.StatusUnauthorized, sample.status)
			require.Equal(t, openAITiboUnknown, sample.verdict)
			current, err := repo.GetByID(ctx, account.ID)
			require.NoError(t, err)
			if tc.wantError {
				require.Equal(t, StatusError, current.Status)
				require.False(t, current.Schedulable)
				require.Equal(t, "OpenAI upstream authentication failed (401)", current.ErrorMessage)
				return
			}
			require.True(t, current.IsSchedulable())
			require.Empty(t, current.ErrorMessage)
			require.False(t, gateway.isOpenAIAccountRuntimeBlocked(account))
		})
	}
}

func TestOpenAITiboAPIKeyProbe401DistinguishesRouteError(t *testing.T) {
	for _, tc := range []struct {
		code      string
		wantError bool
	}{
		{code: "invalid_api_key", wantError: true},
		{code: "model_not_found"},
		{code: "unsupported_model"},
		{code: "insufficient_scope"},
	} {
		t.Run(tc.code, func(t *testing.T) {
			account, repo, _, gateway := newOpenAIInferenceUnauthorizedHTTPFixture()
			account.Type = AccountTypeAPIKey
			account.Credentials = map[string]any{"base_url": "https://compatible.example", "api_key": "test-key"}
			repo.account = snapshotOAuthRefreshAccount(account)
			gateway.httpUpstream = &openAIRecoveryUpstream{do: func(req *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
				require.Equal(t, "https://compatible.example/v1/responses", req.URL.String())
				require.Equal(t, "Bearer test-key", req.Header.Get("Authorization"))
				body := io.NopCloser(strings.NewReader(`{"error":{"code":"` + tc.code + `"}}`))
				return &http.Response{Request: req, StatusCode: http.StatusUnauthorized, Body: body}, nil
			}}
			sample := gateway.probeOpenAITiboHTTP(context.Background(), account)
			require.Equal(t, http.StatusUnauthorized, sample.status)
			require.Equal(t, openAITiboUnknown, sample.verdict)
			require.Equal(t, tc.wantError, repo.account.Status == StatusError)
			require.Equal(t, !tc.wantError, repo.account.Schedulable)
		})
	}
}

func TestOpenAITiboAgentIdentityKeepsRecoverableTaskSchedulable(t *testing.T) {
	account, repo, _, gateway := newOpenAIInferenceUnauthorizedHTTPFixture()
	key, encoded := newTestAgentIdentityKey(t)
	account.Credentials[openAIAuthModeCredentialKey] = OpenAIAuthModeAgentIdentity
	account.Credentials["agent_runtime_id"] = key.runtimeID
	account.Credentials["agent_private_key"] = encoded
	account.Credentials["task_id"] = key.taskID
	repo.account = snapshotOAuthRefreshAccount(account)
	gateway.httpUpstream = &openAIRecoveryUpstream{do: func(req *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
		require.True(t, strings.HasPrefix(req.Header.Get("Authorization"), "AgentAssertion "))
		body := io.NopCloser(strings.NewReader(`{"error":{"code":"task_expired"}}`))
		return &http.Response{Request: req, StatusCode: http.StatusUnauthorized, Body: body}, nil
	}}

	sample := gateway.probeOpenAITiboHTTP(context.Background(), account)
	require.Equal(t, http.StatusUnauthorized, sample.status)
	require.Equal(t, openAITiboUnknown, sample.verdict)
	require.Empty(t, repo.stateChecks)
	require.True(t, repo.account.IsSchedulable())
}
