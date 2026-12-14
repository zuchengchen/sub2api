//go:build unit

package service

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	coderws "github.com/coder/websocket"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestOpenAIWSModelUnavailablePassthroughStopsSameModelNextTurn(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
	defer cancel()
	upstream := newStagedPassthroughConn()
	account := passthroughLifecycleAccount()
	repo := newOpenAIModelUnavailableAccountRepo(account)
	svc := newPassthroughLifecycleService(passthroughLifecycleConfig(), upstream)
	svc.accountRepo = repo
	server, serverErr := startPassthroughLifecycleServer(t, ctx, svc, account)
	defer server.Close()
	client := dialPassthroughLifecycleClient(t, server)
	defer client.CloseNow()
	require.Equal(t, "response.create", gjson.GetBytes(requirePassthroughUpstreamWrite(t, upstream, time.Second), "type").String())

	upstream.Send(`{"type":"error","error":{"message":"The 'gpt-6-astra' model is not supported when using Codex with a ChatGPT account."}}`)
	upstream.Send(oauthReliabilityContractFailed(oauthReliabilityModelError, oauthReliabilityModelUsage))
	first, err := readPassthroughLifecycleFrame(t, client, 2*time.Second)
	require.NoError(t, err)
	require.Equal(t, OpenAIModelUnavailableClientMessage, gjson.GetBytes(first, "error.message").String())
	terminal, err := readPassthroughLifecycleFrame(t, client, 2*time.Second)
	require.NoError(t, err)
	require.Equal(t, OpenAIModelUnavailableClientMessage, gjson.GetBytes(terminal, "response.error.message").String())
	require.EqualValues(t, 11, gjson.GetBytes(terminal, "response.usage.input_tokens").Int())

	require.NoError(t, client.Write(ctx, coderws.MessageText, []byte(`{"type":"response.create","model":"gpt-5.1","input":"next turn"}`)))
	select {
	case err := <-serverErr:
		var rejection *UpstreamFailoverError
		require.ErrorAs(t, err, &rejection)
		require.True(t, IsOpenAIModelUnavailableFailover(rejection))
		retry, currentTurn := OpenAIWSCurrentTurnRetryPayload(err)
		require.True(t, currentTurn)
		require.Equal(t, "next turn", gjson.GetBytes(retry, "input").String())
	case <-ctx.Done():
		t.Fatal("relay did not stop before the next turn")
	}
	require.Empty(t, upstream.writes)
	repo.requireModelCooldown(t, "gpt-5.1")
	require.True(t, repo.accounts[0].IsSchedulableForModel("gpt-6-astra"))
}

func TestOpenAIWSModelUnavailableRedirectedHandshakePreservesAccount(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/responses" {
			http.Redirect(w, r, "/other", http.StatusTemporaryRedirect)
			return
		}
		conn, err := coderws.Accept(w, r, nil)
		if err == nil {
			defer conn.CloseNow()
			_ = conn.Write(r.Context(), coderws.MessageText, []byte(oauthReliabilityContractFailed(oauthReliabilityModelError, "")))
		}
	}))
	defer server.Close()
	account := passthroughLifecycleAccount()
	header := http.Header{}
	header.Set("Authorization", "Bearer "+account.GetOpenAIProtocolAPIKey())
	dialer := newDefaultOpenAIWSClientDialer()
	conn, _, _, err := dialer.Dial(t.Context(), "ws"+strings.TrimPrefix(server.URL, "http")+"/responses", header, "")
	require.NoError(t, err)
	defer conn.Close()
	event, err := conn.ReadMessage(t.Context())
	require.NoError(t, err)
	require.True(t, isOpenAIModelUnavailableTerminalEvent(event))
	repo := newOpenAIModelUnavailableAccountRepo(account)
	svc := &OpenAIGatewayService{accountRepo: repo}
	attempt := openAIWSModelAttemptForDial(account, account, header).verified(conn, nil)
	svc.cooldownOpenAIWSModelUnavailable(t.Context(), account, attempt, "gpt-5.1")
	require.Empty(t, repo.attempts)
	require.True(t, repo.accounts[0].IsSchedulable())
}

