//go:build unit

package service

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/requestmodel"
	coderws "github.com/coder/websocket"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestOAuthReliabilityModelUnavailablePassthroughPoolCannotReplayProgress(t *testing.T) {
	for _, oauth := range []bool{false, true} {
		for _, status := range []int{http.StatusBadRequest, http.StatusBadGateway} {
			for _, progress := range []string{
				`"usage":{"input_tokens":1}`,
				`"usage":{"output_tokens":1}`,
				`"output":[{"type":"message","content":[{"type":"output_text","text":"already generated"}]}]`,
				`"output":[{"type":"function_call","call_id":"call_once","name":"work","arguments":"{}"}]`,
				`"tool_usage":{"web_search":{"count":1}}`,
			} {
				t.Run(fmt.Sprintf("oauth=%t/status=%d/%s", oauth, status, progress), func(t *testing.T) {
					body := strings.TrimSuffix(oauthReliabilityModelUnavailableStructured, "}") + "," + progress + "}"
					svc, account, c, recorder, upstream := oauthReliabilityModelUnavailableForwardFixture(t, oauth, true, newOpenAIRejectedFieldTestResponse(status, body))
					require.True(t, account.IsPoolModeRetryableStatus(status))
					require.False(t, shouldFailoverOpenAIPassthroughResponse(account, status, []byte(body)))
					result, err := svc.Forward(context.Background(), c, account, []byte(`{"model":"gpt-5.4-mini","instructions":"test","input":"fixture","stream":false}`))
					inputTokens := int(gjson.Get(body, "usage.input_tokens").Int())
					outputTokens := int(gjson.Get(body, "usage.output_tokens").Int())
					if inputTokens > 0 || outputTokens > 0 {
						require.NotNil(t, result, "actual usage must remain available for one settlement")
						require.Equal(t, inputTokens, result.Usage.InputTokens)
						require.Equal(t, outputTokens, result.Usage.OutputTokens)
					} else {
						require.Nil(t, result, "tool/output progress alone does not fabricate token usage")
					}
					require.Error(t, err)
					var failover *UpstreamFailoverError
					require.False(t, errors.As(err, &failover), "model rejection cannot authorize a replay after real work")
					require.Len(t, upstream.bodies, 1)
					require.Equal(t, http.StatusBadRequest, recorder.Code)
					require.Equal(t, "model_not_found", gjson.Get(recorder.Body.String(), "error.code").String())
					require.Equal(t, "model", gjson.Get(recorder.Body.String(), "error.param").String())
					require.Equal(t, status, c.GetInt(OpsUpstreamStatusCodeKey))
				})
			}
		}
	}
}

func TestOAuthReliabilityModelUnavailablePassthroughZeroUsageStopsReplay(t *testing.T) {
	for _, extra := range []string{"", `,"usage":{"input_tokens":0,"output_tokens":0}`, `,"output":[]`, `,"metadata":{"usage_estimate":999}`} {
		for _, status := range []int{400, 502} {
			t.Run(fmt.Sprintf("status=%d/%s", status, extra), func(t *testing.T) {
				body := strings.TrimSuffix(oauthReliabilityModelUnavailableStructured, "}") + extra + "}"
				svc, account, c, _, upstream := oauthReliabilityModelUnavailableForwardFixture(t, true, true, newOpenAIRejectedFieldTestResponse(status, body))
				result, err := svc.Forward(context.Background(), c, account, []byte(`{"model":"gpt-5.4-mini","instructions":"test","input":"fixture","stream":false}`))
				require.Nil(t, result)
				var failover *UpstreamFailoverError
				require.Error(t, err)
				require.False(t, errors.As(err, &failover))
				require.Len(t, upstream.bodies, 1)
				require.Equal(t, http.StatusBadRequest, c.Writer.Status())
			})
		}
	}
}

