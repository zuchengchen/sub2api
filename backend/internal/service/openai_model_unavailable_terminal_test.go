package service

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

const oauthReliabilityModelError = `{"type":"invalid_request_error","code":"unsupported_model","param":"model","message":"synthetic upstream detail"}`
const oauthReliabilityModelUsage = `{"input_tokens":11,"output_tokens":3,"input_tokens_details":{"cached_tokens":4}}`

type openAIModelUnavailableAccountRepo struct {
	stubOpenAIAccountRepo
	attempts []*Account
	models   []string
}

func newOpenAIModelUnavailableAccountRepo(account *Account) *openAIModelUnavailableAccountRepo {
	return &openAIModelUnavailableAccountRepo{stubOpenAIAccountRepo: stubOpenAIAccountRepo{accounts: []Account{*snapshotOpenAIInferenceAttemptAccount(account)}}}
}

func (r *openAIModelUnavailableAccountRepo) SetOpenAIModelCooldownIfUnchanged(ctx context.Context, attempted *Account, model string, until time.Time, reason string) (bool, error) {
	r.attempts = append(r.attempts, snapshotOpenAIInferenceAttemptAccount(attempted))
	r.models = append(r.models, model)
	current, err := r.GetByID(ctx, attempted.ID)
	if err != nil {
		return false, err
	}
	if !current.Schedulable || current.Type != attempted.Type || current.Platform != attempted.Platform ||
		!reflect.DeepEqual(current.Credentials, attempted.Credentials) || !reflect.DeepEqual(current.ProxyID, attempted.ProxyID) ||
		!reflect.DeepEqual(OpenAIModelUnavailableRoute(current), OpenAIModelUnavailableRoute(attempted)) {
		return false, nil
	}
	setAccountModelRateLimitSnapshot(current, model, until, reason, time.Now())
	return true, nil
}

func (r *openAIModelUnavailableAccountRepo) requireModelCooldown(t *testing.T, model string) {
	t.Helper()
	require.Equal(t, []string{model}, r.models)
	a := &r.accounts[0]
	require.True(t, a.IsSchedulable())
	require.True(t, a.IsSchedulableForModel("unrelated-model"))
	require.False(t, a.IsSchedulableForModel(model))
	require.Equal(t, string(OpenAIModelUnavailableReason), a.modelRateLimitReason(model))
	require.WithinDuration(t, time.Now().Add(30*time.Minute), *a.modelRateLimitResetAt(model), 5*time.Second)
}

func TestOpenAIModelUnavailablePreservesSelectedPassthroughAccount(t *testing.T) {
	for _, accountType := range []string{AccountTypeOAuth, AccountTypeSetupToken} {
		t.Run(accountType, func(t *testing.T) {
			svc, account, c, recorder, upstream := oauthReliabilityModelUnavailableForwardFixture(t, true, true)
			account.Type = accountType
			repo := newOpenAIModelUnavailableAccountRepo(account)
			svc.accountRepo = repo
			result, err := svc.Forward(context.Background(), c, account, []byte(`{"model":"deepseek-v4-pro","instructions":"test","input":"hi","stream":false}`))
			require.Nil(t, result)
			require.Error(t, err)
			var failover *UpstreamFailoverError
			require.False(t, errors.As(err, &failover))
			require.Empty(t, upstream.requests)
			require.Equal(t, http.StatusBadRequest, recorder.Code)
			require.Equal(t, OpenAICodexUnsupportedModelMessage("deepseek-v4-pro"), gjson.GetBytes(recorder.Body.Bytes(), "error.message").String())
			require.Empty(t, repo.attempts)
			require.True(t, repo.accounts[0].IsSchedulable())
		})
	}
}

