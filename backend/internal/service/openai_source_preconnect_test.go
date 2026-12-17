//go:build unit

package service

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

const sourceTestSession = "019896d3-3842-72e5-8726-bf0544ccb208"
const sourceTestModel = "gpt-5.4"

func sourceTestHandshake(t *testing.T) (*OpenAIGatewayService, *gin.Context, *Account) {
	t.Helper()
	cfg := &config.Config{RunMode: config.RunModeStandard}
	ws := &cfg.Gateway.OpenAIWS
	ws.Enabled, ws.OAuthEnabled, ws.ModeRouterV2Enabled, ws.ResponsesWebsocketsV2 = true, true, true, true
	ws.SourcePreconnectEnabled, ws.SessionDisableEnabled = true, true
	ws.IngressModeDefault = OpenAIWSIngressModePassthrough
	c := codexSourceTestContext(codexSourceTestUA, "codex_cli_rs", "0.0.0")
	c.Set("api_key", &APIKey{ID: 12, UserID: 34, User: &User{ID: 34}})
	c.Request.Method = http.MethodGet
	h := c.Request.Header
	h.Set("Connection", "Upgrade")
	h.Set("Upgrade", "websocket")
	h.Set("Sec-WebSocket-Version", "13")
	h.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")
	h.Set("Session-Id", sourceTestSession)
	h.Set("Thread-Id", sourceTestSession)
	h.Set(openAIWSWindowIDHeader, sourceTestSession+":0")
	h.Set(openAIWSTurnMetadataHeader, strings.ReplaceAll(`{"request_kind":"prewarm","thread_source":"user","history_initialization":"new","agent_name":"/root","thread_id":"SESSION","session_id":"SESSION","window_number":0,"window_id":"SESSION:0","turn_id":"","model":"gpt-5.4"}`, "SESSION", sourceTestSession))
	account := codexOAuthOwnerAccount(t, "user")
	account.Schedulable, account.Concurrency = true, 1
	account.Extra = map[string]any{"openai_oauth_responses_websockets_v2_mode": OpenAIWSIngressModePassthrough}
	return &OpenAIGatewayService{cfg: cfg, tiboRouteDisabled: true}, c, account
}

func TestGolden_CodexSourcePreconnectOnlyInitialHandshake(t *testing.T) {
	s, c, _ := sourceTestHandshake(t)
	require.Equal(t, sourceTestModel, s.CodexSourcePreconnectModel(c))
	s.cfg.Gateway.OpenAIWS.SourcePreconnectEnabled = false
	require.Empty(t, s.CodexSourcePreconnectModel(c))
	for _, tc := range []struct {
		name string
		edit func(h http.Header)
	}{
		{"browser", func(h http.Header) { h.Set("Origin", "https://example.invalid") }},
		{"bad-key", func(h http.Header) { h.Set("Sec-WebSocket-Key", "eA==") }},
		{"other-client", func(h http.Header) { h.Set("User-Agent", "other") }},
		{"existing-session", func(h http.Header) { h.Set(openAIWSTurnStateHeader, "state") }},
		{"duplicate-session", func(h http.Header) { h.Add("Session-Id", sourceTestSession) }},
		{"thread", func(h http.Header) { h.Set("Thread-Id", "different") }},
		{"duplicate-model", func(h http.Header) {
			h.Set(openAIWSTurnMetadataHeader, `{"model":"gpt-5.4",`+h.Get(openAIWSTurnMetadataHeader)[1:])
		}},
		{"previous", func(h http.Header) {
			h.Set(openAIWSTurnMetadataHeader, `{"previous_response_id":"previous",`+h.Get(openAIWSTurnMetadataHeader)[1:])
		}},
		{"fork", func(h http.Header) {
			h.Set(openAIWSTurnMetadataHeader, `{"forked_from_thread_id":"source",`+h.Get(openAIWSTurnMetadataHeader)[1:])
		}},
		{"oversized", func(h http.Header) {
			h.Set(openAIWSTurnMetadataHeader, `{"long":"`+strings.Repeat("a", 8192)+`",`+h.Get(openAIWSTurnMetadataHeader)[1:])
		}},
		{"subagent", func(h http.Header) { h.Set("x-openai-subagent", "child") }},
		{"wrong-window", func(h http.Header) { h.Set(openAIWSWindowIDHeader, "other") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, c, _ := sourceTestHandshake(t)
			tc.edit(c.Request.Header)
			require.Empty(t, s.CodexSourcePreconnectModel(c))
		})
	}
}

type sourcePreconnectTestDialer struct {
	status int
	calls  int
	conn   openAIWSFakeConn
}

func (d *sourcePreconnectTestDialer) Dial(context.Context, string, http.Header, string) (openAIWSClientConn, int, http.Header, error) {
	d.calls++
	if d.status != http.StatusSwitchingProtocols {
		return nil, d.status, nil, errors.New("upgrade failed")
	}
	return &d.conn, d.status, nil, nil
}

func TestGolden_CodexSourcePreconnectNoInference(t *testing.T) {
	codexSourceTestState(t)
	for _, status := range []int{http.StatusSwitchingProtocols, http.StatusUpgradeRequired} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			s, c, a := sourceTestHandshake(t)
			d := &sourcePreconnectTestDialer{status: status}
			s.openaiWSPassthroughDialer = d
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			p, err := s.PreconnectCodexSourceWebSocket(ctx, c, a, sourceTestModel)
			require.Equal(t, 1, d.calls)
			if status == http.StatusUpgradeRequired {
				require.ErrorIs(t, err, ErrCodexSourceUpgradeRequired)
				require.Nil(t, p)
				require.Equal(t, "upgrade_required", s.openAIWSSessionDisabledReason(resolveOpenAIWSSessionScope(c, a, nil)))
				p, err = s.PreconnectCodexSourceWebSocket(ctx, c, a, sourceTestModel)
				require.NoError(t, err)
				require.Nil(t, p)
				require.Equal(t, 1, d.calls)
			} else {
				require.NoError(t, err)
				require.NotNil(t, p)
				cancel()
				require.Eventually(t, func() bool { d.conn.mu.Lock(); defer d.conn.mu.Unlock(); return d.conn.closed }, time.Second, time.Millisecond)
				p.Close()
			}
			require.Empty(t, d.conn.payload)
		})
	}
}