func TestOpenAIWSModelUnavailableHTTPIngressSettlesBareCodexError(t *testing.T) {
	cfg := newOpenAIWSExecutionScopeTestConfig()
	cfg.Gateway.OpenAIWS.ModeRouterV2Enabled = true
	conn := &openAIWSCaptureConn{events: [][]byte{
		[]byte(`{"type":"error","error":{"message":"The 'gpt-5.2' model is not supported when using Codex with a ChatGPT account."}}`),
	}}
	pool := newOpenAIWSConnPool(cfg)
	defer pool.Close()
	pool.setClientDialerForTest(&openAIWSCaptureDialer{conn: conn})
	account := newOpenAIOAuthNamespaceTestAccount()
	account.Extra["responses_websockets_v2_enabled"] = true
	account.Extra["openai_oauth_responses_websockets_v2_mode"] = OpenAIWSIngressModeCtxPool
	repo := newOpenAIModelUnavailableAccountRepo(account)
	httpUpstream := &httpUpstreamRecorder{}
	svc := &OpenAIGatewayService{cfg: cfg, accountRepo: repo, openaiWSPool: pool, httpUpstream: httpUpstream,
		toolCorrector: NewCodexToolCorrector(), tiboRouteDisabled: true}
	c, recorder := newOpenAIUpstreamErrorTestContext(t)
	_, err := svc.Forward(t.Context(), c, account, []byte(`{"model":"gpt-5.2","stream":false,"input":"hi"}`))
	require.Error(t, err)
	require.Equal(t, http.StatusBadRequest, c.Writer.Status())
	require.Equal(t, OpenAIModelUnavailableClientMessage, gjson.Get(recorder.Body.String(), "error.message").String())
	repo.requireModelCooldown(t, "gpt-5.2")
	require.Empty(t, httpUpstream.requests)
}

func TestOpenAIWSModelUnavailableHTTPBridge(t *testing.T) {
	bare := `{"type":"error","error":{"message":"The 'gpt-6-astra' model is not supported when using Codex with a ChatGPT account."}}`
	for _, tc := range []struct {
		name     string
		resp     *http.Response
		cooldown bool
	}{
		{"HTTP provider model hint", newOpenAIRejectedFieldTestResponse(404, "unknown provider for model gpt-6-astra"), true},
		{"HTTP access denied", newOpenAIRejectedFieldTestResponse(403, `{"error":{"code":"model_access_denied","param":"model"}}`), true},
		{"SSE bare then EOF", oauthReliabilityContractSSE(bare), true},
		{"SSE paired rejection", oauthReliabilityContractSSE(bare, oauthReliabilityContractFailed(oauthReliabilityModelError, oauthReliabilityModelUsage)), true},
		{"SSE superseded bare error", oauthReliabilityContractSSE(bare, `{"type":"response.completed","response":{"id":"resp_ok","status":"completed","output":[]}}`), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			account := newOpenAIOAuthNamespaceTestAccount()
			repo := newOpenAIModelUnavailableAccountRepo(account)
			upstream := &openAIRecoveryUpstream{do: func(req *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
				tc.resp.Request = req
				return tc.resp, nil
			}}
			svc := &OpenAIGatewayService{cfg: &config.Config{}, accountRepo: repo, httpUpstream: upstream}
			c, _ := newOpenAIUpstreamErrorTestContext(t)
			// The bridge receives the already routed payload and the original ID separately.
			payload := []byte(`{"type":"response.create","model":"gpt-6.3-astra","instructions":"test","input":"hi"}`)
			var frames []string
			_, err := svc.proxyOpenAIWSHTTPBridgeTurn(t.Context(), c, account, account.GetOpenAIAccessToken(), payload, len(payload), "gpt-6-astra", "", "", "", "", 1, nil, func(b []byte) error {
				frames = append(frames, string(b))
				return nil
			})
			wire := strings.Join(frames, "\n")
			if tc.cooldown {
				require.Error(t, err)
				require.Contains(t, wire, OpenAIModelUnavailableClientMessage)
				repo.requireModelCooldown(t, "gpt-6.3-astra")
			} else {
				require.NoError(t, err)
				require.NotContains(t, wire, OpenAIModelUnavailableClientMessage)
				require.Empty(t, repo.attempts)
				require.True(t, repo.accounts[0].IsSchedulable())
			}
		})
	}
}