func TestOAuthReliabilityModelUnavailableTerminalUsageEvidence(t *testing.T) {
	for _, body := range []string{
		`{"error":` + oauthReliabilityModelError + `,"usage":` + oauthReliabilityModelUsage + `}`,
		`{"type":"response.failed","response":{"status":"failed","error":` + oauthReliabilityModelError + `,"usage":` + oauthReliabilityModelUsage + `}}`,
	} {
		for _, status := range []int{400, 502} {
			usage := openAIModelUnavailableUsage(status, []byte(body))
			require.NotNil(t, usage)
			require.Equal(t, OpenAIUsage{InputTokens: 11, OutputTokens: 3, CacheReadInputTokens: 4}, *usage)
		}
	}
	for _, body := range []string{
		`{"error":` + oauthReliabilityModelError + `,"usage":{"input_tokens":0,"output_tokens":0}}`,
		`{"error":` + oauthReliabilityModelError + `,"usage":{"input_tokens":11},"usage":{"input_tokens":3}}`,
		`{"output":"quoted model_not_found","usage":` + oauthReliabilityModelUsage + `}`,
		`{"error":{"type":"invalid_request_error","param":"input","code":"unsupported_model"},"usage":` + oauthReliabilityModelUsage + `}`,
	} {
		require.Nil(t, openAIModelUnavailableUsage(502, []byte(body)))
	}
}

func TestOAuthReliabilityModelUnavailableTerminalHTTPWriters(t *testing.T) {
	for _, protocol := range []string{openAIModelErrorResponses, openAIModelErrorChat, openAIModelErrorMessages} {
		for _, status := range []int{400, 502} {
			for _, committed := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%d/committed_%t", protocol, status, committed), func(t *testing.T) {
					path := map[string]string{openAIModelErrorResponses: "/v1/responses", openAIModelErrorChat: "/v1/chat/completions", openAIModelErrorMessages: "/v1/messages"}[protocol]
					c, rec := newOpenAIUpstreamErrorTestContext(t)
					c.Request = httptest.NewRequest(http.MethodPost, path, nil)
					if committed {
						c.Writer.Header().Set("Content-Type", "text/event-stream")
						c.Writer.WriteHeaderNow()
						MarkResponseCommitted(c)
					}
					body := `{"error":` + oauthReliabilityModelError + `,"usage":` + oauthReliabilityModelUsage + `}`
					resp := newOpenAIUpstreamErrorResponse(status, body)
					svc := &OpenAIGatewayService{}
					var result *OpenAIForwardResult
					var err error
					if protocol == openAIModelErrorResponses {
						result, err = svc.handleErrorResponse(context.Background(), resp, c, newOpenAIUpstreamErrorTestAccount(), nil, "gpt-5.2")
					} else if protocol == openAIModelErrorChat {
						result, err = svc.handleChatCompletionsErrorResponse(resp, c, newOpenAIUpstreamErrorTestAccount(), "gpt-5.2")
					} else {
						result, err = svc.handleAnthropicErrorResponse(resp, c, newOpenAIUpstreamErrorTestAccount(), "gpt-5.2")
					}
					require.Error(t, err)
					var failover *UpstreamFailoverError
					require.False(t, errors.As(err, &failover))
					require.NotNil(t, result)
					require.Equal(t, 11, result.Usage.InputTokens)
					require.Equal(t, 4, result.Usage.CacheReadInputTokens)
					require.Equal(t, 3, result.Usage.OutputTokens)
					require.Equal(t, status, c.GetInt(OpsUpstreamStatusCodeKey))
					require.Contains(t, rec.Body.String(), `"code":"model_not_found"`)
					require.Contains(t, rec.Body.String(), `"param":"model"`)
					require.NotContains(t, rec.Body.String(), "synthetic upstream detail")
					if committed {
						require.Equal(t, 200, rec.Code)
						stream, ok := GetOpsStreamError(c)
						require.True(t, ok)
						require.Equal(t, 400, stream.IntendedStatus)
					} else {
						require.Equal(t, 400, rec.Code)
					}
					before := rec.Body.String()
					writeOpenAIModelUnavailableTerminal(c, status, protocol)
					require.Equal(t, before, rec.Body.String(), "one terminal per turn")
				})
			}
		}
	}
}

