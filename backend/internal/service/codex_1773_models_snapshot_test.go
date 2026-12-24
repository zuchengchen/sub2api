//go:build unit

package service

import (
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/pkg/codextransport"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/stretchr/testify/require"
)

type codexManifestSink struct {
	requests chan *http.Request
}

func (*codexManifestSink) Do(*http.Request, string, int64, int) (*http.Response, error) {
	return nil, io.ErrUnexpectedEOF
}

func (s *codexManifestSink) DoWithTLS(req *http.Request, _ string, _ int64, _ int, _ *tlsfingerprint.Profile) (*http.Response, error) {
	s.requests <- req
	return &http.Response{Request: req, StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"models":[{"slug":"gpt-6-luna"}]}`))}, nil
}

func TestCodex1773ModelCacheAndTransportShareSnapshot(t *testing.T) {
	codexSourceTestState(t)
	t.Setenv("CODEX_CA_CERTIFICATE", "")
	t.Setenv("SSL_CERT_FILE", "")
	rollout := func(mode string) {
		t.Helper()
		path := filepath.Join(t.TempDir(), "rollout")
		require.NoError(t, os.WriteFile(path, []byte(`{"mode":"`+mode+`"}`), 0600))
		t.Setenv(codextransport.RolloutEnv, path)
	}
	sink := &codexManifestSink{requests: make(chan *http.Request, 8)}
	svc := &OpenAIGatewayService{cfg: codexProbeConfig(nil), tiboRouteDisabled: true, httpUpstream: sink}
	account := &Account{ID: 17913, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Concurrency: 2, Credentials: map[string]any{"access_token": "synthetic", "chatgpt_account_id": "synthetic-workspace"}}
	ctx := WithCodexModelsClientContext(t.Context(), codexSourceTestUA, "codex_cli_rs")
	fetch := func(version string) {
		t.Helper()
		_, err := svc.FetchCodexModelsManifest(ctx, account, version, "")
		require.NoError(t, err)
	}
	next := func(version string) *http.Request {
		t.Helper()
		require.Len(t, sink.requests, 1)
		r := <-sink.requests
		require.Equal(t, version, r.Header.Get("Version"))
		require.Contains(t, r.Header.Get("User-Agent"), "/"+version+" ")
		require.Equal(t, version, r.URL.Query().Get("client_version"))
		return r
	}
	// Simulate a change between construction and repository admission.
	rollout("off")
	fetch("0.0.0")
	old := next("0.180.0")
	rollout("all")
	oldDecision, _, ok := CodexHTTPDecision(old)
	require.True(t, ok)
	require.False(t, oldDecision.Rust)
	fetch("0.0.0")
	current := next("0.180.0")
	require.NotContains(t, current.Header.Get("User-Agent"), "0.0.0")
	fetch("0.163.0")
	require.Empty(t, sink.requests, "the requested source version cannot fragment the new catalog")
	rollout("off")
	currentDecision, _, ok := CodexHTTPDecision(current)
	require.True(t, ok)
	require.True(t, currentDecision.Rust)
	fetch("0.0.0")
	require.Empty(t, sink.requests, "the original catalog remains usable on rollback")

	// Same account, identity and wire version, different transport. Route
	// separation must not depend on whether the administrator chose 0.180.0.
	SetCodexCanonicalUserAgentResolver(func() string { return buildCodexCLIUserAgent("0.180.0") })
	fetch("0.180.0")
	require.Empty(t, sink.requests, "admin pin cannot invalidate the same release bucket")
	require.Equal(t, current.URL.String(), old.URL.String())
	require.Equal(t, current.Header, old.Header)
	rollout("all")
	fetch("0.180.0")
	require.Empty(t, sink.requests)
}
