package service

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

const siwcStreamDelta = `data: {"type":"response.output_text.delta","delta":"fixture answer","item_id":"msg_1","output_index":0,"content_index":0}` + "\n\n"
const siwcStreamCompleted = `data: {"type":"response.completed","response":{"id":"resp_siwc","model":"gpt-5.4","status":"completed","usage":{"input_tokens":4,"output_tokens":2}}}` + "\n\n"

func TestSIWCAccountConnectionUsesGateway(t *testing.T) {
	tests := []struct {
		name, sse     string
		wantCompleted bool
	}{
		{"completed", siwcStreamDelta + siwcStreamCompleted, true},
		{"missing terminal", siwcStreamDelta, false},
		{"empty output", siwcStreamCompleted, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			account := &Account{ID: 22, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Extra: map[string]any{OpenAISIWCEnabledKey: true}}
			upstream := &httpUpstreamRecorder{resp: &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"text/event-stream"}},
				Body:       io.NopCloser(strings.NewReader(tt.sse)),
			}}
			gateway := openAIClientToolsTestService(upstream)
			gateway.SetOpenAISIWCGatewayCredentials(siwcTestCredentialProvider(func(context.Context, *Account) (OpenAISIWCGatewayGrant, error) {
				return OpenAISIWCGatewayGrant{AccessToken: "fixture-grant"}, nil
			}))
			service := &AccountTestService{
				accountRepo: &mockAccountRepoForTest{accountsByID: map[int64]*Account{account.ID: account}},
			}
			service.SetOpenAIGatewayService(gateway)
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			c.Request = httptest.NewRequest(http.MethodPost, "/api/v1/admin/accounts/22/test", nil)
			err := service.TestAccountConnection(c, account.ID, "gpt-5.4", "fixture question", "")
			require.Equal(t, "text/event-stream", recorder.Header().Get("Content-Type"))
			require.Len(t, upstream.requests, 1)
			require.Equal(t, openaiSIWCEndpoint, upstream.lastReq.URL.String())
			require.Equal(t, "Bearer fixture-grant", upstream.lastReq.Header.Get("Authorization"))
			require.NotEmpty(t, upstream.lastReq.Header.Get("session_id"))
			require.Equal(t, "fixture question", gjson.GetBytes(upstream.lastBody, "input.0.content.0.text").String())
			if tt.wantCompleted {
				require.NoError(t, err)
				require.Contains(t, recorder.Body.String(), "fixture answer")
				require.Contains(t, recorder.Body.String(), `"type":"test_complete","success":true`)
			} else {
				require.Error(t, err)
				require.NotContains(t, recorder.Body.String(), `"type":"test_complete"`)
				require.Contains(t, recorder.Body.String(), `"type":"error"`)
			}
		})
	}
}

func TestSIWCCountTokensAndWebSocketNeverUseUpstream(t *testing.T) {
	account := &Account{ID: 22, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Extra: map[string]any{OpenAISIWCEnabledKey: true}}
	upstream := &httpUpstreamRecorder{}
	gateway := openAIClientToolsTestService(upstream)

	for _, path := range []string{"/v1/responses/input_tokens", "/v1/messages/count_tokens"} {
		t.Run(path, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			c.Request = httptest.NewRequest(http.MethodPost, path, nil)
			var err error
			if path == "/v1/responses/input_tokens" {
				err = gateway.ForwardResponsesInputTokens(t.Context(), c, account, []byte(`{"model":"gpt-5.4","input":"count words"}`))
			} else {
				err = gateway.ForwardCountTokensAsAnthropic(t.Context(), c, account, []byte(`{"model":"gpt-5.4","messages":[{"role":"user","content":"count words"}]}`), "")
			}
			require.NoError(t, err)
			require.Equal(t, http.StatusOK, recorder.Code)
			require.Positive(t, gjson.GetBytes(recorder.Body.Bytes(), "input_tokens").Int())
			require.Empty(t, upstream.requests)
		})
	}
	require.True(t, gateway.isOpenAIAccountTransportCompatible(account, OpenAIUpstreamTransportHTTPSSE))
	gateway.cfg.Gateway.OpenAIWS.ModeRouterV2Enabled = true
	gateway.cfg.Gateway.OpenAIWS.IngressModeDefault = OpenAIWSIngressModeHTTPBridge
	require.False(t, gateway.isOpenAIAccountTransportCompatible(account, OpenAIUpstreamTransportResponsesWebsocketV2Ingress))
	require.False(t, gateway.isOpenAIAccountTransportCompatible(account, OpenAIUpstreamTransportResponsesWebsocketV2))
}

