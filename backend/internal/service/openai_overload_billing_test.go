//go:build unit

package service

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
)

const overloadBillingPrompt = `{"model":"gpt-5.6-luna","messages":[{"role":"user","content":"synthetic request"}],"stream":true}`
const overloadBillingError = `{"type":"error","code":"server_is_overloaded","message":"Our servers are currently overloaded."}`
const overloadBillingProgress = `{"type":"response.output_item.added","item":{"type":"reasoning","encrypted_content":"opaque","summary":[]}}`

func overloadBillingFailed(usage string) string {
	if usage != "" {
		usage = `,"usage":` + usage
	}
	return `{"type":"response.failed","response":{"status":"failed","error":{"code":"server_is_overloaded","message":"Our servers are currently overloaded."}` + usage + `}}`
}

func overloadBillingResponse(frames ...string) *http.Response {
	body := "data: " + strings.Join(frames, "\n\ndata: ") + "\n\n"
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(body))}
}

func TestOverloadBillingChatFailureWithoutOutput(t *testing.T) {
	for _, tc := range []struct {
		name, typ string
		frames    []string
		want      int
	}{
		{"no_charge_on_opaque_progress", AccountTypeOAuth, []string{overloadBillingProgress, overloadBillingFailed("")}, 0},
		{"bare_error", AccountTypeOAuth, []string{overloadBillingProgress, overloadBillingError}, 0},
		{"explicit_zero", AccountTypeOAuth, []string{overloadBillingProgress, overloadBillingFailed(`{"input_tokens":0,"output_tokens":0}`)}, 0},
		{"role_only", AccountTypeAPIKey, []string{`{"type":"response.created","response":{"id":"resp_synth"}}`, overloadBillingFailed("")}, 0},
		{"real_input", AccountTypeOAuth, []string{overloadBillingProgress, overloadBillingFailed(`{"input_tokens":37,"output_tokens":0}`)}, 37},
		{"progressive", AccountTypeOAuth, []string{`{"type":"response.in_progress","response":{"usage":{"input_tokens":31}}}`, overloadBillingFailed(`{"input_tokens":0,"output_tokens":0}`)}, 31},
		{"paired_real", AccountTypeOAuth, []string{overloadBillingProgress, overloadBillingError, overloadBillingFailed(`{"input_tokens":37,"output_tokens":0}`)}, 37},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, rec := gatewayAuditNewContext(false)
			svc := &OpenAIGatewayService{cfg: &config.Config{}}
			result, err := svc.handleChatStreamingResponse(overloadBillingResponse(tc.frames...), c, &Account{ID: 1, Platform: PlatformOpenAI, Type: tc.typ}, "gpt-5.6-luna", "gpt-5.6-luna", "gpt-5.6-luna", time.Now(), []byte(overloadBillingPrompt))
			require.Error(t, err)
			var retry *UpstreamFailoverError
			require.False(t, errors.As(err, &retry), "already reached the replay boundary")
			require.Contains(t, rec.Body.String(), "overloaded")
			if tc.want == 0 {
				require.Nil(t, result, "nil result prevents settlement of a zero-product overload")
			} else {
				require.NotNil(t, result)
				require.Equal(t, tc.want, result.Usage.InputTokens)
				require.Zero(t, result.Usage.OutputTokens)
			}
		})
	}
}

func TestOverloadBillingChatEvidence(t *testing.T) {
	const delta = `{"type":"response.output_text.delta","delta":"useful partial answer"}`
	const tool = `{"type":"response.output_item.added","item":{"type":"function_call","call_id":"call_synthetic","name":"lookup","arguments":""}}`
	const whitespace = `{"type":"response.output_text.delta","delta":"   "}`
	for _, tc := range []struct {
		name, progress, terminal, source, decision string
		effective                                  bool
	}{
		{"metadata", overloadBillingProgress, overloadBillingFailed(""), "absent", "skip_estimate", false},
		{"whitespace", whitespace, overloadBillingFailed(""), "absent", "skip_estimate", false},
		{"zero", overloadBillingProgress, overloadBillingFailed(`{"input_tokens":0,"output_tokens":0}`), "upstream_zero", "skip_estimate", false},
		{"invalid", overloadBillingProgress, overloadBillingFailed(`{"input_tokens":"700"}`), "invalid", "skip_estimate", false},
		{"negative", overloadBillingProgress, overloadBillingFailed(`{"input_tokens":-3}`), "invalid", "skip_estimate", false},
		{"empty_usage", overloadBillingProgress, overloadBillingFailed(`{}`), "invalid", "skip_estimate", false},
		{"real", overloadBillingProgress, overloadBillingFailed(`{"input_tokens":53}`), "upstream", "metered", false},
		{"tool", tool, overloadBillingFailed(""), "estimated", "preserve_partial", true},
		{"partial", delta, overloadBillingFailed(""), "estimated", "preserve_partial", true},
		{"partial_real", delta, overloadBillingFailed(`{"input_tokens":53}`), "upstream", "metered", true},
		{"bare", overloadBillingProgress, overloadBillingError, "absent", "skip_estimate", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := gatewayAuditNewContext(false)
			svc := &OpenAIGatewayService{cfg: &config.Config{}}
			result, err := svc.handleChatStreamingResponse(overloadBillingResponse(tc.progress, tc.terminal), c, &Account{ID: 1, Platform: PlatformOpenAI, Type: AccountTypeOAuth}, "gpt-5.6-luna", "gpt-5.6-luna", "gpt-5.6-luna", time.Now(), []byte(overloadBillingPrompt))
			require.Error(t, err)
			switch tc.decision {
			case "metered":
				require.NotNil(t, result)
				require.Equal(t, 53, result.Usage.InputTokens)
				require.Zero(t, result.Usage.OutputTokens)
			case "preserve_partial":
				require.NotNil(t, result)
				require.Positive(t, result.Usage.InputTokens)
			default:
				require.Nil(t, result)
			}
			if result != nil {
				require.Equal(t, tc.effective, result.FirstTokenMs != nil)
			}
			entry := &OpsInsertErrorLogInput{UpstreamErrors: oauthReplayOpsEvents(t, c)}
			require.NoError(t, SanitizeOpsUpstreamErrorsForQueue(entry))
			require.NotNil(t, entry.UpstreamErrorsJSON)
			events, err := ParseOpsUpstreamErrors(*entry.UpstreamErrorsJSON)
			require.NoError(t, err)
			require.Len(t, events, 1)
			require.Equal(t, &OpsOverloadBilling{Terminal: "overload", UsageSource: tc.source, Decision: tc.decision, EffectiveOutput: tc.effective}, events[0].Billing)
		})
	}
}