func TestOAuthReliabilityModelUnavailableTerminalPublicForward(t *testing.T) {
	for _, protocol := range []string{openAIModelErrorResponses, openAIModelErrorChat, openAIModelErrorMessages} {
		for _, status := range []int{400, 502} {
			for _, stream := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%d/stream_%t", protocol, status, stream), func(t *testing.T) {
					path := map[string]string{openAIModelErrorResponses: "/v1/responses", openAIModelErrorChat: "/v1/chat/completions", openAIModelErrorMessages: "/v1/messages"}[protocol]
					request := fmt.Sprintf(`{"model":"gpt-5.2","stream":%t,"input":"hi","messages":[{"role":"user","content":"hi"}],"max_tokens":32}`, stream)
					body := `{"type":"response.failed","response":{"status":"failed","id":"resp_partial","error":` + oauthReliabilityModelError + `,"usage":` + oauthReliabilityModelUsage + `}}`
					upstream := &httpUpstreamRecorder{responses: []*http.Response{newOpenAIRejectedFieldTestResponse(status, body)}}
					svc := newOpenAIRejectedFieldTestService(upstream)
					account := newOpenAIOAuthNamespaceTestAccount()
					account.Extra["openai_oauth_responses_websockets_v2_mode"] = OpenAIWSIngressModeOff
					c := newOpenAIRejectedFieldTestContext([]byte(request))
					c.Request = httptest.NewRequest(http.MethodPost, path, strings.NewReader(request))
					c.Request.Header.Set("Content-Type", "application/json")
					var result *OpenAIForwardResult
					var err error
					if protocol == openAIModelErrorResponses {
						result, err = svc.Forward(context.Background(), c, account, []byte(request))
					} else if protocol == openAIModelErrorChat {
						result, err = svc.ForwardAsChatCompletions(context.Background(), c, account, []byte(request), "", "")
					} else {
						result, err = svc.ForwardAsAnthropic(context.Background(), c, account, []byte(request), "", "")
					}
					require.Error(t, err)
					require.NotNil(t, result)
					require.Len(t, upstream.bodies, 1)
					require.Equal(t, 11, result.Usage.InputTokens)
					require.Equal(t, 4, result.Usage.CacheReadInputTokens)
					require.Equal(t, 3, result.Usage.OutputTokens)
					require.Equal(t, "gpt-5.2", result.Model)
					require.Equal(t, stream, result.Stream)
					require.Equal(t, 400, c.Writer.Status())
					require.Equal(t, status, c.GetInt(OpsUpstreamStatusCodeKey))
				})
			}
		}
	}
}

func TestOAuthReliabilityModelUnavailableTerminalWSBridgeMetered(t *testing.T) {
	for _, status := range []int{400, 502} {
		body := `{"error":` + oauthReliabilityModelError + `,"usage":` + oauthReliabilityModelUsage + `}`
		upstream := &httpUpstreamRecorder{responses: []*http.Response{newOpenAIRejectedFieldTestResponse(status, body)}}
		svc := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream}
		c, _ := newOpenAIUpstreamErrorTestContext(t)
		payload := []byte(`{"type":"response.create","model":"gpt-5.2","instructions":"test","input":"hi"}`)
		var writes [][]byte
		result, err := svc.proxyOpenAIWSHTTPBridgeTurn(context.Background(), c, newOpenAIOAuthNamespaceTestAccount(), "synthetic", payload, len(payload), "gpt-5.2", "", "", "", "", 1, nil, func(body []byte) error { writes = append(writes, bytes.Clone(body)); return nil })
		require.Error(t, err)
		var failover *UpstreamFailoverError
		require.False(t, errors.As(err, &failover))
		require.NotNil(t, result)
		require.Equal(t, 11, result.Usage.InputTokens)
		require.Equal(t, 4, result.Usage.CacheReadInputTokens)
		require.Equal(t, 3, result.Usage.OutputTokens)
		require.Len(t, upstream.bodies, 1)
		require.Len(t, writes, 1)
		require.Equal(t, "model", gjson.GetBytes(writes[0], "response.error.param").String())
		require.Equal(t, "model_not_found", gjson.GetBytes(writes[0], "response.error.code").String())
		require.Equal(t, status, c.GetInt(OpsUpstreamStatusCodeKey))
	}
}

