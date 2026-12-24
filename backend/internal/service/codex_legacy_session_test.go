//go:build unit

package service

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestCodexLegacySessionAdmittedBinding(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*gin.Context, *Account, *OpenAIAccountScheduleDecision)
		keep   bool
	}{
		{"existing-session", nil, true},
		{"weighted-hit", func(_ *gin.Context, _ *Account, d *OpenAIAccountScheduleDecision) {
			d.Layer = openAIAccountScheduleLayerLoadBalance
		}, true},
		{"previous-only", func(_ *gin.Context, _ *Account, d *OpenAIAccountScheduleDecision) {
			d.Layer, d.StickySessionHit, d.StickyPreviousHit = openAIAccountScheduleLayerPreviousResponse, false, true
		}, false},
		{"weighted-both", func(_ *gin.Context, _ *Account, d *OpenAIAccountScheduleDecision) {
			d.Layer, d.StickyPreviousHit = openAIAccountScheduleLayerLoadBalance, true
		}, true},
		{"legacy-header", func(c *gin.Context, _ *Account, _ *OpenAIAccountScheduleDecision) {
			c.Request.Header.Del("session-id")
			c.Request.Header.Set("session_id", sourceTestSession)
		}, true},
		{"first-turn", func(_ *gin.Context, _ *Account, d *OpenAIAccountScheduleDecision) {
			d.Layer, d.StickySessionHit = openAIAccountScheduleLayerLoadBalance, false
		}, false},
		{"parent-routing", func(_ *gin.Context, _ *Account, d *OpenAIAccountScheduleDecision) {
			d.Layer = openAIAccountScheduleLayerGuardianParent
		}, false},
		{"queue-switched", func(_ *gin.Context, a *Account, _ *OpenAIAccountScheduleDecision) { a.ID++ }, false},
		{"not-oauth", func(_ *gin.Context, a *Account, _ *OpenAIAccountScheduleDecision) { a.Type = AccountTypeAPIKey }, false},
		{"managed-auth", func(_ *gin.Context, a *Account, _ *OpenAIAccountScheduleDecision) { a.AuthConnectionID = "managed" }, false},
		{"missing-api-key", func(c *gin.Context, _ *Account, _ *OpenAIAccountScheduleDecision) { c.Set("api_key", nil) }, false},
		{"anonymous", func(c *gin.Context, _ *Account, _ *OpenAIAccountScheduleDecision) {
			c.Set("codex_anonymous_http_session", sourceTestSession)
		}, false},
		{"unrelated-metadata", func(c *gin.Context, _ *Account, _ *OpenAIAccountScheduleDecision) {
			c.Request.Header.Set("session-id", "another")
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, c, a := sourceTestHandshake(t)
			d := OpenAIAccountScheduleDecision{SelectedAccountID: a.ID, StickySessionHit: true, Layer: openAIAccountScheduleLayerSessionSticky}
			if tc.change != nil {
				tc.change(c, a, &d)
			}
			hash := s.GenerateSessionHash(c, nil)
			var called bool
			failed := errors.New("synthetic persistence failure")
			err := d.reserveCodexSession(c, a, hash, nil, func(id int64, scoped string) error {
				called = true
				require.Equal(t, a.ID, id)
				require.NotEmpty(t, scoped)
				require.NotEqual(t, sourceTestSession, scoped)
				require.Equal(t, codexTransportSession(c, a, sourceTestSession), scoped)
				return failed
			}, func(int64, string) error { return nil })
			require.Equal(t, tc.keep, called)
			if tc.keep {
				require.ErrorIs(t, err, failed)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestCodexLegacySessionRetryDoesNotImportItsOwnStickyWrite(t *testing.T) {
	s, c, a := sourceTestHandshake(t)
	hash := s.GenerateSessionHash(c, nil)
	d := OpenAIAccountScheduleDecision{SelectedAccountID: a.ID, Layer: openAIAccountScheduleLayerLoadBalance}
	never := func(int64, string) error {
		t.Fatal("a retry may see its own new sticky binding")
		return nil
	}
	calls := 0
	reserve := func(id int64, scoped string) error {
		require.Equal(t, a.ID, id)
		require.Equal(t, codexTransportSession(c, a, sourceTestSession), scoped)
		calls++
		return nil
	}
	require.NoError(t, d.reserveCodexSession(c, a, hash, nil, never, reserve))
	d.StickySessionHit = true
	require.NoError(t, d.reserveCodexSession(c, a, hash, nil, never, reserve))
	require.Equal(t, 2, calls)
}

func TestCodexLegacySessionRequiresAuthenticatedThreadSeed(t *testing.T) {
	for _, tc := range []struct {
		name         string
		body         string
		scoped, keep bool
	}{
		{"thread", "{}", true, true},
		{"ws-fallback", "{}", false, false},
		{"prompt-cache", `{"prompt_cache_key":"shared"}`, true, false},
		{"content", `{"input":"same input"}`, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, c, a := sourceTestHandshake(t)
			c.Request.Header.Del("session-id")
			c.Request.Header.Del(openAIWSTurnMetadataHeader)
			body := []byte(tc.body)
			hash := s.GenerateSessionHashWithFallback(c, body, "fallback")
			if tc.scoped {
				hash = DeriveSessionHashFromSeed(gptAccountThreadSeed(getAPIKeyFromContext(c), sourceTestSession, sourceTestSession))
			}
			decision := OpenAIAccountScheduleDecision{SelectedAccountID: a.ID, StickySessionHit: true, Layer: openAIAccountScheduleLayerSessionSticky}
			var called bool
			require.NoError(t, decision.reserveCodexSession(c, a, hash, body, func(id int64, scoped string) error {
				called = true
				require.Equal(t, a.ID, id)
				require.Equal(t, codexTransportSession(c, a, sourceTestSession), scoped)
				return nil
			}, func(int64, string) error { return nil }))
			require.Equal(t, tc.keep, called)
		})
	}
}

func TestCodexLegacySessionPreconnectReadsWithoutClaiming(t *testing.T) {
	for _, tc := range []struct {
		name                                 string
		bound, legacy, other, stored, failed bool
		wantCheck, wantDefer                 bool
	}{
		{name: "new"},
		{name: "different-account", bound: true, other: true},
		{name: "existing-go", bound: true, wantCheck: true, wantDefer: true},
		{name: "legacy-sha256", bound: true, legacy: true, wantCheck: true, wantDefer: true},
		{name: "existing-rust-can-prewarm", bound: true, stored: true, wantCheck: true},
		{name: "ambiguous-read", bound: true, failed: true, wantCheck: true, wantDefer: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, c, a := sourceTestHandshake(t)
			groupID := int64(19)
			getAPIKeyFromContext(c).GroupID = &groupID
			cache := &schedulerTestGatewayCache{sessionBindings: map[string]int64{}}
			s.cache = cache
			s.cfg.Gateway.OpenAIWS.SessionHashReadOldFallback = true
			hash, legacy := deriveOpenAISessionHashes(sourceTestSession)
			if tc.legacy {
				hash = legacy
			}
			if tc.bound {
				id := a.ID
				if tc.other {
					id++
				}
				cache.sessionBindings[s.openAISessionCacheKey(hash)] = id
			}
			before := len(cache.sessionBindings)
			checked := false
			deferred := s.deferLegacyCodexPreconnect(t.Context(), c, a, func(id int64, scoped string) (bool, error) {
				checked = true
				require.Equal(t, a.ID, id)
				require.Equal(t, codexTransportSession(c, a, sourceTestSession), scoped)
				if tc.failed {
					return false, errors.New("synthetic failure")
				}
				return tc.stored, nil
			})
			require.Equal(t, tc.wantCheck, checked)
			require.Equal(t, tc.wantDefer, deferred)
			require.Len(t, cache.sessionBindings, before)
			require.Empty(t, openAILegacySessionHashFromContext(c.Request.Context()))
			require.Empty(t, c.GetString("openai_auth_connection_session_hash"))
		})
	}
}

func TestCodexSessionReservationOnlyForAdmittedIdentity(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*gin.Context, *Account)
		want bool
	}{
		{"fresh", nil, true},
		{"queue-replacement", func(_ *gin.Context, a *Account) { a.ID++ }, true},
		{"thread-only", func(c *gin.Context, _ *Account) {
			c.Request.Header.Del("session-id")
			c.Request.Header.Del(openAIWSTurnMetadataHeader)
		}, true},
		{"anonymous", func(c *gin.Context, _ *Account) { c.Set("codex_anonymous_http_session", sourceTestSession) }, false},
		{"prompt-only", func(c *gin.Context, _ *Account) {
			c.Request.Header.Del("session-id")
			c.Request.Header.Del("thread-id")
			c.Request.Header.Del(openAIWSTurnMetadataHeader)
		}, false},
		{"unknown-user", func(c *gin.Context, _ *Account) { getAPIKeyFromContext(c).User = nil }, false},
		{"different-user", func(c *gin.Context, _ *Account) { getAPIKeyFromContext(c).User.ID++ }, false},
		{"api-key", func(_ *gin.Context, a *Account) { a.Type = AccountTypeAPIKey }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, c, a := sourceTestHandshake(t)
			d := OpenAIAccountScheduleDecision{SelectedAccountID: a.ID, Layer: openAIAccountScheduleLayerLoadBalance}
			if tc.edit != nil {
				tc.edit(c, a)
			}
			body := []byte(`{"prompt_cache_key":"cache-only"}`)
			hash := s.GenerateSessionHash(c, body)
			failed := errors.New("synthetic route failure")
			never := func(int64, string) error { t.Fatal("fresh session treated as legacy"); return nil }
			err := d.reserveCodexSession(c, a, hash, body, never, func(id int64, scoped string) error {
				require.Equal(t, a.ID, id)
				require.Equal(t, codexTransportSession(c, a, sourceTestSession), scoped)
				return failed
			})
			if tc.want {
				require.ErrorIs(t, err, failed)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

type codexLegacyBrokenSticky struct {
	*schedulerTestGatewayCache
	broken string
}

func (cache *codexLegacyBrokenSticky) GetSessionAccountID(ctx context.Context, group int64, hash string) (int64, error) {
	if hash == cache.broken {
		return 0, errors.New("synthetic sticky lookup failure")
	}
	return cache.schedulerTestGatewayCache.GetSessionAccountID(ctx, group, hash)
}

func TestCodexSessionReservationPreconnectDefersOnReadFailure(t *testing.T) {
	s, c, a := sourceTestHandshake(t)
	groupID := int64(7)
	getAPIKeyFromContext(c).GroupID = &groupID
	s.cfg.Gateway.OpenAIWS.SessionHashReadOldFallback = true
	hash, legacy := deriveOpenAISessionHashes(sourceTestSession)
	for _, failed := range []string{hash, legacy} {
		s.cache = &codexLegacyBrokenSticky{schedulerTestGatewayCache: &schedulerTestGatewayCache{}, broken: s.openAISessionCacheKey(failed)}
		require.True(t, s.deferLegacyCodexPreconnect(t.Context(), c, a, func(int64, string) (bool, error) {
			t.Fatal("uncertain sticky ownership cannot be reserved")
			return false, nil
		}))
	}
}

func TestCodexSessionReservationPreconnectChecksBinding(t *testing.T) {
	_, c, a := sourceTestHandshake(t)
	binding := sourceHandshakeIdentity(c, a, sourceTestModel, OpenAIWSIngressModePassthrough, nil)
	require.NotEmpty(t, binding.session)
	count := 0
	reserve := func(id int64, scoped string) error {
		require.Equal(t, a.ID, id)
		require.Equal(t, codexTransportSession(c, a, sourceTestSession), scoped)
		count++
		return nil
	}
	require.True(t, reserveCodexPreconnect(t.Context(), c, a, binding, reserve))
	require.False(t, reserveCodexPreconnect(t.Context(), c, a, binding, func(int64, string) error { return errors.New("unavailable") }))
	require.False(t, reserveCodexPreconnect(t.Context(), c, a, sourceHandshakeBinding{}, reserve))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.False(t, reserveCodexPreconnect(ctx, c, a, binding, reserve))
	getAPIKeyFromContext(c).ID++
	require.False(t, reserveCodexPreconnect(t.Context(), c, a, binding, reserve))
	require.Equal(t, 1, count)
}

func TestCodexSessionReservationScope(t *testing.T) {
	c := &gin.Context{}
	c.Set(codexAdmissionKey, codexAdmissionProfile{account: 1001, session: "scoped", release: false})
	v, ok := reservedCodexProfile(c, 1001, "scoped")
	require.True(t, ok)
	require.False(t, v)
	for _, check := range []struct {
		account int64
		session string
	}{{1002, "scoped"}, {1001, "other"}, {1001, ""}} {
		_, ok := reservedCodexProfile(c, check.account, check.session)
		require.False(t, ok)
	}
}

func TestCodexSessionReservationReplacesPreviousOwner(t *testing.T) {
	_, c, first := sourceTestHandshake(t)
	_, clean, next := sourceTestHandshake(t)
	next.ID = first.ID + 1
	next.Credentials["chatgpt_user_id"] = "other-upstream-owner"
	want := codexTransportSession(clean, next, sourceTestSession)
	require.NotEqual(t, codexTransportSession(c, first, sourceTestSession), want)
	c.Set(codexAccountIdentitySourceContextKey, first)
	d := OpenAIAccountScheduleDecision{SelectedAccountID: next.ID}
	var called int
	save := func(account int64, scoped string) error {
		called++
		require.Equal(t, next.ID, account)
		require.Equal(t, want, scoped)
		return nil
	}
	require.NoError(t, d.reserveCodexSession(c, next, "", nil, save, save))
	require.Equal(t, 1, called)
	require.Same(t, next, codexAccountIdentitySource(c, nil))
}

func TestCodexLegacySessionMessagesClaudeEvidence(t *testing.T) {
	const id = "9ed40161-35bb-44b6-919b-f242a4213723"
	const metadata = `{"session_id":"` + id + `"}`
	for _, tc := range []struct {
		name                 string
		headers              []string
		user, seed, expected string
	}{
		{"header", []string{id}, "", id, "legacy"},
		{"metadata", nil, metadata, sourceTestModel + "-" + metadata, "legacy"},
		{"both", []string{id}, metadata, id, "legacy"},
		{"different-content-binding", []string{id}, "", "content", "reserve"},
		{"unrelated-metadata-binding", nil, metadata, "content", "reserve"},
		{"duplicate", []string{id, id}, "", id, ""},
		{"conflict", []string{"other"}, metadata, "other", ""},
		{"bare-user", nil, "bare", sourceTestModel + "-bare", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, c, a := sourceTestHandshake(t)
			c.Request.Method = http.MethodPost
			c.Request.URL.Path = "/v1/messages"
			c.Request.Header = make(http.Header)
			for _, h := range tc.headers {
				c.Request.Header.Add(claudeCodeSessionHeader, h)
			}
			before := c.Request.Header.Clone()
			body, err := json.Marshal(map[string]any{"model": sourceTestModel, "metadata": map[string]string{"user_id": tc.user}})
			require.NoError(t, err)
			d := OpenAIAccountScheduleDecision{SelectedAccountID: a.ID, StickySessionHit: true, Layer: openAIAccountScheduleLayerSessionSticky}
			called := ""
			record := func(action string) func(int64, string) error {
				return func(account int64, scoped string) error {
					require.Empty(t, called)
					called = action
					require.Equal(t, a.ID, account)
					require.Equal(t, codexTransportSession(c, a, id), scoped)
					return nil
				}
			}
			require.NoError(t, d.reserveCodexSession(c, a, DeriveSessionHashFromSeed(tc.seed), body, record("legacy"), record("reserve")))
			require.Equal(t, tc.expected, called)
			require.Equal(t, before, c.Request.Header)
		})
	}
}

func TestCodexLegacySessionPreviousOnlyKeepsNormalReservation(t *testing.T) {
	s, c, a := sourceTestHandshake(t)
	d := OpenAIAccountScheduleDecision{SelectedAccountID: a.ID, StickyPreviousHit: true, Layer: openAIAccountScheduleLayerPreviousResponse}
	denied := errors.New("synthetic route failure")
	err := d.reserveCodexSession(c, a, s.GenerateSessionHash(c, nil), nil,
		func(int64, string) error {
			t.Fatal("previous_response_id alone cannot establish a prior route")
			return nil
		},
		func(int64, string) error { return denied })
	require.ErrorIs(t, err, denied)
}
