//go:build unit

package service

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestCodexSessionIdentityPinsVersionAcrossRequestsAndReconnect(t *testing.T) {
	t.Run("custom_registration", func(t *testing.T) {
		checkCodexSessionPin(t, false, "0.163", "0.163.0", "0.164.0")
	})
	t.Run("ordinary_oauth", func(t *testing.T) {
		checkCodexSessionPin(t, true, "0.180.0", "0.180.0", "0.180.0")
	})
}

func checkCodexSessionPin(t *testing.T, pinned bool, wantProfile, initial, updated string) {
	codexCanonicalUAMu.RLock()
	previous := codexCanonicalUAResolver
	codexCanonicalUAMu.RUnlock()
	t.Cleanup(func() { SetCodexCanonicalUserAgentResolver(previous) })
	codexSessionIdentities.Lock()
	previousEntries := codexSessionIdentities.entries
	codexSessionIdentities.entries = make(map[string]codexSessionIdentitySnapshot)
	codexSessionIdentities.Unlock()
	t.Cleanup(func() {
		codexSessionIdentities.Lock()
		codexSessionIdentities.entries = previousEntries
		codexSessionIdentities.Unlock()
	})
	newContext := func(key int64, session, thread string) *gin.Context {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
		c.Request.Header.Set("session-id", session)
		c.Request.Header.Set("thread-id", thread)
		c.Set("api_key", &APIKey{ID: key})
		return c
	}
	svc := &OpenAIGatewayService{}
	account := newCodexSynthTestAccount(99173, AccountTypeOAuth)
	if !pinned {
		useCodexTestCustomRegistration(t, account)
	}
	SetCodexCanonicalUserAgentResolver(func() string { return buildCodexCLIUserAgent("0.163.0") })
	first := newContext(12, "session-original", "child-original")
	profile, ok := svc.codexWireProfileForRequest(first, account, nil)
	require.True(t, ok)
	require.Equal(t, wantProfile, profile.Name)
	firstKey := svc.codexSessionIdentity(first, account, nil).cacheKey
	require.NotEmpty(t, firstKey)
	SetCodexCanonicalUserAgentResolver(func() string { return buildCodexCLIUserAgent("0.164.0") })
	for _, c := range []*gin.Context{first, newContext(12, "session-original", "child-original")} {
		svc.codexWireProfileForRequest(c, account, nil)
		headers := http.Header{}
		svc.applyCodexSessionIdentity(c, account, []byte(`{"client_metadata":{"session_id":"already-rewritten"}}`), headers)
		require.Equal(t, initial, headers.Get("version"))
		require.Contains(t, headers.Get("User-Agent"), "/"+initial+" ")
		profile, ok = svc.codexWireProfileForRequest(c, account, nil)
		require.True(t, ok)
		require.Equal(t, wantProfile, profile.Name)
		require.Equal(t, firstKey, svc.codexSessionIdentity(c, account, nil).cacheKey)
	}
	for _, c := range []*gin.Context{newContext(13, "session-original", "child-original"), newContext(12, "new-session", "new-thread")} {
		require.Equal(t, updated, svc.codexSessionClientVersion(c, account, nil))
		key := svc.codexSessionIdentity(c, account, nil).cacheKey
		require.NotEmpty(t, key)
		require.NotEqual(t, firstKey, key)
	}
	otherAccount := newCodexSynthTestAccount(99174, AccountTypeOAuth)
	otherAccount.Credentials = map[string]any{"chatgpt_account_id": "other-credential"}
	if !pinned {
		useCodexTestCustomRegistration(t, otherAccount)
	}
	other := newContext(12, "session-original", "child-original")
	require.Equal(t, updated, svc.codexSessionClientVersion(other, otherAccount, nil))
	otherKey := svc.codexSessionIdentity(other, otherAccount, nil).cacheKey
	require.NotEmpty(t, otherKey)
	require.NotEqual(t, firstKey, otherKey)
	// Context snapshots stay pinned even if the bounded idle cache is cleaned.
	codexSessionIdentities.Lock()
	for key, entry := range codexSessionIdentities.entries {
		entry.lastUsed = time.Now().Add(-2 * codexSessionIdentityIdleTTL)
		codexSessionIdentities.entries[key] = entry
	}
	codexSessionIdentities.Unlock()
	require.Equal(t, initial, svc.codexSessionClientVersion(first, account, nil))
	// A temporary HTTP session and a shared cache key must not create cache entries.
	for _, session := range []string{"", "anonymous-http"} {
		c := newContext(12, session, "")
		if session != "" {
			c.Set("codex_anonymous_http_session", session)
		}
		codexSessionIdentities.Lock()
		count := len(codexSessionIdentities.entries)
		codexSessionIdentities.Unlock()
		SetCodexCanonicalUserAgentResolver(func() string { return buildCodexCLIUserAgent("0.163.0") })
		require.Equal(t, initial, svc.codexSessionClientVersion(c, account, []byte(`{"prompt_cache_key":"shared"}`)))
		SetCodexCanonicalUserAgentResolver(func() string { return buildCodexCLIUserAgent("0.164.0") })
		require.Equal(t, initial, svc.codexSessionClientVersion(c, account, nil))
		codexSessionIdentities.Lock()
		after := len(codexSessionIdentities.entries)
		codexSessionIdentities.Unlock()
		require.Equal(t, count, after)
	}
}