func TestOAuthReliabilityModelUnavailableTerminalNativeWSMetered(t *testing.T) {
	for _, stream := range []bool{false, true} {
		cfg := newOpenAIWSExecutionScopeTestConfig()
		cfg.Gateway.OpenAIWS.ModeRouterV2Enabled = true
		failed := []byte(`{"type":"response.failed","response":{"id":"resp_partial","status":"failed","output":[],"error":` + oauthReliabilityModelError + `,"usage":` + oauthReliabilityModelUsage + `}}`)
		capture := &openAIWSCaptureConn{events: [][]byte{failed}}
		pool := newOpenAIWSConnPool(cfg)
		pool.setClientDialerForTest(&openAIWSCaptureDialer{conn: capture})
		defer pool.Close()
		upstream := &httpUpstreamRecorder{}
		svc := &OpenAIGatewayService{cfg: cfg, openaiWSPool: pool, httpUpstream: upstream, toolCorrector: NewCodexToolCorrector(), tiboRouteDisabled: true}
		account := newOpenAIOAuthNamespaceTestAccount()
		account.Extra["responses_websockets_v2_enabled"] = true
		account.Extra["openai_oauth_responses_websockets_v2_mode"] = OpenAIWSIngressModeCtxPool
		repo := newOpenAIModelUnavailableAccountRepo(account)
		svc.accountRepo = repo
		body := []byte(fmt.Sprintf(`{"model":"gpt-5.2","stream":%t,"input":"hi"}`, stream))
		c := newOpenAIWSExecutionScopeTestContext(nil)
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		result, err := svc.Forward(ctx, c, account, body)
		cancel()
		require.Error(t, err)
		var failover *UpstreamFailoverError
		require.False(t, errors.As(err, &failover))
		require.NotNil(t, result)
		require.Equal(t, 11, result.Usage.InputTokens)
		require.Equal(t, 4, result.Usage.CacheReadInputTokens)
		require.Equal(t, 3, result.Usage.OutputTokens)
		require.Empty(t, upstream.bodies)
		require.Len(t, repo.attempts, 1)
		repo.requireModelCooldown(t, "gpt-5.2")
		capture.mu.Lock()
		require.Len(t, capture.writes, 1)
		capture.mu.Unlock()
		if !stream {
			require.Equal(t, 400, c.Writer.Status())
		}
		streamErr, ok := GetOpsStreamError(c)
		require.True(t, ok)
		require.Equal(t, 400, streamErr.IntendedStatus)
	}
}

type openAIModelRotationConn struct {
	*openAIWSCaptureConn
	beforeFailure func()
}

func (c *openAIModelRotationConn) ReadMessage(ctx context.Context) ([]byte, error) {
	message, err := c.openAIWSCaptureConn.ReadMessage(ctx)
	if err == nil && gjson.GetBytes(message, "type").String() == "response.failed" && c.beforeFailure != nil {
		c.beforeFailure()
	}
	return message, err
}

