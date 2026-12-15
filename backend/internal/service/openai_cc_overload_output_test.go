//go:build unit

package service

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestOpenAIChatOverloadOutputBoundary(t *testing.T) {
	account := &Account{Platform: PlatformOpenAI}
	for _, tc := range []struct {
		name, choice string
		output       bool
	}{
		{"message text", `{"message":{"role":"assistant","content":"answer"}}`, true},
		{"reasoning", `{"delta":{"reasoning_content":"reason"}}`, true},
		{"reasoning text", `{"message":{"reasoning_text":"reason"}}`, true},
		{"content parts", `{"message":{"content":[{"type":"text","text":"answer"}]}}`, true},
		{"audio", `{"delta":{"audio":{"data":"YWJj"}}}`, true},
		{"image", `{"message":{"images":[{"type":"image_url","image_url":{"url":"synthetic"}}]}}`, true},
		{"invocation", `{"message":{"tool_calls":[{"type":"function","function":{"name":"lookup","arguments":""}}]}}`, true},
		{"custom", `{"delta":{"tool_calls":[{"type":"custom","custom":{"input":"call"}}]}}`, true},
		{"legacy", `{"delta":{"function_call":{"name":"invoke"}}}`, true},
		{"role", `{"message":{"role":"assistant"}}`, false},
		{"empty", `{"delta":{"content":"  ","tool_calls":[{"index":0,"function":{"arguments":""}}]}}`, false},
		{"heartbeat", `{"delta":{},"finish_reason":null}`, false},
		{"empty audio", `{"message":{"audio":{"transcript":"","data":""}}}`, false},
		{"empty part", `{"delta":{"content":[{"type":"text","text":""}]}}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := `{"error":{"code":"server_is_overloaded","message":"error prose"},"choices":[{},` + tc.choice + `],"data":{"choices":[{"message":{"content":"echo"}}]}}`
			evidence := openAIHTTPOverloadEvidence(account, []byte(body))
			require.NotNil(t, evidence)
			require.Equal(t, tc.output, evidence.effectiveOutput)
			require.Equal(t, !tc.output, evidence.skipEstimate())
			require.Equal(t, tc.output, openAIHTTPOverloadBilling(account, []byte(body)) != nil)
			stream := ccOverloadFailure{openAIOverloadBilling: newOpenAIOverloadBilling(account)}
			require.True(t, stream.observeChunk(body))
			require.Equal(t, tc.output, stream.effectiveOutput)
			require.Equal(t, !tc.output, stream.skipEstimate())
		})
	}
}

func TestOpenAIChatOverloadSameEnvelopeCannotReplay(t *testing.T) {
	const (
		message = `{"message":{"role":"assistant","tool_calls":[{"type":"function","function":{"name":"synthetic_lookup","arguments":"{}"}}]}}`
		delta   = `{"delta":{"content":"synthetic_output"}}`
		usage   = `,"usage":{"prompt_tokens":39,"completion_tokens":0}`
	)
	for _, path := range []string{"/v1/chat/completions", "/v1/responses", "/v1/messages"} {
		for _, tc := range []struct {
			name          string
			status        int
			stream        bool
			choice, usage string
		}{
			{"http503_tool", 503, false, message, ""},
			{"http503_metered", 503, false, message, usage},
			{"json_tool", 200, false, message, ""},
			{"json_metered", 200, false, message, usage},
			{"sse_text", 200, true, delta, ""},
			{"sse_metered_tool", 200, true, message, usage},
		} {
			t.Run(strings.TrimPrefix(path, "/v1/")+"/"+tc.name, func(t *testing.T) {
				body := `{"error":{"code":"server_is_overloaded"},"choices":[` + tc.choice + `]` + tc.usage + `}`
				resp := overloadBillingResponse(body, "[DONE]")
				resp.StatusCode = tc.status
				resp.Header.Set("x-request-id", "synthetic-mixed")
				stream := "true"
				if !tc.stream {
					stream = "false"
					resp.Header.Set("Content-Type", "application/json")
					resp.Body = io.NopCloser(strings.NewReader(body))
				}
				upstream := &httpUpstreamRecorder{resp: resp}
				svc := newOpenAIImageGenerationControlTestService(upstream)
				c, rec := newOpenAIImageGenerationControlTestContext(true, "synthetic-audit")
				c.Request.URL.Path = path
				account := newOpenAIImageGenerationControlTestAccount()
				account.Extra = map[string]any{"openai_responses_supported": false}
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
				require.Error(t, err)
				var replay *UpstreamFailoverError
				require.False(t, errors.As(err, &replay))
				require.True(t, IsResponseCommitted(c))
				require.NotNil(t, result)
				require.Equal(t, "synthetic-mixed", result.RequestID)
				require.Equal(t, "response.failed", result.UpstreamTerminalEvent)
				require.Nil(t, result.FirstTokenMs)
				for _, hidden := range []string{"synthetic_lookup", "synthetic_output", "response.completed", "message_stop", "[DONE]"} {
					require.NotContains(t, rec.Body.String(), hidden)
				}
				events := oauthReplayOpsEvents(t, c)
				require.Len(t, events, 1)
				billing := events[0].Billing
				require.NotNil(t, billing)
				require.True(t, billing.EffectiveOutput)
				if tc.usage != "" {
					require.Equal(t, "metered", billing.Decision)
					require.Equal(t, 39, result.Usage.InputTokens)
				} else {
					require.Equal(t, "preserve_partial", billing.Decision)
					require.Zero(t, result.Usage.InputTokens)
				}
				require.Zero(t, result.Usage.OutputTokens)
			})
		}
	}
}
