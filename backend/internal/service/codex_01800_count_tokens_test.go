package service

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/pkg/codexwire"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestCodex01800InputTokensUsesAccountUAOnly(t *testing.T) {
	pinCodexTestVersion(t, "0.166.0")
	const old = "codex_exec/0.166.0 (Linux; x86_64) terminal (codex_exec; 0.166.0)"
	const want = "codex_exec/0.180.0 (Mac OS 15.1.0; arm64) unknown (codex_exec; 0.180.0)"
	for _, path := range []string{"/v1/responses/input_tokens", "/v1/messages/count_tokens"} {
		t.Run(path, func(t *testing.T) {
			account := newCodexModelsTestAccount()
			account.Credentials["user_agent"] = old
			upstream := &httpUpstreamRecorder{resp: &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("{\"input_tokens\":42}"))}}
			svc := &OpenAIGatewayService{cfg: codexProbeConfig(nil), httpUpstream: upstream}
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			c.Request = httptest.NewRequest(http.MethodPost, path, nil)
			c.Request.Header.Add("User-Agent", "Claude-Code/1.0")
			c.Request.Header.Add("User-Agent", "codex_exec/0.0.0")
			c.Request.Header.Set("Accept-Language", "zh-CN")
			for _, k := range []string{"Version", "Originator", "Session-Id", "Thread-Id", "Chatgpt-Account-Id", "OpenAI-Beta"} {
				c.Request.Header.Set(k, "untrusted")
			}
			inbound := c.Request.Header.Clone()
			if path == "/v1/responses/input_tokens" {
				require.NoError(t, svc.ForwardResponsesInputTokens(t.Context(), c, account, []byte("{\"model\":\"gpt-5.4\",\"input\":\"hello\"}")))
			} else {
				require.NoError(t, svc.ForwardCountTokensAsAnthropic(t.Context(), c, account, []byte("{\"model\":\"claude-opus-4-1\",\"messages\":[{\"role\":\"user\",\"content\":\"hello\"}]}"), "gpt-5.4"))
			}
			require.Equal(t, http.StatusOK, recorder.Code)
			require.Len(t, upstream.requests, 1)
			require.Equal(t, inbound, c.Request.Header)
			req := upstream.lastReq
			require.Equal(t, openaiPlatformAPIInputTokensURL, req.URL.String())
			require.Equal(t, "Bearer "+account.GetOpenAIAccessToken(), req.Header.Get("Authorization"))
			wire := http.Header{}
			for _, kv := range CodexTransportHeaders(codexwire.OrderCodexHTTPHeadersForPath(req.URL.Path, req.Header)) {
				wire.Add(kv[0], kv[1])
			}
			for _, h := range []http.Header{req.Header, wire} {
				require.Equal(t, []string{want}, h.Values("User-Agent"))
				require.Equal(t, "zh-CN", h.Get("Accept-Language"))
				for _, k := range []string{"Version", "Originator", "Session-Id", "Thread-Id", "Chatgpt-Account-Id", "OpenAI-Beta"} {
					require.Empty(t, h.Values(k), k)
				}
			}
		})
	}
}

func TestCodex01800InputTokensOmissionsAndExclusions(t *testing.T) {
	for _, kind := range []string{"missing_ua", "empty_ua", "other_registration", "plugin", "api_key", "api_key_override"} {
		t.Run(kind, func(t *testing.T) {
			account := newCodexModelsTestAccount()
			svc := &OpenAIGatewayService{cfg: codexProbeConfig(nil)}
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses/input_tokens", nil)
			want := "client/1.0"
			if kind == "empty_ua" {
				want = ""
			}
			if kind != "missing_ua" {
				c.Request.Header.Set("User-Agent", want)
			}
			switch kind {
			case "other_registration":
				account.Credentials["client_id"] = "synthetic-alternate"
			case "plugin":
				svc.pluginManager = &PluginManager{}
				svc.pluginManager.route.Store(&pluginRoute{rolloutPercent: 100, unavailable: "synthetic"})
			case "api_key", "api_key_override":
				account.Type = AccountTypeAPIKey
				if kind == "api_key_override" {
					account.Credentials["header_override_enabled"] = true
					want = "override/2.0"
					account.Credentials["header_overrides"] = map[string]any{"user-agent": want}
				}
			}
			req, err := svc.buildInputTokensUpstreamRequest(t.Context(), c, account, []byte("{}"), "synthetic")
			require.NoError(t, err)
			if kind == "missing_ua" {
				require.Empty(t, req.Header.Values("User-Agent"))
			} else {
				var values []string
				for k, vs := range req.Header {
					if strings.EqualFold(k, "User-Agent") {
						values = append(values, vs...)
					}
				}
				require.Equal(t, []string{want}, values)
			}
			require.Empty(t, req.Header.Values("Version"))
			require.Empty(t, req.Header.Values("Originator"))
		})
	}
}