func TestOpenAIModelUnavailablePooledWebSocketPreservesReplacementAccount(t *testing.T) {
	for _, scenario := range []string{"refresh_token", "token_version", "in_flight_rejection"} {
		t.Run(scenario, func(t *testing.T) {
			cfg := newOpenAIWSExecutionScopeTestConfig()
			cfg.Gateway.OpenAIWS.ModeRouterV2Enabled = true
			cfg.Gateway.OpenAIWS.MaxConnsPerAccount = 1
			cfg.Gateway.OpenAIWS.StoreDisabledConnMode = openAIWSStoreDisabledConnModeOff
			completed := []byte(`{"type":"response.completed","response":{"id":"resp_model_anchor","status":"completed","model":"gpt-5.6-sol","output":[],"usage":{"input_tokens":1,"output_tokens":0}}}`)
			failed := []byte(`{"type":"response.failed","response":{"status":"failed","output":[],"error":` + oauthReliabilityModelError + `,"usage":` + oauthReliabilityModelUsage + `}}`)
			old := &openAIModelRotationConn{openAIWSCaptureConn: &openAIWSCaptureConn{events: [][]byte{completed, failed}}}
			newConn := &openAIWSCaptureConn{events: [][]byte{bytes.ReplaceAll(completed, []byte("resp_model_anchor"), []byte("resp_model_replacement"))}}
			dialer := &openAIWSQueueDialer{conns: []openAIWSClientConn{old, newConn}}
			pool := newOpenAIWSConnPool(cfg)
			pool.setClientDialerForTest(dialer)
			t.Cleanup(pool.Close)
			account := newOpenAIOAuthNamespaceTestAccount()
			account.Credentials["chatgpt_user_id"] = "synthetic-model-user"
			account.Extra["responses_websockets_v2_enabled"] = true
			account.Extra["openai_oauth_responses_websockets_v2_mode"] = OpenAIWSIngressModeCtxPool
			repo := newOpenAIModelUnavailableAccountRepo(account)
			upstream := &httpUpstreamRecorder{}
			svc := &OpenAIGatewayService{cfg: cfg, accountRepo: repo, openaiWSPool: pool, httpUpstream: upstream, toolCorrector: NewCodexToolCorrector(), tiboRouteDisabled: true}
			request := []byte(`{"model":"gpt-5.6-sol","stream":false,"input":"hi","prompt_cache_key":"model-credential-test"}`)
			ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
			defer cancel()
			forward := func(selected *Account) (*OpenAIForwardResult, error) {
				c := newOpenAIWSExecutionScopeTestContext(map[string]string{"session-id": "model-credential-session"})
				c.Set("api_key", &APIKey{ID: 61, UserID: 62})
				return svc.Forward(ctx, c, selected, request)
			}
			result, err := forward(account)
			require.NoError(t, err)
			require.NotNil(t, result)
			require.Equal(t, "resp_model_anchor", result.RequestID)
			require.True(t, repo.accounts[0].IsSchedulable())
			require.Equal(t, 1, dialer.DialCount())

			current := snapshotOAuthRefreshAccount(account)
			if scenario == "token_version" {
				current.Credentials["_token_version"] = int64(2)
			} else {
				current.Credentials["refresh_token"] = "replacement-refresh-token"
			}
			swap := func() { repo.accounts[0] = *snapshotOpenAIInferenceAttemptAccount(current) }
			wantOldWrites := 1
			if scenario == "in_flight_rejection" {
				wantOldWrites = 2
				// Reuse while authorized. Replace the repository record only
				// after turn two was written and before its metered rejection.
				old.beforeFailure = swap
				result, err = forward(account)
				require.Error(t, err)
				var retry *UpstreamFailoverError
				require.False(t, errors.As(err, &retry))
				require.Equal(t, 1, dialer.DialCount(), "the second turn must reuse the still-current socket")
				require.NotNil(t, result, "the old request must reach its upstream model rejection: %v", err)
				require.Equal(t, 11, result.Usage.InputTokens)
				require.Equal(t, 4, result.Usage.CacheReadInputTokens)
				require.Equal(t, 3, result.Usage.OutputTokens)
				// The unchanged-attempt CAS only sees the old credential. Its
				// guard must reject the write against the new repository row.
				require.Len(t, repo.attempts, 1)
				require.Equal(t, account.Credentials, repo.attempts[0].Credentials)
				require.NotEqual(t, current.Credentials, repo.attempts[0].Credentials)
			} else {
				// A delayed rejection paired with a new selection must not
				// even attempt a write against the replacement account.
				swap()
				ap := pool.getOrCreateAccountPool(account.ID)
				ap.mu.Lock()
				var oldAttempt openAIWSModelAttempt
				for _, conn := range ap.conns {
					oldAttempt = conn.modelAttempt
				}
				ap.mu.Unlock()
				require.Equal(t, openAIWSModelAttemptDigest(account), oldAttempt)
				svc.cooldownOpenAIWSModelUnavailable(ctx, current, oldAttempt, "gpt-5.6-sol")
				require.Empty(t, repo.attempts)
			}
			require.Equal(t, current.Credentials, repo.accounts[0].Credentials)
			require.True(t, repo.accounts[0].IsSchedulable(), "an old connection cannot cool down the replacement credential")
			require.True(t, repo.accounts[0].IsSchedulableForModel("gpt-5.6-sol"))
			result, err = forward(current)
			require.NoError(t, err)
			require.NotNil(t, result)
			require.Equal(t, "resp_model_replacement", result.RequestID)
			require.Equal(t, 2, dialer.DialCount(), "new credentials require a new handshake, even with the same bearer")
			countWrites := func(c *openAIWSCaptureConn) int {
				c.mu.Lock()
				defer c.mu.Unlock()
				return len(c.writes)
			}
			require.Equal(t, wantOldWrites, countWrites(old.openAIWSCaptureConn))
			require.Equal(t, 1, countWrites(newConn))
			require.Empty(t, upstream.bodies)
			require.True(t, repo.accounts[0].IsSchedulableForModel("gpt-5.6-sol"))
			require.Equal(t, current.Credentials, repo.accounts[0].Credentials)
		})
	}
}