func TestGolden_CodexSourcePreconnectFirstFrameOwnership(t *testing.T) {
	const url = "wss://upstream.invalid/responses"
	const mode = OpenAIWSIngressModePassthrough
	for _, change := range []string{"none", "user", "key", "account", "group", "model", "proxy", "authorization", "token-version", "tls-profile", "previous", "background", "expired", "cancelled", "fallback", "mode"} {
		t.Run(change, func(t *testing.T) {
			s, c, a := sourceTestHandshake(t)
			h := http.Header{"Authorization": []string{"synthetic"}}
			conn := &openAIWSFakeConn{}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			life, stop := context.WithCancel(ctx)
			defer stop()
			p := &CodexSourcePreconnection{binding: sourceHandshakeIdentity(c, a, sourceTestModel, mode, nil), lifetime: life, cancel: stop, dial: openAIWSPassthroughDialResult{conn: conn}}
			require.NotZero(t, p.binding.keyID)
			p.binding.digest = sourceHandshakeDigest(h, url, "", a)
			c.Set(sourcePreconnectionKey, p)
			frame := []byte(`{"type":"response.create","model":"gpt-5.4","input":[]}`)
			selectedMode := mode
			switch change {
			case "user":
				c.Set("api_key", &APIKey{ID: 12, UserID: 98, User: &User{ID: 98}})
			case "key":
				c.Set("api_key", &APIKey{ID: 13, UserID: 34, User: &User{ID: 34}})
			case "account":
				a.ID++
			case "group":
				id := int64(123)
				c.Set("api_key", &APIKey{ID: 12, UserID: 34, User: &User{ID: 34}, GroupID: &id})
			case "model":
				frame = []byte(`{"type":"response.create","model":"other"}`)
			case "proxy":
				id := int64(15)
				a.ProxyID = &id
			case "authorization":
				h.Set("Authorization", "changed")
			case "tls-profile":
				a.Extra["codex_tls_profile"] = "none"
			case "token-version":
				a.Credentials["_token_version"] = int64(7)
			case "previous":
				frame = []byte(`{"model":"gpt-5.4","previous_response_id":"resp_1"}`)
			case "background":
				frame = []byte(`{"model":"gpt-5.4","background":true}`)
			case "expired":
				stop()
			case "cancelled":
				cancel()
			case "fallback":
				s.markOpenAIWSSessionDisabled(p.binding.scope, "upgrade_required")
			case "mode":
				selectedMode = OpenAIWSIngressModeCtxPool
			}
			var group sync.WaitGroup
			var count atomic.Int32
			for range 12 {
				group.Go(func() {
					if got := s.takeSourcePreconnection(ctx, c, a, sourceTestModel, selectedMode, url, h, frame); got != nil {
						count.Add(1)
					}
				})
			}
			group.Wait()
			p.Close()
			require.Equal(t, change != "none", conn.closed)
			if change == "none" {
				require.EqualValues(t, 1, count.Load())
				_ = conn.Close()
			} else {
				require.Zero(t, count.Load())
			}
			require.Empty(t, conn.payload)
		})
	}
}

func TestGolden_CodexSourcePreconnectUpgradeBeforeBusinessTurn(t *testing.T) {
	s, c, account := sourceTestHandshake(t)
	ids := &codexFingerprintIDs{accountID: account.ID, mode: codexFingerprintFull, installationID: "device",
		sessionID: "scope", threadID: "scope", windowID: "scope:0", rootTurnID: "root", turnID: "business", turnStartedAtUnixMs: 12345}
	stageCodexFingerprintIDs(c, ids)
	before := *ids
	lifetime, cancel := context.WithCancel(t.Context())
	defer cancel()
	p := &CodexSourcePreconnection{binding: sourceHandshakeIdentity(c, account, sourceTestModel, OpenAIWSIngressModePassthrough, nil), lifetime: lifetime, cancel: cancel}
	c.Set(sourcePreconnectionKey, p)
	project := func(model string) http.Header {
		h := c.Request.Header.Clone()
		s.applyCodexWSHandshakeIdentity(c, account, model, h)
		return h
	}
	warm := project(sourceTestModel)
	meta := gjson.Parse(warm.Get(openAIWSTurnMetadataHeader))
	require.Equal(t, `""`, meta.Get("turn_id").Raw)
	require.False(t, meta.Get("turn_started_at_unix_ms").Exists())
	require.False(t, meta.Get("root_turn_id").Exists())
	require.Equal(t, "device", meta.Get("installation_id").Str)
	require.Equal(t, "scope", meta.Get("thread_id").Str)
	// The body and all unrelated requests still describe the actual turn.
	require.Equal(t, before, *stagedCodexFingerprintIDs(c, account))
	checkBusiness := func(h http.Header) {
		t.Helper()
		current := gjson.Parse(h.Get(openAIWSTurnMetadataHeader))
		require.Equal(t, "business", current.Get("turn_id").Str)
		require.Equal(t, "root", current.Get("root_turn_id").Str)
		require.EqualValues(t, 12345, current.Get("turn_started_at_unix_ms").Int())
	}
	checkBusiness(project("unrelated"))
	p.Close()
	checkBusiness(project(sourceTestModel))
}