func TestOpenAIWSModelCooldownChecksFinalRouteBeforeDial(t *testing.T) {
	for _, mode := range []string{OpenAIWSIngressModeCtxPool, OpenAIWSIngressModePassthrough, OpenAIWSIngressModeHTTPBridge} {
		t.Run(mode, func(t *testing.T) {
			account := passthroughLifecycleAccount()
			account.Extra["openai_apikey_responses_websockets_v2_mode"] = mode
			// HTTP and WS passthrough settings are independent.
			account.Extra["openai_passthrough"] = mode != OpenAIWSIngressModePassthrough
			account.Credentials["model_mapping"] = map[string]any{"gpt-5.1": "gpt-5.2"}
			target := "gpt-5.2"
			if mode == OpenAIWSIngressModePassthrough {
				target = "gpt-5.1"
			}
			now := time.Now()
			setAccountModelRateLimitSnapshot(account, target, now.Add(time.Minute), string(OpenAIModelUnavailableReason), now)
			cfg := passthroughLifecycleConfig()
			svc := newPassthroughLifecycleService(cfg, newStagedPassthroughConn())
			dialer := &openAIWSCaptureDialer{conn: &openAIWSCaptureConn{}}
			svc.openaiWSPassthroughDialer = dialer
			svc.openaiWSPool = newOpenAIWSConnPool(cfg)
			svc.openaiWSPool.setClientDialerForTest(dialer)
			defer svc.openaiWSPool.Close()

			ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
			defer cancel()
			server, serverErr := startPassthroughLifecycleServer(t, ctx, svc, account)
			defer server.Close()
			client := dialPassthroughLifecycleClient(t, server)
			defer client.CloseNow()
			select {
			case err := <-serverErr:
				var rejection *UpstreamFailoverError
				require.ErrorAs(t, err, &rejection)
				require.True(t, IsOpenAIModelUnavailableFailover(rejection))
				require.True(t, rejection.ShouldRetryNextAccount())
				require.False(t, rejection.ShouldReportAccountScheduleFailure())
			case <-ctx.Done():
				t.Fatal("cooled first turn did not return")
			}
			require.Zero(t, dialer.DialCount())
			require.Empty(t, svc.httpUpstream.(*httpUpstreamRecorder).requests)
		})
	}
}

// The pooled transport uses WriteJSON while passthrough uses WriteFrame.
type openAIWSModelTurnConn struct{ *stagedPassthroughConn }

func (c *openAIWSModelTurnConn) WriteJSON(ctx context.Context, value any) error {
	payload, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return c.WriteFrame(ctx, coderws.MessageText, payload)
}