func TestOverloadBillingChatOrdinaryInterruptAndRecovery(t *testing.T) {
	for _, tc := range []struct {
		name               string
		frames             []string
		cancelled, success bool
	}{
		{"ordinary_interrupt", []string{overloadBillingProgress}, false, false},
		{"cancelled", []string{overloadBillingProgress, `{"type":"response.cancelled","response":{"status":"cancelled","usage":{"input_tokens":17}}}`}, true, true},
		{"generic_failure", []string{overloadBillingProgress, `{"type":"response.failed","response":{"error":{"code":"server_error","message":"Unknown failure"}}}`}, false, false},
		{"successful_recovery", []string{overloadBillingProgress, overloadBillingError, `{"type":"response.output_text.delta","delta":"recovered"}`, `{"type":"response.completed","response":{"status":"completed","usage":{"input_tokens":17}}}`}, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := gatewayAuditNewContext(tc.cancelled)
			svc := &OpenAIGatewayService{cfg: &config.Config{}}
			result, err := svc.handleChatStreamingResponse(overloadBillingResponse(tc.frames...), c, &Account{ID: 1, Platform: PlatformOpenAI, Type: AccountTypeOAuth}, "gpt-5.6-luna", "gpt-5.6-luna", "gpt-5.6-luna", time.Now(), []byte(overloadBillingPrompt))
			if tc.name == "ordinary_interrupt" {
				require.Error(t, err)
				var retry *UpstreamFailoverError
				require.NotErrorAs(t, err, &retry)
				require.Nil(t, result, "truncated opaque reasoning carries neither output nor usage")
				require.Equal(t, "skip_estimate", oauthReplayOpsEvents(t, c)[0].Billing.Decision)
				return
			}
			require.NotNil(t, result)
			if tc.success {
				require.Equal(t, 17, result.Usage.InputTokens)
				if !tc.cancelled {
					require.NoError(t, err)
				}
			} else {
				require.Error(t, err)
				require.Positive(t, result.Usage.InputTokens)
			}
		})
	}
}

func TestOverloadBillingResponses(t *testing.T) {
	for _, route := range []string{"responses", "passthrough"} {
		for _, tc := range []struct {
			name, usage string
			want        int
		}{
			{"absent", "", 0}, {"real", `{"input_tokens":37,"output_tokens":0}`, 37}, {"zero", `{"input_tokens":0}`, 0}, {"invalid", `{"input_tokens":"44"}`, 0},
		} {
			t.Run(route+"/"+tc.name, func(t *testing.T) {
				upstream := &httpUpstreamRecorder{resp: overloadBillingResponse(overloadBillingProgress, `{"type":"response.output_text.delta","delta":" "}`, overloadBillingFailed(tc.usage))}
				svc := newOpenAIImageGenerationControlTestService(upstream)
				c, _ := newOpenAIImageGenerationControlTestContext(true, "synthetic-audit")
				account := newOpenAIImageGenerationControlTestAccount()
				account.Extra = map[string]any{"openai_passthrough": route == "passthrough"}
				result, err := svc.Forward(c.Request.Context(), c, account, []byte(`{"model":"gpt-5.5","stream":true,"input":"synthetic request"}`))
				require.Error(t, err)
				require.Len(t, upstream.requests, 1)
				if tc.want == 0 {
					require.Nil(t, result)
				} else {
					require.NotNil(t, result)
					require.Equal(t, tc.want, result.Usage.InputTokens)
					require.Zero(t, result.Usage.OutputTokens)
				}
				events := oauthReplayOpsEvents(t, c)
				require.Len(t, events, 1)
				require.NotNil(t, events[0].Billing)
				require.False(t, events[0].Billing.EffectiveOutput)
			})
		}
	}
}