func TestOAuthReliabilityModelUnavailableStreamProgressRemainsTerminal(t *testing.T) {
	for _, route := range []string{"responses", "passthrough", "chat", "messages"} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%t", route, stream), func(t *testing.T) {
				wire := oauthReliabilityContractSSE(
					`{"type":"response.in_progress","response":{"id":"resp_metered_model","usage":{"input_tokens":11,"output_tokens":3}}}`,
					`{"type":"response.failed","response":{"id":"resp_metered_model","model":"gpt-5.6-sol","status":"failed","output":[],"error":{"type":"invalid_request_error","code":"model_not_found","param":"model","message":"model unavailable"},"usage":{"input_tokens":0,"output_tokens":0}}}`,
				)
				upstream := &httpUpstreamRecorder{resp: wire}
				svc := newOpenAIRejectedFieldTestService(upstream)
				svc.accountRepo = &modelNotFoundManagedAccountRepo{}
				account := newOpenAIOAuthNamespaceTestAccount()
				account.Extra["openai_passthrough"] = route == "passthrough"
				account.Credentials["pool_mode"] = true
				account.Credentials["pool_mode_retry_status_codes"] = []any{float64(400), float64(502)}
				request := oauthReliabilityContractBody(route, stream)
				c, _ := oauthReliabilityContractContext("/v1/"+route, request)
				result, err := oauthReliabilityContractForward(svc, c, account, route, request)
				require.Error(t, err)
				var failover *UpstreamFailoverError
				require.False(t, errors.As(err, &failover))
				require.Len(t, upstream.bodies, 1)
				require.NotNil(t, result)
				require.Equal(t, 11, result.Usage.InputTokens)
				require.Equal(t, 3, result.Usage.OutputTokens)
			})
		}
	}
}

func TestOpenAIModelUnavailableNativeWebSocketDisablesAccount(t *testing.T) {
	for _, usage := range []string{"", oauthReliabilityModelUsage} {
		t.Run(fmt.Sprintf("metered=%t", usage != ""), func(t *testing.T) {
			account := newOpenAIOAuthNamespaceTestAccount()
			repo := newOpenAIModelUnavailableAccountRepo(account)
			conn := &openAIWSCaptureConn{events: [][]byte{
				[]byte(`{"type":"error","error":{"message":"The 'gpt-6-astra' model is not supported when using Codex with a ChatGPT account."}}`),
				[]byte(oauthReliabilityContractFailed(oauthReliabilityModelError, usage)),
			}}
			result, err, dials := oauthReliabilityNativeBoundaryTurnWithAccount(t, []openAIWSClientConn{conn}, false, nil, account, repo)
			require.Error(t, err)
			require.Equal(t, 1, dials)
			require.Len(t, repo.attempts, 1)
			require.Equal(t, AccountStatusInactive, repo.accounts[0].Status)
			require.False(t, repo.accounts[0].Schedulable)
			var closeErr *OpenAIWSClientCloseError
			require.ErrorAs(t, err, &closeErr, "the native client has already received its terminal")
			require.Equal(t, OpenAIModelUnavailableClientMessage, closeErr.Reason())
			require.NotNil(t, result)
			if usage == "" {
				require.Zero(t, result.Usage.InputTokens)
			} else {
				require.Equal(t, 11, result.Usage.InputTokens)
			}
		})
	}
}

func TestOpenAIModelUnavailableSessionUpdateRejectsRawModelBeforeForward(t *testing.T) {
	upstream := newStagedPassthroughConn()
	svc := newPassthroughLifecycleService(passthroughLifecycleConfig(), upstream)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	groupKey := &APIKey{Group: &Group{Platform: PlatformOpenAI}}
	account := passthroughLifecycleAccount()
	server, serverErr := startPassthroughLifecycleServerWithHooks(t, ctx, svc, account, func(*gin.Context) *OpenAIWSIngressHooks {
		return &OpenAIWSIngressHooks{CheckFrameModel: func(_ int, payload []byte) error {
			for _, model := range requestmodel.FromBodyCandidates("/v1/realtime/client_secrets", "application/json", payload) {
				if IsOpenAIGroupClaudeRequest(groupKey, model) {
					return NewOpenAIWSClientCloseError(coderws.StatusPolicyViolation, OpenAIGroupClaudeRequestMessage(model), nil)
				}
			}
			return nil
		}}
	})
	defer server.Close()
	client := dialPassthroughLifecycleClient(t, server)
	defer client.CloseNow()
	require.Equal(t, "response.create", gjson.GetBytes(requirePassthroughUpstreamWrite(t, upstream, time.Second), "type").String())
	upstream.Send(`{"type":"response.completed","response":{"id":"resp_1","model":"gpt-5.1","status":"completed","output":[]}}`)
	_, err := readPassthroughLifecycleFrame(t, client, time.Second)
	require.NoError(t, err)
	allowed := `{"type":"session.update","session":{"model":"gpt-5.1"}}`
	require.NoError(t, client.Write(ctx, coderws.MessageText, []byte(allowed)))
	require.JSONEq(t, allowed, string(requirePassthroughUpstreamWrite(t, upstream, time.Second)))

	denied := `{"type":"session.update","session":{"model":"gpt-5.1","MODEL":"claude-sonnet-4"}}`
	require.NoError(t, client.Write(ctx, coderws.MessageBinary, []byte(denied)))
	_, err = readPassthroughLifecycleFrame(t, client, time.Second)
	var closed coderws.CloseError
	require.ErrorAs(t, err, &closed)
	require.Equal(t, coderws.StatusPolicyViolation, closed.Code)
	require.Equal(t, OpenAIGroupClaudeRequestMessage("claude-sonnet-4"), closed.Reason)
	select {
	case err := <-serverErr:
		var closeErr *OpenAIWSClientCloseError
		require.ErrorAs(t, err, &closeErr)
	case <-ctx.Done():
		t.Fatal("websocket relay did not finish")
	}
	require.Empty(t, upstream.writes)
	require.True(t, account.IsSchedulable())
}