func TestOpenAIWSModelCooldownUsesRejectedTurn(t *testing.T) {
	for _, mode := range []string{OpenAIWSIngressModeCtxPool, OpenAIWSIngressModePassthrough} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
			defer cancel()
			account := passthroughLifecycleAccount()
			account.Extra["openai_apikey_responses_websockets_v2_mode"] = mode
			account.Extra["openai_passthrough"] = mode == OpenAIWSIngressModePassthrough
			account.Credentials["model_mapping"] = map[string]any{
				"gpt-5.1": "gpt-5.1",
				"gpt-5.2": "gpt-5.4",
				"gpt-5.4": "gpt-5.5", // A second mapping would cool down the wrong model.
			}
			repo := newOpenAIModelUnavailableAccountRepo(account)
			upstream := newStagedPassthroughConn()
			cfg := passthroughLifecycleConfig()
			cfg.Gateway.OpenAIWS.MaxConnsPerAccount = 1
			svc := newPassthroughLifecycleService(cfg, upstream)
			svc.accountRepo = repo
			pool := newOpenAIWSConnPool(cfg)
			pool.setClientDialerForTest(&stagedPassthroughDialer{conn: &openAIWSModelTurnConn{upstream}})
			defer pool.Close()
			svc.openaiWSPool = pool

			var rejectedAtSettlement []bool
			server, serverErr := startPassthroughLifecycleServerWithHooks(t, ctx, svc, account, func(c *gin.Context) *OpenAIWSIngressHooks {
				return &OpenAIWSIngressHooks{
					BeforeRequest: func(turn int, _ []byte, _ string) error {
						BeginOpsStreamTurn(c, turn)
						return nil
					},
					MapRequestModel: func(_ int, model string) (string, error) {
						if model == "channel-alias" {
							return "gpt-5.2", nil
						}
						return model, nil
					},
					AfterTurn: func(_ int, result *OpenAIForwardResult, _ error) {
						if result != nil {
							rejectedAtSettlement = append(rejectedAtSettlement, OpenAIRequestModelRejected(c))
						}
					},
				}
			})
			defer server.Close()
			client := dialPassthroughLifecycleClient(t, server)
			defer client.CloseNow()
			send := func(frame string) {
				t.Helper()
				require.NoError(t, client.Write(ctx, coderws.MessageText, []byte(frame)))
			}
			read := func(wantType string) {
				t.Helper()
				payload, err := readPassthroughLifecycleFrame(t, client, 2*time.Second)
				require.NoError(t, err)
				require.Equal(t, wantType, gjson.GetBytes(payload, "type").String())
			}
			expectUpstream := func(model string) {
				t.Helper()
				payload := requirePassthroughUpstreamWrite(t, upstream, 2*time.Second)
				require.Equal(t, model, gjson.GetBytes(payload, "model").String())
			}
			expectUpstream("gpt-5.1")
			upstream.Send(`{"type":"response.completed","response":{"id":"resp_first","model":"gpt-5.1","status":"completed","output":[]}}`)
			read("response.completed")

			wantModel := "gpt-5.4"
			if mode == OpenAIWSIngressModePassthrough {
				// The omitted model inherits the updated session model. This mode
				// applies only the channel mapping and skips account mapping.
				wantModel = "gpt-5.2"
				send(`{"type":"session.update","session":{"model":"channel-alias"}}`)
				control := requirePassthroughUpstreamWrite(t, upstream, 2*time.Second)
				require.Equal(t, "channel-alias", gjson.GetBytes(control, "session.model").String())
				send(`{"type":"response.create","input":"follow-up"}`)
			} else {
				send(`{"type":"response.create","model":"channel-alias","input":"follow-up"}`)
			}
			expectUpstream(wantModel)
			// The upstream cites the preceding model. Exercise paired events
			// on a pooled socket and a standalone terminal on passthrough.
			if mode == OpenAIWSIngressModeCtxPool {
				upstream.Send(`{"type":"error","error":{"message":"The 'gpt-5.1' model is not supported when using Codex with a ChatGPT account."}}`)
				read("error")
			}
			upstream.Send(`{"type":"response.failed","response":{"id":"resp_second","model":"gpt-5.1","status":"failed","output":[],"error":` + oauthReliabilityModelError + `}}`)
			read("response.failed")

			if mode == OpenAIWSIngressModePassthrough {
				send(`{"type":"response.create","model":"gpt-5.1","input":"still works"}`)
				expectUpstream("gpt-5.1")
				upstream.Send(`{"type":"response.completed","response":{"id":"resp_third","model":"gpt-5.1","status":"completed","output":[]}}`)
				read("response.completed")
				send(`{"type":"response.create","model":"channel-alias","input":"still cooling"}`)
			}
			select {
			case err := <-serverErr:
				if mode == OpenAIWSIngressModePassthrough {
					retry, currentTurn := OpenAIWSCurrentTurnRetryPayload(err)
					require.True(t, currentTurn, "a cooled model must stop before another upstream write: %v", err)
					require.Empty(t, retry, "session.update makes this turn connection-bound")
					require.Equal(t, []bool{false, true, false}, rejectedAtSettlement)
				} else {
					var closeErr *OpenAIWSClientCloseError
					require.ErrorAs(t, err, &closeErr)
					require.Equal(t, OpenAIModelUnavailableClientMessage, closeErr.Reason())
					require.Equal(t, []bool{false, true}, rejectedAtSettlement)
				}
			case <-ctx.Done():
				t.Fatal("websocket relay did not finish")
			}
			require.Empty(t, upstream.writes)
			require.Equal(t, []string{wantModel}, repo.models)
			require.True(t, repo.accounts[0].IsSchedulableForModel("gpt-5.1"))
			require.False(t, repo.accounts[0].IsSchedulableForModel("gpt-5.2"))
			require.True(t, repo.accounts[0].IsSchedulableForModel("gpt-5.4"))
		})
	}
}
