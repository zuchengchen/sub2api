//go:build unit

package service

import (
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/pkg/codextransport"
	"github.com/stretchr/testify/require"
)

func codex180ExecHandshake(h http.Header) {
	h.Set("Version", "0.180.0")
	h.Set("Originator", "codex_exec")
	h.Set("User-Agent", "codex_exec/0.180.0 (Ubuntu 26.4.0; x86_64) xterm-256color (codex_exec; 0.180.0)")
}

func TestCodex180PreconnectRestrictedToInitialAuthorizedExec(t *testing.T) {
	codexSourceTestState(t)
	t.Setenv(codextransport.RolloutEnv, "")
	for _, reason := range []string{"no-cache", "no-store", "cache-error", "zero-owner", "negative-owner", "sticky", "other-owner", "sample", "lineage", "off", "owner", "managed", "registration", "duplicate", "trailer", "version", "resume", "previous", "thread", "generation", "model", "disabled", "first", "426"} {
		t.Run(reason, func(t *testing.T) {
			s, c, a := sourceTestHandshake(t)
			group := int64(19)
			getAPIKeyFromContext(c).GroupID = &group
			s.cache = &schedulerTestGatewayCache{}
			h := c.Request.Header
			codex180ExecHandshake(h)
			require.Equal(t, sourceTestModel, s.CodexSourcePreconnectModel(c))
			require.False(t, IsCodexSourceBuildHTTPIdentity(h))
			d := &sourcePreconnectTestDialer{status: http.StatusSwitchingProtocols}
			s.openaiWSPassthroughDialer = d
			model := sourceTestModel
			switch reason {
			case "no-cache":
				s.cache = nil
			case "no-store":
				t.Setenv(codextransport.RolloutEnv, t.TempDir()+"/configured")
			case "cache-error":
				s.cache = &stubGatewayCache{}
			case "zero-owner", "negative-owner", "sticky", "other-owner":
				hash, _ := deriveOpenAISessionHashes(sourceTestSession)
				id := a.ID
				switch reason {
				case "other-owner":
					id++
				case "zero-owner":
					id = 0
				case "negative-owner":
					id = -1
				}
				s.cache = &schedulerTestGatewayCache{sessionBindings: map[string]int64{s.openAISessionCacheKey(hash): id}}
			case "sample":
				h.Set(openAIWSTurnMetadataHeader, `{"sampling_request_id":null,`+h.Get(openAIWSTurnMetadataHeader)[1:])
			case "lineage":
				h.Set(openAIWSTurnMetadataHeader, `{"predecessor_response_ids":[],`+h.Get(openAIWSTurnMetadataHeader)[1:])
			case "off":
				s.cfg.Gateway.OpenAIWS.SourcePreconnectEnabled = false
			case "owner":
				c.Set("api_key", &APIKey{ID: 12, UserID: 34, User: &User{ID: 77}})
			case "managed":
				a.AuthConnectionID = "managed"
			case "registration":
				a.Credentials["client_id"] = "other"
			case "duplicate":
				h.Add("Version", "0.180.0")
			case "trailer":
				h.Set("User-Agent", strings.Replace(h.Get("User-Agent"), "; 0.180.0)", "; 0.177.3)", 1))
			case "version":
				h.Set("Version", "0.177.3")
			case "resume":
				h.Set(openAIWSTurnStateHeader, "resume")
			case "previous":
				h.Set(openAIWSTurnMetadataHeader, `{"previous_response_id":"resp_old",`+h.Get(openAIWSTurnMetadataHeader)[1:])
			case "thread":
				h.Set("Thread-Id", "other")
			case "generation":
				scope := resolveOpenAIWSSessionScope(c, a, nil)
				openAIWSSessionRegistryMu.Lock()
				s.storeOpenAIWSSessionStateLocked(scope, openAIWSSessionDisableState{generation: 1})
				openAIWSSessionRegistryMu.Unlock()
			case "model":
				model = "unknown"
			case "disabled":
				s.markOpenAIWSSessionDisabled(resolveOpenAIWSSessionScope(c, a, nil), "upgrade_required")
			case "426":
				d.status = http.StatusUpgradeRequired
			}
			p, err := s.PreconnectCodexSourceWebSocket(t.Context(), c, a, model)
			defer p.Close()
			if reason == "426" {
				require.ErrorIs(t, err, ErrCodexSourceUpgradeRequired)
				require.Nil(t, p)
				require.Equal(t, 1, d.calls)
			} else if reason == "first" {
				require.NoError(t, err)
				require.NotNil(t, p)
				require.Equal(t, 1, d.calls)
				p.Close()
			} else {
				require.NoError(t, err)
				require.Nil(t, p)
				require.Zero(t, d.calls)
			}
			require.Empty(t, d.conn.payload)
			s.openaiWSPreconnecting.Range(func(_, _ any) bool {
				t.Error("pending handshake retained after close or failed admission")
				return false
			})
		})
	}
}

func TestCodex180PreconnectDefersExistingAndUncertainSessions(t *testing.T) {
	for _, state := range []string{"new", "sticky", "other-owner", "durable", "unavailable"} {
		t.Run(state, func(t *testing.T) {
			s, c, a := sourceTestHandshake(t)
			codex180ExecHandshake(c.Request.Header)
			group := int64(19)
			getAPIKeyFromContext(c).GroupID = &group
			cache := &schedulerTestGatewayCache{sessionBindings: map[string]int64{}}
			s.cache = cache
			if state == "sticky" || state == "other-owner" {
				hash, _ := deriveOpenAISessionHashes(sourceTestSession)
				id := a.ID
				if state == "other-owner" {
					id++
				}
				cache.sessionBindings[s.openAISessionCacheKey(hash)] = id
			}
			deferred := s.deferLegacyCodexPreconnect(t.Context(), c, a, func(id int64, scoped string) (bool, error) {
				require.Equal(t, a.ID, id)
				require.Equal(t, codexTransportSession(c, a, sourceTestSession), scoped)
				if state == "unavailable" {
					return false, errors.New("unavailable")
				}
				return state == "durable", nil
			})
			require.Equal(t, state != "new", deferred)
		})
	}
}

func TestCodex180PreconnectNoDuplicateHandshakeBeforeFirstFrame(t *testing.T) {
	codexSourceTestState(t)
	t.Setenv(codextransport.RolloutEnv, "")
	s, c, a := sourceTestHandshake(t)
	group := int64(19)
	getAPIKeyFromContext(c).GroupID = &group
	s.cache = &schedulerTestGatewayCache{}
	a.Concurrency = 2
	codex180ExecHandshake(c.Request.Header)
	peer := c.Copy()
	peer.Request = c.Request.Clone(t.Context())
	peer.Request.Header.Set("Sec-WebSocket-Key", "MDEyMzQ1Njc4OWFiY2RlZg==")
	d := &sourcePreconnectTestDialer{status: http.StatusSwitchingProtocols}
	s.openaiWSPassthroughDialer = d
	first, err := s.PreconnectCodexSourceWebSocket(t.Context(), c, a, sourceTestModel)
	require.NoError(t, err)
	require.NotNil(t, first)
	defer first.Close()
	// The first client still holds a speculative socket. A concurrent
	// upgrade must wait for its own authenticated first frame.
	second, err := s.PreconnectCodexSourceWebSocket(t.Context(), peer, a, sourceTestModel)
	defer second.Close()
	require.NoError(t, err)
	require.Equal(t, 1, d.calls)
	require.Nil(t, second)
	require.Empty(t, d.conn.payload)
	first.Close()
	_, busy := s.openaiWSPreconnecting.Load(first.binding.scope)
	require.False(t, busy)
}