func TestOAuthReliabilityModelUnavailableTerminalOutboundMetadata(t *testing.T) {
	for _, protocol := range []string{openAIModelErrorResponses, openAIModelErrorChat, openAIModelErrorMessages} {
		t.Run(protocol, func(t *testing.T) {
			request := []byte(`{"model":"gpt-5.2","stream":false,"input":"hi","messages":[{"role":"user","content":"hi"}],"max_tokens":32,"service_tier":"priority","reasoning":{"effort":"high"},"reasoning_effort":"high"}`)
			body := `{"type":"response.failed","response":{"id":"resp_partial","model":"gpt-5.2","service_tier":"default","status":"failed","error":` + oauthReliabilityModelError + `,"usage":` + oauthReliabilityModelUsage + `}}`
			upstream := &httpUpstreamRecorder{responses: []*http.Response{newOpenAIRejectedFieldTestResponse(502, body)}}
			svc := newOpenAIRejectedFieldTestService(upstream)
			account := newOpenAIRejectedFieldTestAccount()
			c := newOpenAIRejectedFieldTestContext(request)
			var result *OpenAIForwardResult
			var err error
			switch protocol {
			case openAIModelErrorResponses:
				result, err = svc.Forward(context.Background(), c, account, request)
			case openAIModelErrorChat:
				c.Request.URL.Path = "/v1/chat/completions"
				result, err = svc.ForwardAsChatCompletions(context.Background(), c, account, request, "", "")
			case openAIModelErrorMessages:
				c.Request.URL.Path = "/v1/messages"
				result, err = svc.ForwardAsAnthropic(context.Background(), c, account, request, "", "")
			}
			require.Error(t, err)
			require.NotNil(t, result)
			require.Len(t, upstream.bodies, 1)
			require.Equal(t, "gpt-5.2", result.UpstreamResponseModel)
			require.Equal(t, "default", result.UpstreamResponseServiceTier)
			tier := gjson.GetBytes(upstream.lastBody, "service_tier")
			if tier.Type == gjson.String && tier.String() != "" {
				require.NotNil(t, result.ServiceTier)
				require.Equal(t, tier.String(), *result.ServiceTier)
			} else {
				require.Nil(t, result.ServiceTier)
			}
			effort := gjson.GetBytes(upstream.lastBody, "reasoning.effort")
			if effort.Type == gjson.String && effort.String() != "" {
				require.NotNil(t, result.ReasoningEffort)
				require.Equal(t, effort.String(), *result.ReasoningEffort)
			}
		})
	}
}

func TestOAuthReliabilityModelUnavailableTerminalBridgeBareErrorUsage(t *testing.T) {
	wire := "data: " + `{"type":"error","error":` + oauthReliabilityModelError + `,"usage":` + oauthReliabilityModelUsage + `}` + "\n\n"
	response := newOpenAIRejectedFieldTestResponse(200, wire)
	response.Header.Set("Content-Type", "text/event-stream")
	upstream := &httpUpstreamRecorder{responses: []*http.Response{response}}
	svc := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream}
	c, _ := newOpenAIUpstreamErrorTestContext(t)
	payload := []byte(`{"type":"response.create","model":"gpt-5.2","instructions":"test","input":"hi"}`)
	var writes [][]byte
	result, err := svc.proxyOpenAIWSHTTPBridgeTurn(context.Background(), c, newOpenAIOAuthNamespaceTestAccount(), "synthetic", payload, len(payload), "gpt-5.2", "", "", "", "", 1, nil, func(body []byte) error {
		writes = append(writes, bytes.Clone(body))
		return nil
	})
	require.Error(t, err)
	var failover *UpstreamFailoverError
	require.False(t, errors.As(err, &failover))
	require.NotNil(t, result)
	require.Equal(t, 11, result.Usage.InputTokens)
	require.Equal(t, 4, result.Usage.CacheReadInputTokens)
	require.Equal(t, 3, result.Usage.OutputTokens)
	require.Len(t, upstream.bodies, 1)
	require.Len(t, writes, 1)
	require.Equal(t, "response.failed", gjson.GetBytes(writes[0], "type").String())
	require.Equal(t, "model", gjson.GetBytes(writes[0], "response.error.param").String())
	require.Equal(t, "model_not_found", gjson.GetBytes(writes[0], "response.error.code").String())
	require.NotContains(t, string(writes[0]), "synthetic upstream detail")
	require.Equal(t, 200, c.GetInt(OpsUpstreamStatusCodeKey))
	streamErr, ok := GetOpsStreamError(c)
	require.True(t, ok)
	require.Equal(t, 400, streamErr.IntendedStatus)
}
