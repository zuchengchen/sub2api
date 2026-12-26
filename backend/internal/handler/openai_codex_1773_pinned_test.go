//go:build unit

package handler

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/codextransport"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	middleware2 "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type codexPinnedReleaseRecorder struct {
	codexModelsPinnedHTTPUpstream
	seen chan *http.Request
}

func (u *codexPinnedReleaseRecorder) DoWithTLS(r *http.Request, proxy string, id int64, n int, _ *tlsfingerprint.Profile) (*http.Response, error) {
	u.seen <- r
	return u.Do(r, proxy, id, n)
}

func TestCodex1773PinnedCatalogRetainsBootstrapStage(t *testing.T) {
	path := filepath.Join(t.TempDir(), "policy")
	require.NoError(t, os.WriteFile(path, []byte(`{"mode":"selected","accounts":[11]}`), 0600))
	t.Setenv(codextransport.RolloutEnv, path)
	t.Setenv("CODEX_CA_CERTIFICATE", "")
	t.Setenv("SSL_CERT_FILE", "")
	upstream := &codexPinnedReleaseRecorder{codexModelsPinnedHTTPUpstream: codexModelsPinnedHTTPUpstream{bodies: map[int64]string{11: `{"models":[{"slug":"gpt-6-luna"}]}`}}, seen: make(chan *http.Request, 6)}
	a := newPinnedCodexAccount(11, service.StatusActive, true, false)
	a.Type = service.AccountTypeOAuth
	a.Credentials = map[string]any{"access_token": "synthetic", "chatgpt_account_id": "workspace", "user_agent": "codex_exec/0.166.0 (Mac OS 15; arm64) xterm (codex_exec; 0.166.0)"}
	cfg := &config.Config{RunMode: config.RunModeSimple}
	gateway := service.NewOpenAIGatewayService(codexModelsFailoverAccountRepo{accounts: []service.Account{a}},
		nil, nil, nil, nil, nil, nil, cfg, nil, nil, nil, nil, nil, upstream, nil, nil, nil, nil, nil, nil, nil, nil)
	defer gateway.StopOpenAICodexTicketHarvester()
	h := &OpenAIGatewayHandler{gatewayService: gateway}
	group := &service.Group{ID: 77, Platform: service.PlatformOpenAI, CodexModelsManifestConfig: service.GroupCodexModelsManifestConfig{Enabled: true, AccountIDs: []int64{11}}}
	for _, suffix := range []string{"", " (codex_exec; 0.180.0)", " (codex_exec; 0.180.0)"} {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequestWithContext(t.Context(), "GET", "/v1/models?client_version=0.180.0", nil)
		c.Request.Header.Set("User-Agent", "codex_exec/0.180.0 (Linux; x86_64) xterm"+suffix)
		c.Request.Header.Set("Originator", "codex_exec")
		c.Set(string(middleware2.ContextKeyAPIKey), &service.APIKey{GroupID: &group.ID, Group: group})
		h.CodexModels(c)
		require.Equal(t, http.StatusOK, rec.Code)
	}
	require.Len(t, upstream.seen, 2)
	initial, ready := <-upstream.seen, <-upstream.seen
	for _, r := range []*http.Request{initial, ready} {
		d, _, eligible := service.CodexHTTPDecision(r)
		require.True(t, eligible && d.Rust)
		require.Equal(t, "0.180.0", r.URL.Query().Get("client_version"))
		require.Equal(t, "0.180.0", r.Header.Get("Version"))
	}
	require.Equal(t, "codex_exec/0.180.0 (Mac OS 15.1.0; arm64) unknown", initial.UserAgent())
	require.True(t, strings.HasSuffix(ready.UserAgent(), " (codex_exec; 0.180.0)"))
	require.Equal(t, initial.UserAgent()+" (codex_exec; 0.180.0)", ready.UserAgent())
}
