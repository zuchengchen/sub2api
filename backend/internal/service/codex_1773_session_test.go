//go:build unit

package service

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/codextransport"
	"github.com/stretchr/testify/require"
)

func TestCodex1773ToolIDsFollowThePinnedProfile(t *testing.T) {
	codexSourceTestState(t)
	s, _, _ := sourceTestHandshake(t)
	account := newCodexSynthTestAccount(1764, AccountTypeOAuth)
	path := filepath.Join(t.TempDir(), "rollout")
	t.Setenv(codextransport.RolloutEnv, path)
	body := []byte(`{"model":"gpt-5.5",` + sourceDeclarationInput + `}`)
	for _, enabled := range []bool{false, true} {
		mode := "off"
		want := strings.ReplaceAll(sourceDeclarationID, "-", "")
		if enabled {
			mode, want = "all", sourceDeclarationID
		}
		require.NoError(t, os.WriteFile(path+".tmp", []byte(`{"mode":"`+mode+`"}`), 0600))
		require.NoError(t, os.Rename(path+".tmp", path))
		require.Eventually(t, func() bool { return codextransport.Enabled(account.ID) == enabled }, 4*time.Second, 25*time.Millisecond)
		c := codexSourceTestContext("codex_cli_rs/0.177.3 (Linux; x86_64)", "codex_cli_rs", "0.177.3")
		c.Request.Header.Set("Session-Id", "tool-profile-"+mode)
		c.Request.Header.Set("Thread-Id", "tool-profile-"+mode)
		s.codexWireProfileForRequest(c, account, body)
		preserve := s.preserveCodexToolUUIDs(c, account, body)
		require.Equal(t, enabled, preserve)
		require.False(t, s.preserveCodexToolUUIDs(c, newCodexSynthTestAccount(1765, AccountTypeAPIKey), body))
		wire, _, err := normalizeCodexAdditionalToolsIDsBody(body, preserve)
		require.NoError(t, err)
		requireSourceDeclaration(t, wire, want)
	}
}

func TestCodex1773SessionPinAcrossRolloutAndRollback(t *testing.T) {
	codexSourceTestState(t)
	s, _, _ := sourceTestHandshake(t)
	account := newCodexSynthTestAccount(1791, AccountTypeOAuth)
	path := filepath.Join(t.TempDir(), "rollout")
	t.Setenv(codextransport.RolloutEnv, path)
	publish := func(mode string) {
		t.Helper()
		require.NoError(t, os.WriteFile(path+".tmp", []byte(`{"mode":"`+mode+`"}`), 0600))
		require.NoError(t, os.Rename(path+".tmp", path))
		require.Eventually(t, func() bool { return codextransport.Enabled(account.ID) == (mode == "all") }, 4*time.Second, 25*time.Millisecond)
	}
	check := func(session string, key int64, version string, rust bool) {
		t.Helper()
		_, c, _ := sourceTestHandshake(t)
		c.Set("api_key", &APIKey{ID: key})
		h := c.Request.Header
		h.Del(openAIWSTurnMetadataHeader)
		h.Set("Session-Id", session)
		h.Set("Thread-Id", session)
		profile, ok := s.codexWireProfileForRequest(c, account, nil)
		require.True(t, ok)
		if rust {
			require.Equal(t, codexWireRelease1773, profile)
		}
		out := http.Header{}
		s.applyCodexSessionIdentity(c, account, nil, out)
		require.Equal(t, version, out.Get("Version"))
		require.Contains(t, out.Get("User-Agent"), "/"+version)
		applyCodexFingerprintHeaders(out, resolveCodexFingerprintIDsWithBody(c, account, h, nil))
		require.NotEqual(t, session, out.Get("session-id"))
		require.NotEmpty(t, out.Get("session-id"))
		require.Equal(t, rust, codextransport.Plan(account.ID, out, false).Rust)
	}
	publish("off")
	check(sourceTestSession, 201, "0.0.0", false)
	publish("all")
	check(sourceTestSession, 201, "0.0.0", false)
	check(sourceTestSession, 202, codextransport.Version, true)
	SetCodexCanonicalUserAgentResolver(func() string { return buildCodexCLIUserAgent("0.163.0") })
	SetCodexIdentityEnforcementEnabled(false)
	check("case-new", 203, codextransport.Version, true)
	publish("off")
	check(sourceTestSession, 202, codextransport.Version, true)
	check("case-new", 203, codextransport.Version, true)
	check("case-third", 203, "0.0.0", false)
}

