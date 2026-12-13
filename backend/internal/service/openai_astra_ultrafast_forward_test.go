//go:build unit

package service

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestAstra63Pro500GroupForceUltrafastForward(t *testing.T) {
	ctx := context.WithValue(t.Context(), ctxkey.Group, &Group{
		ID: 7, Platform: PlatformOpenAI, Status: StatusActive, Hydrated: true, ForceOpenAIUltrafast: true,
	})
	for _, model := range []string{"gpt-6.3-astra", "gpt-6.2-astra"} {
		for _, passthrough := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/http/passthrough=%t", model, passthrough), func(t *testing.T) {
				account := newOpenAIOAuthNamespaceTestAccount()
				account.Credentials["plan_type"] = "promax"
				account.Extra["openai_passthrough"] = passthrough
				upstream := &httpUpstreamRecorder{resp: openAICompatSSECompletedResponse("resp_ultrafast", "gpt-6.3-astra")}
				svc := newOpenAIRejectedFieldTestService(upstream)
				body := []byte(fmt.Sprintf(`{"model":%q,"stream":true,"instructions":"test","input":"hi"}`, model))
				c, rec := oauthReliabilityContractContext("/v1/responses", body)
				result, err := svc.Forward(ctx, c, account, body)
				require.NoError(t, err, rec.Body.String())
				require.Len(t, upstream.bodies, 1)
				requireAstraUltrafastForward(t, account, upstream.lastBody, result)
			})
		}
		for _, mode := range []string{OpenAIWSIngressModeCtxPool, OpenAIWSIngressModePassthrough} {
			t.Run(model+"/ws/"+mode, func(t *testing.T) {
				account := newOpenAIOAuthNamespaceTestAccount()
				account.Credentials["plan_type"] = "pro500"
				account.Extra["openai_oauth_responses_websockets_v2_mode"] = mode
				cfg := newOpenAIWSExecutionScopeTestConfig()
				cfg.Gateway.OpenAIWS.ModeRouterV2Enabled = true
				upstream := newStagedPassthroughConn()
				svc := newPassthroughLifecycleService(cfg, upstream)
				svc.tiboRouteDisabled = true
				svc.openaiWSPool = newOpenAIWSConnPool(cfg)
				svc.openaiWSPool.setClientDialerForTest(&stagedPassthroughDialer{conn: &astraPolicyNativeConn{upstream}})
				defer svc.openaiWSPool.Close()

				turn := make(chan *OpenAIForwardResult, 1)
				wsCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
				defer cancel()
				server, done := startPassthroughLifecycleServerWithHooks(t, wsCtx, svc, account, func(*gin.Context) *OpenAIWSIngressHooks {
					return &OpenAIWSIngressHooks{AfterTurn: func(_ int, result *OpenAIForwardResult, _ error) {
						turn <- result
					}}
				})
				defer server.Close()
				payload := fmt.Sprintf(`{"type":"response.create","model":%q,"service_tier":"priority","input":"hi"}`, model)
				client := dialPassthroughLifecycleClientWithPayload(t, server, payload)
				defer client.CloseNow()
				sent := requirePassthroughUpstreamWrite(t, upstream, 3*time.Second)
				upstream.Send(`{"type":"response.completed","response":{"id":"resp_ultrafast","model":"gpt-6.3-astra","usage":{"input_tokens":1,"output_tokens":1}}}`)
				_, err := readPassthroughLifecycleFrame(t, client, 3*time.Second)
				require.NoError(t, err)
				select {
				case result := <-turn:
					requireAstraUltrafastForward(t, account, sent, result)
				case err := <-done:
					t.Fatalf("websocket ended before usage was recorded: %v", err)
				case <-wsCtx.Done():
					t.Fatal("timed out waiting for websocket usage")
				}
			})
		}
	}
}

func requireAstraUltrafastForward(t *testing.T, account *Account, sent []byte, result *OpenAIForwardResult) {
	t.Helper()
	require.Equal(t, "gpt-6.3-astra", gjson.GetBytes(sent, "model").String())
	require.Equal(t, "ultrafast", gjson.GetBytes(sent, "service_tier").String())
	require.NotNil(t, result)
	require.Equal(t, "ultrafast", ApplyOpenAIServiceTierBillingResolution(account, result).Billing)
}