func TestSIWCFinalSendFencePreventsUnvalidatedEgress(t *testing.T) {
	account := &Account{ID: 22, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Extra: map[string]any{OpenAISIWCEnabledKey: true}}
	upstream := &httpUpstreamRecorder{}
	gateway := openAIClientToolsTestService(upstream)
	denied := errors.New("authorization revision changed")
	released := false
	gateway.SetOpenAISIWCGatewayCredentials(siwcTestCredentialProvider(func(context.Context, *Account) (OpenAISIWCGatewayGrant, error) {
		return OpenAISIWCGatewayGrant{
			AccessToken:        "stale-grant",
			ValidateBeforeSend: func(context.Context) error { return denied },
			Release:            func() { released = true },
		}, nil
	}))
	body := []byte(`{"model":"gpt-5.4","stream":true,"input":"hello"}`)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	ctx, release, err := gateway.beginOpenAISIWCGatewayRequest(t.Context(), nil, account, body)
	require.NoError(t, err)
	defer release()
	request, err := buildOpenAISIWCGatewayRequest(ctx, c, account, body, "stale-grant")
	require.NoError(t, err)
	_, err = gateway.sendOpenAISIWCGatewayRequest(request, account, true, "gpt-5.4")
	require.ErrorIs(t, err, denied)
	require.Empty(t, upstream.requests)
	require.False(t, released)
}

type siwcHTTPResponseTransport struct {
	HTTPUpstream
	send func(*http.Request) *http.Response
}

func (u siwcHTTPResponseTransport) Do(req *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
	return u.send(req), nil
}

func TestSIWCFinalSendRejectsOnlyAConfirmedGrant401(t *testing.T) {
	tests := []struct {
		name, body   string
		finalRequest func(*http.Request) *http.Request
		wantRejected bool
	}{
		{"confirmed grant", `{"error":{"code":"invalid_token"}}`, func(req *http.Request) *http.Request { return req }, true},
		{"model permission", `{"error":{"code":"model_not_found","message":"model not found"}}`, func(req *http.Request) *http.Request { return req }, false},
		{"unverified final request", `{"error":{"code":"invalid_token"}}`, func(*http.Request) *http.Request { return nil }, false},
		{"different target", `{"error":{"code":"invalid_token"}}`, func(req *http.Request) *http.Request {
			final := req.Clone(req.Context())
			final.URL.Path = "/v1/models"
			return final
		}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			account := &Account{ID: 22, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Extra: map[string]any{OpenAISIWCEnabledKey: true}}
			gateway := openAIClientToolsTestService(nil)
			gateway.httpUpstream = siwcHTTPResponseTransport{send: func(req *http.Request) *http.Response {
				return &http.Response{
					StatusCode: http.StatusUnauthorized,
					Body:       io.NopCloser(strings.NewReader(tt.body)),
					Request:    tt.finalRequest(req),
				}
			}}
			rejected := false
			gateway.SetOpenAISIWCGatewayCredentials(siwcTestCredentialProvider(func(context.Context, *Account) (OpenAISIWCGatewayGrant, error) {
				return OpenAISIWCGatewayGrant{
					AccessToken: "fixture-grant",
					Rejected:    func(context.Context) { rejected = true },
				}, nil
			}))
			body := []byte(`{"model":"gpt-5.4","stream":true,"input":"hello"}`)
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
			ctx, release, err := gateway.beginOpenAISIWCGatewayRequest(t.Context(), nil, account, body)
			require.NoError(t, err)
			defer release()
			req, err := buildOpenAISIWCGatewayRequest(ctx, c, account, body, "fixture-grant")
			require.NoError(t, err)
			resp, err := gateway.sendOpenAISIWCGatewayRequest(req, account, true, "gpt-5.4")
			require.NoError(t, err)
			defer resp.Body.Close()
			original, err := io.ReadAll(resp.Body)
			require.NoError(t, err)
			require.Equal(t, tt.body, string(original))
			require.Equal(t, tt.wantRejected, rejected)
		})
	}
}