func TestCodex1773BusinessWriteCountersByEligibility(t *testing.T) {
	start := codextransport.Snapshot(t.Context()).WS
	observeCodexWSWrite(&codexWireClientConn{})
	observeCodexWSWrite(&coderOpenAIWSClientConn{})
	observeCodexWSWrite(&codexWireClientConn{codexEligible: true})
	observeCodexWSWrite(&coderOpenAIWSClientConn{codexEligible: true})
	observeCodexWSWrite(&codextransport.WS{})
	end := codextransport.Snapshot(t.Context()).WS
	require.Equal(t, start.GoWrites+2, end.GoWrites)
	require.Equal(t, start.RustWrites+1, end.RustWrites)
}

func TestCodex1773ImagePreservesAdmittedRouteWithoutSendingSession(t *testing.T) {
	codexSourceTestState(t)
	for _, original := range []bool{true, false} {
		s, c, account := sourceTestHandshake(t)
		policy := filepath.Join(t.TempDir(), "policy")
		t.Setenv(codextransport.RolloutEnv, policy)
		publish := func(on bool) {
			mode := "off"
			if on {
				mode = "all"
			}
			require.NoError(t, os.WriteFile(policy+".new", []byte(`{"mode":"`+mode+`"}`), 0600))
			require.NoError(t, os.Rename(policy+".new", policy))
			require.Eventually(t, func() bool { return codextransport.Enabled(account.ID) == on }, 4*time.Second, 25*time.Millisecond)
		}
		publish(original)
		scoped := codexTransportSession(c, account, sourceTestSession)
		require.NotEmpty(t, scoped)
		require.NoError(t, reserveCodexProfile(c, false)(account.ID, scoped))
		publish(!original)
		req, err := s.buildCodexImagesUpstreamRequest(t.Context(), c, account, "https://chatgpt.com/backend-api/codex/images", []byte(`{"input":"synthetic"}`), "test", true)
		require.NoError(t, err)
		require.NotEmpty(t, req.Header.Get("x-codex-image-turn-id"))
		require.Empty(t, req.Header.Get("Session-Id"))
		require.Empty(t, req.Header.Get("Thread-Id"))
		require.Empty(t, codexHTTPRouteHeaders(req, account.ID+1).Get("Session-Id"))
		require.Equal(t, original, rustCodexTarget(account, codexHTTPRouteHeaders(req, account.ID)))
		d, fresh, eligible := CodexHTTPDecision(withCodexHTTPTransport(req.Clone(req.Context()), account))
		require.True(t, eligible)
		require.False(t, fresh)
		require.NoError(t, d.Check())
		require.Equal(t, original, d.Rust)
	}
}

func TestCodex1773PluginSelectionKeepsExistingWireProfile(t *testing.T) {
	codexSourceTestState(t)
	path := filepath.Join(t.TempDir(), "policy")
	require.NoError(t, os.WriteFile(path, []byte(`{"mode":"all"}`), 0600))
	t.Setenv(codextransport.RolloutEnv, path)
	s, c, a := sourceTestHandshake(t)
	s.pluginManager = &PluginManager{}
	s.pluginManager.route.Store(&pluginRoute{rolloutPercent: 100})
	require.True(t, s.pluginManager.ShouldRouteOpenAIOAuth(a))
	require.NotEqual(t, codexWireRelease1773, s.codexSessionIdentity(c, a, nil).profile)
	s.pluginManager.route.Store(nil)
	require.Equal(t, codexWireRelease1773, s.codexSessionIdentity(c, a, nil).profile)
}