func TestOpenAIModelUnavailableWebSocketHandshakeDisablesOnlyDialedAccount(t *testing.T) {
	for _, tc := range []struct {
		name      string
		status    int
		body      string
		redirect  bool
		truncated bool
	}{
		{"model 401", http.StatusUnauthorized, `{"error":{"type":"permission_error","param":"model","code":"model_access_denied"}}`, false, false},
		{"model 403", http.StatusForbidden, `{"error":{"type":"permission_error","param":"model","code":"model_access_denied"}}`, false, false},
		{"provider model hint", http.StatusNotFound, "unknown provider for model gpt-6-astra", false, false},
		{"redirected model 403", http.StatusForbidden, `{"error":{"param":"model","code":"model_not_found"}}`, true, false},
		{"truncated model 403", http.StatusForbidden, `{"error":{"param":"model","code":"model_not_found"}}` + strings.Repeat(" ", 1024) + `{"different":"error"}`, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if tc.redirect && r.URL.Path == "/responses" {
					http.Redirect(w, r, "/other", http.StatusTemporaryRedirect)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				w.(http.Flusher).Flush() // Exercise chunked transfer without a declared length.
				_, _ = w.Write([]byte(tc.body))
			}))
			t.Cleanup(upstream.Close)
			account, stored, executor, provider := newOpenAIRecoveryFixture()
			account.Extra = map[string]any{"responses_websockets_v2_enabled": true, "openai_oauth_responses_websockets_v2_mode": OpenAIWSIngressModeCtxPool}
			repo := newOpenAIModelUnavailableAccountRepo(account)
			cfg := passthroughLifecycleConfig()
			cfg.Gateway.OpenAIWS.OAuthEnabled = true
			cfg.Gateway.OpenAIWS.MaxConnsPerAccount = 1
			pool := newOpenAIWSConnPool(cfg)
			pool.setClientDialerForTest(&openAIRecoveryLocalDialer{url: "ws" + strings.TrimPrefix(upstream.URL, "http") + "/responses"})
			t.Cleanup(pool.Close)
			httpCalls := &httpUpstreamRecorder{}
			svc := &OpenAIGatewayService{cfg: cfg, accountRepo: repo, openAITokenProvider: provider, openaiWSPool: pool,
				openaiWSResolver: NewOpenAIWSProtocolResolver(cfg), toolCorrector: NewCodexToolCorrector(), httpUpstream: httpCalls, tiboRouteDisabled: true}
			ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
			defer cancel()
			c, _ := newOpenAIUpstreamErrorTestContext(t)
			result, err := svc.Forward(ctx, c, account, []byte(`{"model":"gpt-6.2-sol","stream":false,"input":"hi"}`))
			require.Nil(t, result)
			var failure *UpstreamFailoverError
			require.ErrorAs(t, err, &failure)
			require.True(t, IsOpenAIModelUnavailableFailover(failure))
			require.False(t, failure.ShouldRetryNextAccount())
			require.Empty(t, httpCalls.requests)
			require.Zero(t, executor.calls.Load())
			require.Zero(t, stored.setError)
			wantCalls := 1
			if tc.redirect {
				wantCalls++
			}
			require.EqualValues(t, wantCalls, calls.Load())
			if tc.redirect || tc.truncated {
				require.Empty(t, repo.attempts)
				require.True(t, repo.accounts[0].IsSchedulable())
			} else {
				require.Len(t, repo.attempts, 1)
				require.Equal(t, AccountStatusInactive, repo.accounts[0].Status)
				require.False(t, repo.accounts[0].Schedulable)
			}
		})
	}
}
