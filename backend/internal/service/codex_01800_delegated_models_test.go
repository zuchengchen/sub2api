package service

import (
	"net/http"
	"path/filepath"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/pkg/codextransport"
	"github.com/stretchr/testify/require"
)

func TestCodex01800ModelsDelegateBeforePlanning(t *testing.T) {
	pinCodexTestVersion(t, "0.166.0")
	t.Setenv(codextransport.RolloutEnv, filepath.Join(t.TempDir(), "missing"))
	account := newCodexModelsTestAccount()
	plugins := &PluginManager{}
	plugins.route.Store(&pluginRoute{rolloutPercent: 100, unavailable: "synthetic-models-route"})
	admin := &AccountTestService{pluginManager: plugins}
	gateway := &OpenAIGatewayService{pluginManager: plugins, httpUpstream: &httpUpstreamRecorder{}}

	check := func(version string) {
		t.Helper()
		req, err := admin.buildOpenAIOAuthUpstreamModelsRequest(t.Context(), account)
		require.NoError(t, err)
		require.Equal(t, version, req.URL.Query().Get("client_version"))
		require.Equal(t, version, req.Header.Get("Version"))
		require.Contains(t, req.UserAgent(), "/"+version+" ")
	}
	check("0.166.0")
	_, err := gateway.FetchCodexModelsManifest(t.Context(), account, "0.166.0", "")
	require.ErrorContains(t, err, "synthetic-models-route")

	plugins.route.Store(nil)
	check("0.180.0")
	_, err = gateway.FetchCodexModelsManifest(t.Context(), account, "0.166.0", "")
	require.True(t, codextransport.IsTransportError(err), "native requests still validate rollout policy")
}

func TestCodex01800ModelsDelegationCannotCrossCacheOrRefresh(t *testing.T) {
	plugins := &PluginManager{}
	account := newCodexModelsTestAccount()
	gateway := &OpenAIGatewayService{pluginManager: plugins, httpUpstream: &httpUpstreamRecorder{}}
	native := openAIModelsRequest{accountID: account.ID, credentialAccount: account, url: "https://example.invalid/backend-api/codex/models",
		headers: http.Header{"Version": {"0.180.0"}}, codexPlan: &codextransport.Decision{}}
	delegated := native
	delegated.codexPlan = nil
	delegated.codexDelegated = true
	require.NotEqual(t, buildOpenAIModelsCacheKey(native), buildOpenAIModelsCacheKey(delegated))
	_, err := gateway.fetchOpenAIModelsUpstream(t.Context(), delegated, "")
	require.ErrorContains(t, err, "model catalog delegation changed")
	plugins.route.Store(&pluginRoute{rolloutPercent: 100, unavailable: "synthetic-models-route"})
	_, err = gateway.fetchOpenAIModelsUpstream(t.Context(), native, "")
	require.ErrorContains(t, err, "model catalog delegation changed")
}
