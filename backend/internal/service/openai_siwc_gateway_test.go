package service

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

type siwcTestCredentialProvider func(context.Context, *Account) (OpenAISIWCGatewayGrant, error)

func (f siwcTestCredentialProvider) AcquireOpenAISIWCGatewayGrant(ctx context.Context, account *Account) (OpenAISIWCGatewayGrant, error) {
	return f(ctx, account)
}

func TestSIWCGatewayThreeStreams(t *testing.T) {
	tests := []struct {
		path, body, terminal string
	}{
		{"/v1/responses", `{"model":"gpt-5.4","stream":true,"input":"hello","prompt_cache_key":"original-cache"}`, "response.completed"},
		{"/v1/chat/completions", `{"model":"gpt-5.4","stream":true,"messages":[{"role":"user","content":"hello"}]}`, "[DONE]"},
		{"/v1/messages", `{"model":"gpt-5.4","max_tokens":32,"stream":true,"messages":[{"role":"user","content":"hello"}]}`, "message_stop"},
	}
	const completed = `data: {"type":"response.output_text.delta","delta":"prototype answer","item_id":"msg_1","output_index":0,"content_index":0}` + "\n\n" +
		`data: {"type":"response.completed","response":{"id":"resp_siwc","model":"gpt-5.4","status":"completed","output":[{"type":"message","id":"msg_1","role":"assistant","status":"completed","content":[{"type":"output_text","text":"prototype answer"}]}],"usage":{"input_tokens":11,"output_tokens":5}}}` + "\n\n"
	for _, tt := range tests {
		t.Run(tt.path, func(t *testing.T) {
			account := &Account{
				ID: 22, Concurrency: 3, Platform: PlatformOpenAI, Type: AccountTypeOAuth,
				Extra:       map[string]any{OpenAISIWCEnabledKey: true},
				Credentials: map[string]any{"access_token": "unused-codex-bearer"},
			}
			upstream := &httpUpstreamRecorder{resp: &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"text/event-stream"}, "X-Request-Id": {"upstream-prototype"}},
				Body:       io.NopCloser(strings.NewReader(completed)),
			}}
			svc := openAIClientToolsTestService(upstream)
			var steps []string
			svc.SetOpenAISIWCGatewayCredentials(siwcTestCredentialProvider(func(_ context.Context, selected *Account) (OpenAISIWCGatewayGrant, error) {
				require.Equal(t, account.ID, selected.ID)
				steps = append(steps, "acquire")
				return OpenAISIWCGatewayGrant{
					AccessToken: "synthetic-siwc", ProxyURL: "http://prototype-proxy.invalid",
					ValidateBeforeSend: func(context.Context) error { steps = append(steps, "validate"); return nil },
					Release:            func() { steps = append(steps, "release") },
				}, nil
			}))
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			body := []byte(tt.body)
			c.Request = httptest.NewRequest(http.MethodPost, tt.path, bytes.NewReader(body))
			c.Request.Header.Set("Cookie", "synthetic-private-cookie")
			c.Request.Header.Set("Session-Id", "original-session")
			c.Request.Header.Set("X-Codex-Turn-State", "synthetic-codex-state")

			var result *OpenAIForwardResult
			var err error
			switch tt.path {
			case "/v1/responses":
				result, err = svc.Forward(t.Context(), c, account, body)
			case "/v1/chat/completions":
				result, err = svc.ForwardAsChatCompletions(t.Context(), c, account, body, "", "")
			case "/v1/messages":
				result, err = svc.ForwardAsAnthropic(t.Context(), c, account, body, "", "")
			}
			require.NoError(t, err)
			require.NotNil(t, result)
			require.Equal(t, 11, result.Usage.InputTokens)
			require.Equal(t, 5, result.Usage.OutputTokens)
			require.Equal(t, []string{"acquire", "validate", "release"}, steps)
			require.Len(t, upstream.requests, 1)
			require.Equal(t, openaiSIWCEndpoint, upstream.lastReq.URL.String())
			require.True(t, HTTPUpstreamRedirectsDisabled(upstream.lastReq.Context()))
			require.Equal(t, "http://prototype-proxy.invalid", upstream.lastProxyURL)
			require.Equal(t, "Bearer synthetic-siwc", upstream.lastReq.Header.Get("Authorization"))
			require.Empty(t, upstream.lastReq.Header.Get("Cookie"))
			require.Empty(t, upstream.lastReq.Header.Get("X-Codex-Turn-State"))
			require.NotEmpty(t, upstream.lastReq.Header.Get("Session_Id"))
			require.NotEqual(t, "original-session", upstream.lastReq.Header.Get("Session_Id"))
			if tt.path == "/v1/responses" {
				require.Equal(t, isolateOpenAIUpstreamSessionID(0, account, "original-cache"), gjson.GetBytes(upstream.lastBody, "prompt_cache_key").String())
			}
			require.True(t, gjson.GetBytes(upstream.lastBody, "stream").Bool())
			require.False(t, gjson.GetBytes(upstream.lastBody, "store").Bool())
			require.Equal(t, http.StatusOK, rec.Code)
			require.Contains(t, rec.Body.String(), "prototype answer")
			require.Contains(t, rec.Body.String(), tt.terminal)
		})
	}
}