func TestOverloadBillingTransportErrors(t *testing.T) {
	const body = `{"error":{"code":"server_is_overloaded","message":"Our servers are currently overloaded."},"usage":{"input_tokens":39,"output_tokens":0}}`
	for _, route := range []string{"chat", "raw", "responses", "passthrough"} {
		t.Run(route, func(t *testing.T) {
			upstream := &httpUpstreamRecorder{resp: &http.Response{StatusCode: http.StatusServiceUnavailable, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}}
			svc := newOpenAIImageGenerationControlTestService(upstream)
			c, _ := newOpenAIImageGenerationControlTestContext(true, "synthetic-audit")
			account := newOpenAIImageGenerationControlTestAccount()
			account.Extra = map[string]any{"openai_passthrough": route == "passthrough", "openai_responses_supported": true}
			var result *OpenAIForwardResult
			var err error
			chat := []byte(`{"model":"gpt-5.5","messages":[{"role":"user","content":"synthetic request"}]}`)
			switch route {
			case "chat":
				result, err = svc.ForwardAsChatCompletions(c.Request.Context(), c, account, chat, "", "")
			case "raw":
				result, err = svc.forwardAsRawChatCompletions(c.Request.Context(), c, account, chat, "")
			default:
				result, err = svc.Forward(c.Request.Context(), c, account, []byte(`{"model":"gpt-5.5","input":"synthetic request"}`))
			}
			require.Error(t, err)
			var failover *UpstreamFailoverError
			require.False(t, errors.As(err, &failover))
			require.Len(t, upstream.requests, 1)
			require.NotNil(t, result)
			require.Equal(t, 39, result.Usage.InputTokens)
			require.Zero(t, result.Usage.OutputTokens)
			events := oauthReplayOpsEvents(t, c)
			require.Len(t, events, 1)
			require.Equal(t, &OpsOverloadBilling{Terminal: "overload", UsageSource: "upstream", Decision: "metered"}, events[0].Billing)
		})
	}
	for _, payload := range []string{
		`{"error":{"code":"server_is_overloaded","usage":{"input_tokens":9}}}`,
		`{"error":{"code":"server_is_overloaded"},"data":{"usage":{"input_tokens":9}}}`,
		`{"error":{"code":"server_is_overloaded"},"usage":{"input_tokens":"9"}}`,
		`{"error":{"code":"server_is_overloaded"},"usage":{"input_tokens":0}}`,
		`{"error":{"code":"unknown"},"usage":{"input_tokens":9}}`,
	} {
		require.Nil(t, openAIHTTPOverloadBilling(newOpenAIImageGenerationControlTestAccount(), []byte(payload)))
	}
}

func TestOverloadBillingBareAndMeteredTerminal(t *testing.T) {
	for _, route := range []string{"responses_stream", "responses_passthrough_stream", "responses_buffered", "responses_passthrough_buffered", "chat_stream", "chat_buffered"} {
		t.Run(route, func(t *testing.T) {
			body := "data: " + overloadBillingError + "\n\ndata: " + overloadBillingFailed(`{"input_tokens":51,"output_tokens":0}`) + "\n\n"
			usage, err := gatewayAuditRunRoute(t, route, body)
			var retry *UpstreamFailoverError
			require.Error(t, err)
			require.False(t, errors.As(err, &retry))
			require.NotNil(t, usage)
			require.Equal(t, 51, usage.InputTokens)
			require.Zero(t, usage.OutputTokens)
		})
	}
}

func TestOverloadBillingRawChatFirstToken(t *testing.T) {
	const role = `{"choices":[{"delta":{"role":"assistant","content":""}}]}`
	const usage = `{"choices":[],"usage":{"prompt_tokens":17,"completion_tokens":0}}`
	const failure = `{"error":{"code":"server_is_overloaded","message":"Our servers are currently overloaded."}}`
	for _, tc := range []struct {
		name                       string
		frames                     []string
		visible, failed, unmetered bool
	}{
		{"empty", []string{role, usage, "[DONE]"}, false, false, false},
		{"tool", []string{role, `{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"name":"lookup"}}]}}]}`, usage, "[DONE]"}, true, false, false},
		{"text", []string{role, `{"choices":[{"delta":{"content":"answer"}}]}`, usage, "[DONE]"}, true, false, false},
		{"failed_no_usage", []string{role, failure, "[DONE]"}, false, true, true},
		{"failed_usage", []string{role, failure, usage, "[DONE]"}, false, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := gatewayAuditNewContext(false)
			svc := &OpenAIGatewayService{cfg: &config.Config{}}
			result, err := svc.streamRawChatCompletions(c, overloadBillingResponse(tc.frames...), newOpenAIImageGenerationControlTestAccount(), "gpt-5.5", "gpt-5.5", "gpt-5.5", nil, nil, time.Now(), len(overloadBillingPrompt))
			if tc.failed {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			if tc.unmetered {
				require.Nil(t, result)
			} else {
				require.NotNil(t, result)
				require.Equal(t, tc.visible, result.FirstTokenMs != nil)
				require.Equal(t, 17, result.Usage.InputTokens)
				require.Zero(t, result.Usage.OutputTokens)
			}
		})
	}
}

func TestOverloadBillingBridge503(t *testing.T) {
	const payload = `{"error":{"code":"server_is_overloaded","message":"Our servers are currently overloaded."},"usage":{"input_tokens":39,"output_tokens":0}}`
	body := []byte(`{"type":"response.create","model":"gpt-5.6-sol","input":"synthetic request"}`)
	upstream := &httpUpstreamSequenceRecorder{responses: []*http.Response{{StatusCode: http.StatusServiceUnavailable, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(payload))}}}
	svc := newOpenAIRejectedFieldTestService(nil)
	svc.httpUpstream = upstream
	c, _ := oauthReliabilityContractContext("/v1/responses", body)
	var writes []string
	result, err := svc.proxyOpenAIWSHTTPBridgeTurn(c.Request.Context(), c, newOpenAIOAuthNamespaceTestAccount(), "synthetic-token", body, len(body), "gpt-5.6-sol", "", "", "", "", 1, nil, func(message []byte) error {
		writes = append(writes, string(message))
		return nil
	})
	require.Error(t, err)
	var failover *UpstreamFailoverError
	require.False(t, errors.As(err, &failover))
	require.Equal(t, 1, upstream.callCount)
	require.NotNil(t, result)
	require.True(t, result.OpenAIWSMode)
	require.Equal(t, "response.failed", result.UpstreamTerminalEvent)
	require.Equal(t, 39, result.Usage.InputTokens)
	require.Zero(t, result.Usage.OutputTokens)
	require.Len(t, writes, 1)
	require.Contains(t, writes[0], "response.failed")
	require.NotContains(t, writes[0], "server_is_overloaded")
	events := oauthReplayOpsEvents(t, c)
	require.Len(t, events, 1)
	require.Equal(t, &OpsOverloadBilling{Terminal: "overload", UsageSource: "upstream", Decision: "metered", Outcome: "partial", ReviewRequired: true, Turn: 1, Attempt: 1}, events[0].Billing)
}

func TestOverloadBillingJSON200Chat(t *testing.T) {
	for _, stream := range []bool{true, false} {
		c, _ := gatewayAuditNewContext(false)
		svc := &OpenAIGatewayService{cfg: &config.Config{}}
		account := newOpenAIImageGenerationControlTestAccount()
		resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(overloadBillingFailed(`{"input_tokens":47,"output_tokens":0}`)))}
		var result *OpenAIForwardResult
		var err error
		if stream {
			result, err = svc.handleChatStreamingResponse(resp, c, account, "gpt-5.5", "gpt-5.5", "gpt-5.5", time.Now(), []byte(overloadBillingPrompt))
		} else {
			result, err = svc.handleChatBufferedStreamingResponse(resp, c, account, "gpt-5.5", "gpt-5.5", "gpt-5.5", time.Now())
		}
		require.Error(t, err)
		var retry *UpstreamFailoverError
		require.False(t, errors.As(err, &retry))
		require.NotNil(t, result)
		require.Nil(t, result.FirstTokenMs)
		require.Equal(t, 47, result.Usage.InputTokens)
		require.Zero(t, result.Usage.OutputTokens)
	}
}

func TestOverloadBillingOnlyKnownVocabulary(t *testing.T) {
	for _, bad := range []*OpsOverloadBilling{
		{Terminal: "private", Decision: "skip_estimate", UsageSource: "absent"},
		{Terminal: "overload", Decision: "private", UsageSource: "absent"},
		{Terminal: "overload", Decision: "skip_estimate", UsageSource: "private"},
	} {
		entry := &OpsInsertErrorLogInput{UpstreamErrors: []*OpsUpstreamErrorEvent{{Message: "synthetic failure", Billing: bad}}}
		require.NoError(t, SanitizeOpsUpstreamErrorsForQueue(entry))
		require.NotNil(t, entry.UpstreamErrorsJSON)
		require.NotContains(t, *entry.UpstreamErrorsJSON, "billing")
		require.NotContains(t, *entry.UpstreamErrorsJSON, "private")
	}
	events, err := ParseOpsUpstreamErrors(`[{"kind":"http_error","message":"legacy failure"}]`)
	require.NoError(t, err)
	require.Len(t, events, 1)
	require.Nil(t, events[0].Billing)
}

func TestOverloadBillingMalformedTerminalKeepsProgressiveUsage(t *testing.T) {
	const prior = `{"type":"response.in_progress","response":{"usage":{"input_tokens":43,"output_tokens":2}}}`
	for _, tc := range []struct{ name, usage string }{
		{"object", `{"input_tokens":{},"output_tokens":29}`},
		{"fraction", `{"input_tokens":37.9,"output_tokens":29}`},
		{"string", `{"input_tokens":"37","output_tokens":29}`},
		{"negative", `{"input_tokens":-1,"output_tokens":29}`},
		{"nested", `{"input_tokens":37,"input_tokens_details":{"cached_tokens":{}}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			failed := overloadBillingFailed(tc.usage)
			account := newOpenAIImageGenerationControlTestAccount()
			b := openAIHTTPOverloadEvidence(account, []byte(failed))
			require.NotNil(t, b)
			require.Equal(t, "invalid", b.source)
			require.Nil(t, openAIHTTPOverloadBilling(account, []byte(failed)))
			for _, route := range []string{"chat_stream", "chat_buffered", "responses_stream", "responses_buffered", "responses_passthrough_stream", "responses_passthrough_buffered"} {
				t.Run(route, func(t *testing.T) {
					usage, err := gatewayAuditRunRoute(t, route, "data: "+prior+"\n\ndata: "+failed+"\n\n")
					require.Error(t, err)
					require.NotNil(t, usage)
					require.Equal(t, 43, usage.InputTokens)
					require.Equal(t, 2, usage.OutputTokens)
				})
			}
		})
	}
}

func TestOverloadBillingHTTPAuditWithoutMetering(t *testing.T) {
	for _, tc := range []struct{ name, extra string }{
		{"absent", ""},
		{"upstream_zero", `,"usage":{"input_tokens":0,"output_tokens":0}`},
		{"invalid", `,"usage":{"input_tokens":{},"output_tokens":0}`},
	} {
		for _, route := range []string{"chat", "responses", "passthrough"} {
			t.Run(route+"/"+tc.name, func(t *testing.T) {
				payload := `{"error":{"code":"server_is_overloaded","message":"Our servers are currently overloaded."}` + tc.extra + `}`
				account := newOpenAIImageGenerationControlTestAccount()
				require.Nil(t, openAIHTTPOverloadBilling(account, []byte(payload)), "diagnostics cannot force a metered terminal")
				upstream := &httpUpstreamRecorder{resp: &http.Response{StatusCode: http.StatusServiceUnavailable, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(payload))}}
				svc := newOpenAIImageGenerationControlTestService(upstream)
				c, _ := newOpenAIImageGenerationControlTestContext(true, "synthetic-audit")
				account.Extra = map[string]any{"openai_passthrough": route == "passthrough", "openai_responses_supported": true}
				var result *OpenAIForwardResult
				var err error
				if route == "chat" {
					result, err = svc.ForwardAsChatCompletions(c.Request.Context(), c, account, []byte(`{"model":"gpt-5.5","messages":[{"role":"user","content":"synthetic request"}]}`), "", "")
				} else {
					result, err = svc.Forward(c.Request.Context(), c, account, []byte(`{"model":"gpt-5.5","input":"synthetic request"}`))
				}
				var retry *UpstreamFailoverError
				require.ErrorAs(t, err, &retry)
				require.Nil(t, result)
				require.Len(t, upstream.requests, 1)
				events := oauthReplayOpsEvents(t, c)
				require.Len(t, events, 1)
				require.Equal(t, &OpsOverloadBilling{Terminal: "overload", UsageSource: tc.name, Decision: "skip_estimate"}, events[0].Billing)
			})
		}
	}
}

// Converted requests must settle positive upstream usage exactly once, before
// the generic 503 failover path, and still speak the client's error protocol.
func TestOverloadBillingConvertedHTTP503(t *testing.T) {
	for _, tc := range []struct {
		name, clientPath, upstreamPath, usage string
	}{
		{"responses_chat", "/v1/responses", "/v1/chat/completions", `{"prompt_tokens":39,"completion_tokens":0}`},
		{"messages_chat", "/v1/messages", "/v1/chat/completions", `{"prompt_tokens":39,"completion_tokens":0}`},
		{"messages_responses", "/v1/messages", "/v1/responses", `{"input_tokens":39,"output_tokens":0}`},
	} {
		for _, mode := range []string{"metered", "absent"} {
			t.Run(tc.name+"/"+mode, func(t *testing.T) {
				payload := `{"error":{"code":"server_is_overloaded","message":"Our servers are currently overloaded."}`
				if mode == "metered" {
					payload += `,"usage":` + tc.usage
				}
				upstream := &httpUpstreamRecorder{resp: &http.Response{
					StatusCode: http.StatusServiceUnavailable,
					Header:     http.Header{"Content-Type": {"application/json"}, "X-Request-Id": {"synthetic-503"}},
					Body:       io.NopCloser(strings.NewReader(payload + "}")),
				}}
				svc := newOpenAIImageGenerationControlTestService(upstream)
				c, rec := newOpenAIImageGenerationControlTestContext(true, "synthetic-audit")
				c.Request.URL.Path = tc.clientPath
				account := newOpenAIImageGenerationControlTestAccount()
				account.Extra = map[string]any{"openai_responses_supported": tc.upstreamPath == "/v1/responses"}
				var result *OpenAIForwardResult
				var err error
				if tc.clientPath == "/v1/messages" {
					result, err = svc.ForwardAsAnthropic(c.Request.Context(), c, account, []byte(`{"model":"gpt-5.5","max_tokens":32,"messages":[{"role":"user","content":"synthetic request"}],"stream":true}`), "", "")
				} else {
					result, err = svc.Forward(c.Request.Context(), c, account, []byte(`{"model":"gpt-5.5","input":"synthetic request","stream":true}`))
				}
				require.Error(t, err)
				require.Len(t, upstream.requests, 1)
				require.Equal(t, tc.upstreamPath, upstream.requests[0].URL.Path)
				events := oauthReplayOpsEvents(t, c)
				require.Len(t, events, 1)
				var retry *UpstreamFailoverError
				if mode == "absent" {
					require.ErrorAs(t, err, &retry)
					require.Nil(t, result)
					require.False(t, IsResponseCommitted(c))
					require.Equal(t, &OpsOverloadBilling{Terminal: "overload", UsageSource: "absent", Decision: "skip_estimate"}, events[0].Billing)
					return
				}
				require.False(t, errors.As(err, &retry))
				require.NotNil(t, result)
				require.Equal(t, "synthetic-503", result.RequestID)
				require.Equal(t, "response.failed", result.UpstreamTerminalEvent)
				require.Equal(t, tc.upstreamPath, result.UpstreamEndpoint)
				require.True(t, result.Stream)
				require.Equal(t, 39, result.Usage.InputTokens)
				require.Zero(t, result.Usage.OutputTokens)
				require.Equal(t, &OpsOverloadBilling{Terminal: "overload", UsageSource: "upstream", Decision: "metered"}, events[0].Billing)
				require.True(t, IsResponseCommitted(c))
				require.Equal(t, http.StatusServiceUnavailable, rec.Code)
				if tc.clientPath == "/v1/messages" {
					require.JSONEq(t, `{"type":"error","error":{"type":"overloaded_error","message":"Upstream is overloaded"}}`, rec.Body.String())
				} else {
					require.JSONEq(t, `{"error":{"type":"upstream_error","message":"Upstream is overloaded"}}`, rec.Body.String())
				}
			})
		}
	}
}

func TestOverloadBillingBareErrorBoundedWithoutEOF(t *testing.T) {
	c, _ := gatewayAuditNewContext(false)
	svc := &OpenAIGatewayService{cfg: &config.Config{}}
	r, w := io.Pipe()
	defer w.Close()
	defer r.Close()
	resp := overloadBillingResponse()
	resp.Body = r
	done := make(chan error, 1)
	go func() {
		_, err := io.WriteString(w, "data: "+overloadBillingProgress+"\n\ndata: "+overloadBillingError+"\n\n")
		done <- err
	}()
	guard := time.AfterFunc(5*time.Second, func() { _ = w.CloseWithError(io.ErrUnexpectedEOF) })
	defer guard.Stop()
	start := time.Now()
	result, err := svc.handleChatStreamingResponse(resp, c, &Account{ID: 1, Platform: PlatformOpenAI, Type: AccountTypeOAuth}, "gpt-5.6-luna", "gpt-5.6-luna", "gpt-5.6-luna", start, []byte(overloadBillingPrompt))
	require.NoError(t, <-done)
	require.Error(t, err)
	require.Nil(t, result)
	require.GreaterOrEqual(t, time.Since(start), openAIWSErrorSettlementTimeout)
	require.Less(t, time.Since(start), 4*time.Second)
}

// Exercise the public forwards. All three clients can target the same raw
// Chat endpoint. A 200 error must be classified before the typed Chat decoder
// drops its error field or coerces a malformed usage value.
func TestOverloadBillingRawChatHTTP200(t *testing.T) {
	const (
		failure    = `{"error":{"code":"server_is_overloaded","message":"synthetic-private"}`
		role       = `{"id":"chatcmpl-synthetic","choices":[{"index":0,"delta":{"role":"assistant","content":""}}]}`
		text       = `{"id":"chatcmpl-synthetic","choices":[{"index":0,"delta":{"content":"partial answer"}}]}`
		usage      = `{"prompt_tokens":39,"completion_tokens":0}`
		usageFrame = `{"choices":[],"usage":` + usage + `}`
		invalid    = `,"usage":{"prompt_tokens":"81","completion_tokens":9}}`
	)
	for _, path := range []string{"/v1/chat/completions", "/v1/responses", "/v1/messages"} {
		for _, tc := range []struct {
			name             string
			stream           bool
			body             string
			frames           []string
			source, decision string
			visible          bool
		}{
			{"json_metered", false, failure + `,"usage":` + usage + `}`, nil, "upstream", "metered", false},
			{"json_absent", false, failure + "}", nil, "absent", "skip_estimate", false},
			{"json_zero", false, failure + `,"usage":{"prompt_tokens":0}}`, nil, "upstream_zero", "skip_estimate", false},
			{"json_invalid", false, failure + invalid, nil, "invalid", "skip_estimate", false},
			{"stream_multiline_json", true, failure + ",\n\"usage\":" + usage + "}", nil, "upstream", "metered", false},
			{"sse_embedded", true, "", []string{role, failure + `,"usage":` + usage + `}`, "[DONE]"}, "upstream", "metered", false},
			{"sse_after_error", true, "", []string{failure + "}", usageFrame, "[DONE]"}, "upstream", "metered", false},
			{"sse_prior_usage", true, "", []string{usageFrame, failure + invalid, "[DONE]"}, "upstream", "metered", false},
			{"sse_invalid", true, "", []string{role, failure + invalid, "[DONE]"}, "invalid", "skip_estimate", false},
			{"sse_echo", true, "", []string{role, failure + `,"data":{"usage":` + usage + `}}`, "[DONE]"}, "absent", "skip_estimate", false},
			{"sse_absent", true, "", []string{role, failure + "}", "[DONE]"}, "absent", "skip_estimate", false},
			{"sse_partial", true, "", []string{text, failure + "}", "[DONE]"}, "absent", "preserve_partial", true},
			{"sse_partial_metered", true, "", []string{text, failure + "}", usageFrame, "[DONE]"}, "upstream", "metered", true},
			{"json_success", false, `{"id":"chatcmpl-synthetic","object":"chat.completion","model":"gpt-5.5","choices":[{"index":0,"message":{"role":"assistant","content":"server_is_overloaded"},"finish_reason":"stop"}],"usage":` + usage + `}`, nil, "", "", true},
			{"sse_success", true, "", []string{role, `{"id":"chatcmpl-synthetic","choices":[{"index":0,"delta":{"content":"server_is_overloaded"},"finish_reason":"stop"}]}`, usageFrame, "[DONE]"}, "", "", true},
		} {
			t.Run(strings.TrimPrefix(path, "/v1/")+"/"+tc.name, func(t *testing.T) {
				resp := overloadBillingResponse(tc.frames...)
				if tc.body != "" {
					resp.Header.Set("Content-Type", "application/json; charset=utf-8")
					resp.Body = io.NopCloser(strings.NewReader(tc.body))
				}
				resp.Header.Set("x-request-id", "synthetic-200")
				upstream := &httpUpstreamRecorder{resp: resp}
				svc := newOpenAIImageGenerationControlTestService(upstream)
				svc.cfg.Gateway.LogUpstreamErrorBody = true
				c, rec := newOpenAIImageGenerationControlTestContext(true, "synthetic-audit")
				c.Request.URL.Path = path
				account := newOpenAIImageGenerationControlTestAccount()
				account.Extra = map[string]any{"openai_responses_supported": false}
				stream := "false"
				if tc.stream {
					stream = "true"
				}
				chat := []byte(`{"model":"gpt-5.5","max_tokens":32,"messages":[{"role":"user","content":"synthetic request"}],"stream":` + stream + `}`)
				var result *OpenAIForwardResult
				var err error
				switch path {
				case "/v1/messages":
					result, err = svc.ForwardAsAnthropic(c.Request.Context(), c, account, chat, "", "")
				case "/v1/responses":
					result, err = svc.Forward(c.Request.Context(), c, account, []byte(`{"model":"gpt-5.5","input":"synthetic request","stream":`+stream+`}`))
				default:
					result, err = svc.ForwardAsChatCompletions(c.Request.Context(), c, account, chat, "", "")
				}
				require.Len(t, upstream.requests, 1)
				require.Equal(t, "/v1/chat/completions", upstream.requests[0].URL.Path)
				wire := rec.Body.String()
				if tc.decision == "" {
					require.NoError(t, err)
					require.NotNil(t, result)
					require.Equal(t, 39, result.Usage.InputTokens)
					require.Contains(t, wire, "server_is_overloaded")
					require.NotContains(t, wire, "response.failed")
					require.NotContains(t, wire, "event: error")
					if tc.stream {
						require.NotNil(t, result.FirstTokenMs)
						require.Contains(t, wire, map[string]string{"/v1/responses": "response.completed", "/v1/messages": "message_stop", "/v1/chat/completions": "[DONE]"}[path])
					}
					return
				}
				require.Error(t, err)
				var replay *UpstreamFailoverError
				require.False(t, errors.As(err, &replay))
				require.True(t, IsResponseCommitted(c))
				require.NotContains(t, err.Error(), "synthetic-private")
				require.NotContains(t, wire, "synthetic-private")
				require.NotContains(t, wire, "response.completed")
				require.NotContains(t, wire, "message_stop")
				require.NotContains(t, wire, "[DONE]")
				require.Contains(t, wire, "Upstream is overloaded")
				require.Equal(t, tc.visible, strings.Contains(wire, "partial answer"))
				if tc.stream {
					require.Equal(t, http.StatusOK, rec.Code)
					require.Contains(t, rec.Header().Get("Content-Type"), "text/event-stream")
					terminal := map[string]string{"/v1/responses": "event: response.failed", "/v1/messages": "event: error", "/v1/chat/completions": `"type":"upstream_error"`}[path]
					require.Equal(t, 1, strings.Count(wire, terminal))
				} else {
					require.Equal(t, http.StatusServiceUnavailable, rec.Code)
					if path == "/v1/messages" {
						require.JSONEq(t, `{"type":"error","error":{"type":"overloaded_error","message":"Upstream is overloaded"}}`, wire)
					} else {
						require.JSONEq(t, `{"error":{"type":"upstream_error","message":"Upstream is overloaded"}}`, wire)
					}
				}
				events := oauthReplayOpsEvents(t, c)
				require.Len(t, events, 1)
				require.NotContains(t, events[0].Message+events[0].Detail, "synthetic-private")
				require.Equal(t, &OpsOverloadBilling{Terminal: "overload", UsageSource: tc.source, Decision: tc.decision, EffectiveOutput: tc.visible}, events[0].Billing)
				if tc.decision == "skip_estimate" {
					require.Nil(t, result)
					return
				}
				require.NotNil(t, result)
				require.Equal(t, "response.failed", result.UpstreamTerminalEvent)
				require.Equal(t, "synthetic-200", result.RequestID)
				require.Equal(t, "/v1/chat/completions", result.UpstreamEndpoint)
				require.Equal(t, tc.stream, result.Stream)
				require.Equal(t, tc.visible, result.FirstTokenMs != nil)
				if tc.source == "upstream" {
					require.Equal(t, 39, result.Usage.InputTokens)
				} else {
					require.Zero(t, result.Usage.InputTokens)
				}
				require.Zero(t, result.Usage.OutputTokens)
			})
		}
	}
}

func TestOverloadBillingRawChatBoundedWithoutEOF(t *testing.T) {
	c, rec := newOpenAIImageGenerationControlTestContext(true, "synthetic-audit")
	svc := &OpenAIGatewayService{cfg: &config.Config{}}
	r, w := io.Pipe()
	defer r.Close()
	defer w.Close()
	resp := overloadBillingResponse()
	resp.Body = r
	done := make(chan error, 1)
	go func() {
		_, err := io.WriteString(w, "data: "+`{"error":{"code":"server_is_overloaded"}}`+"\n\ndata: "+`{"choices":[],"usage":{"prompt_tokens":17}}`+"\n\n")
		done <- err
	}()
	guard := time.AfterFunc(5*time.Second, func() { _ = w.CloseWithError(io.ErrUnexpectedEOF) })
	defer guard.Stop()
	start := time.Now()
	result, err := svc.streamRawChatCompletions(c, resp, newOpenAIImageGenerationControlTestAccount(), "gpt-5.5", "gpt-5.5", "gpt-5.5", nil, nil, start, len(overloadBillingPrompt))
	require.NoError(t, <-done)
	require.Error(t, err)
	require.NotNil(t, result)
	require.Equal(t, 17, result.Usage.InputTokens)
	require.Nil(t, result.FirstTokenMs)
	require.Contains(t, rec.Body.String(), "Upstream is overloaded")
	require.Less(t, time.Since(start), 4*time.Second)
}

func TestOverloadBillingExecutedToolBlocksHTTPReplay(t *testing.T) {
	for _, route := range []string{"responses", "passthrough"} {
		t.Run(route, func(t *testing.T) {
			const payload = `{"error":{"code":"server_is_overloaded"},"response":{"output":[{"type":"function_call","name":"synthetic"}]}}`
			upstream := &httpUpstreamRecorder{resp: &http.Response{StatusCode: http.StatusServiceUnavailable, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(payload))}}
			svc := newOpenAIImageGenerationControlTestService(upstream)
			c, _ := newOpenAIImageGenerationControlTestContext(true, "synthetic-audit")
			account := newOpenAIImageGenerationControlTestAccount()
			account.Extra = map[string]any{"openai_passthrough": route == "passthrough", "openai_responses_supported": true}
			start := OpenAIAttemptEvents(c)
			result, err := svc.Forward(c.Request.Context(), c, account, []byte(`{"model":"gpt-5.5","input":"synthetic request"}`))
			require.Error(t, err)
			var retry *UpstreamFailoverError
			require.False(t, errors.As(err, &retry))
			require.Len(t, upstream.requests, 1)
			if result != nil {
				require.False(t, openAIUsageHasTokens(&result.Usage))
			}
			require.True(t, OpenAIAttemptOverloaded(c, start, account.ID))
			require.False(t, OpenAIAttemptOverloaded(c, start, account.ID+1))
			require.False(t, OpenAIAttemptOverloaded(c, OpenAIAttemptEvents(c), account.ID))
			appendOpsUpstreamError(c, OpsUpstreamErrorEvent{AccountID: account.ID, Kind: "http_error"})
			require.False(t, OpenAIAttemptOverloaded(c, start, account.ID))
		})
	}
}
