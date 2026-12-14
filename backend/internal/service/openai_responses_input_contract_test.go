//go:build unit

package service

import (
	"bytes"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestOpenAIResponsesInputCompatibilityRejectsLossyArrays(t *testing.T) {
	const message = `{"type":"message","role":"user","content":[{"type":"input_text","text":"fixture"}]},`
	body := []byte(`{"model":"gpt-6.3-astra","instructions":"fixture","input":[` + strings.Repeat(message, 85) + `{"type":"reasoning","summary":[],"content":[{"type":"input_text","text":"synthetic private marker"}]}]}`)
	original := bytes.Clone(body)
	for _, route := range []string{"responses", "passthrough", "chat", "ws", "public"} {
		t.Run(route, func(t *testing.T) {
			c, rec := oauthReliabilityContractContext("/v1/"+route, body)
			account := newOpenAIOAuthNamespaceTestAccount()
			account.Extra["openai_passthrough"] = route == "passthrough"
			if route == "ws" {
				_, err := prepareOpenAIFinalWSProtocol(c, account, "gpt-6.3-astra", body, false)
				require.Error(t, err)
				require.Equal(t, "input[85].content", openAIProtocolValidationParam(err))
				require.NotContains(t, err.Error(), "private marker")
				return
			}
			if route == "public" {
				account = newOpenAIRejectedFieldTestAccount()
				account.Credentials["base_url"] = "https://api.openai.com"
			}
			upstream := &httpUpstreamRecorder{resp: openAICompatSSECompletedResponse("resp_incompatible", "gpt-6.3-astra")}
			result, err := oauthReliabilityContractForward(newOpenAIRejectedFieldTestService(upstream), c, account, route, body)
			require.Error(t, err)
			require.Nil(t, result)
			require.Empty(t, upstream.requests)
			require.Equal(t, http.StatusBadRequest, rec.Code)
			require.Equal(t, "input[85].content", gjson.Get(rec.Body.String(), "error.param").String())
			require.NotContains(t, rec.Body.String(), "private marker")
			require.Equal(t, original, body)
		})
	}
}

func TestOpenAIResponsesInputCompatibilityPreservesNativeReasoning(t *testing.T) {
	body := []byte(`{"model":"gpt-6.3-astra","instructions":"fixture","input":[{"type":"reasoning","id":"rs_fixture","summary":[],"content":[{"type":"reasoning_text","text":"synthetic native content"}],"encrypted_content":"opaque"},{"type":"message","role":"user","content":[{"type":"input_text","text":"fixture"}]}]}`)
	for _, route := range []string{"responses", "passthrough", "chat"} {
		t.Run(route, func(t *testing.T) {
			c, _ := oauthReliabilityContractContext("/v1/"+route, body)
			account := newOpenAIOAuthNamespaceTestAccount()
			account.Extra["openai_passthrough"] = route == "passthrough"
			upstream := &httpUpstreamRecorder{resp: openAICompatSSECompletedResponse("resp_native", "gpt-6.3-astra")}
			_, err := oauthReliabilityContractForward(newOpenAIRejectedFieldTestService(upstream), c, account, route, body)
			require.NoError(t, err)
			require.Len(t, upstream.requests, 1)
			require.Equal(t, "synthetic native content", gjson.GetBytes(upstream.lastBody, "input.0.content.0.text").String())
			require.Equal(t, "fixture", gjson.GetBytes(upstream.lastBody, "input.1.content.0.text").String())
		})
	}
}

func TestOpenAIResponsesInputCompatibilityKnownUnavailable(t *testing.T) {
	const msg = "The 'gpt-6.3-sol' model is not supported when using Codex with a ChatGPT account."
	require.True(t, isOpenAIModelUnavailableError(http.StatusBadRequest, []byte(`{"detail":"`+msg+`"}`)))
	require.False(t, isOpenAIModelUnavailableError(http.StatusBadRequest, []byte(`{"input":"`+msg+`"}`)))
	body := OpenAIModelUnavailableClientErrorBody()
	require.Equal(t, "model", gjson.GetBytes(body, "error.param").String())
	require.Equal(t, "model_not_found", gjson.GetBytes(body, "error.code").String())
	require.NotContains(t, string(body), "gpt-6.3-sol")
}

func TestOpenAIResponsesInputCompatibilityRejectsRetryAndRedactsIndex(t *testing.T) {
	const rejection = `{"type":"invalid_request_error","code":"array_above_max_length","param":"input[85].content","message":"Invalid 'input[85].content': array too long. Expected an array with maximum length 0, but got an array with length 1 instead. synthetic private marker","trace":"synthetic private marker"}`
	for _, event := range []string{
		`{"type":"error","status":400,"error":` + rejection + `}`,
		`{"type":"response.failed","response":{"id":"resp_array","status":"failed","usage":{"input_tokens":11},"error":` + rejection + `}}`,
	} {
		original := []byte(event)
		sanitized, changed := normalizeOpenAIParameterErrorClientEvent(original)
		require.True(t, changed)
		require.NotContains(t, string(sanitized), "private marker")
		require.Contains(t, string(sanitized), "input[85].content")
		require.Contains(t, string(sanitized), "array_above_max_length")
		require.Equal(t, gjson.Get(event, "response.usage").Raw, gjson.GetBytes(sanitized, "response.usage").Raw)
		require.Equal(t, gjson.Get(event, "response.id").Raw, gjson.GetBytes(sanitized, "response.id").Raw)
		require.Equal(t, event, string(original))
		for _, invalid := range []string{
			strings.Replace(event, "input[85]", "input[86]", 1),
			strings.Replace(event, "array_above_max_length", "unknown", 1),
			strings.Replace(event, "maximum length 0", "maximum length 10", 1),
			strings.Replace(event, `"type":"invalid_request_error"`, `"code":"unknown","type":"invalid_request_error"`, 1),
			event[:len(event)-2],
			`{"type":"response.output_text.delta","delta":` + rejection + `}`,
		} {
			out, changed := normalizeOpenAIParameterErrorClientEvent([]byte(invalid))
			require.False(t, changed)
			require.Equal(t, invalid, string(out))
		}
	}
}

func TestOpenAIResponsesInputCompatibilityStoreFalsePreservesVisibleContent(t *testing.T) {
	const visible = `{"type":"reasoning","summary":[{"type":"summary_text","text":"summary"}],"content":[{"type":"reasoning_text","text":"retain"}],"opaque":9007199254740993}`
	const user = `{"type":"message","role":"user","content":"continue"}`
	check := func(t *testing.T, result []byte) {
		t.Helper()
		require.Equal(t, int64(2), gjson.GetBytes(result, "input.#").Int())
		require.Equal(t, "reasoning", gjson.GetBytes(result, "input.0.type").String())
		require.Equal(t, "retain", gjson.GetBytes(result, "input.0.content.0.text").String())
		require.Equal(t, "summary", gjson.GetBytes(result, "input.0.summary.0.text").String())
		require.Equal(t, "9007199254740993", gjson.GetBytes(result, "input.0.opaque").Raw)
		require.Equal(t, "continue", gjson.GetBytes(result, "input.1.content").String())
	}
	t.Run("raw_and_decoded", func(t *testing.T) {
		for _, compact := range []bool{false, true} {
			store := `"store":false,`
			if compact {
				store = ""
			}
			body := []byte(`{` + store + `"input":[{"type":"reasoning","content":[],"id":"rs_drop"},{"type":"item_reference","id":"rs_drop"},` + visible + `,` + user + `]}`)
			original := bytes.Clone(body)
			for _, normalize := range []func([]byte, bool) ([]byte, bool, error){normalizeOpenAIAPIKeyStoreFalseReasoningReplay, normalizeOpenAIAPIKeyStoreFalseReasoningReplayDecoded} {
				out, changed, err := normalize(body, compact)
				require.NoError(t, err)
				require.True(t, changed)
				check(t, out)
				require.Equal(t, original, body)
			}
		}
	})
	for _, transport := range []string{"http", "ws"} {
		for _, provider := range []string{"compatible", "public"} {
			t.Run(transport+"/"+provider, func(t *testing.T) {
				account := newOpenAIRejectedFieldTestAccount()
				if provider == "public" {
					account.Credentials["base_url"] = "https://api.openai.com"
				}
				body := []byte(`{"model":"gpt-5.5","store":false,"stream":false,"input":[` + visible + `,` + user + `]}`)
				if transport == "ws" {
					body = bytes.Replace(body, []byte(`"stream":false`), []byte(`"type":"response.create"`), 1)
				}
				original := bytes.Clone(body)
				if transport == "ws" {
					prepared, err := prepareOpenAIFinalWSProtocol(nil, account, "gpt-5.5", body, false)
					if provider == "public" {
						require.ErrorContains(t, err, "input[0].content")
						require.Equal(t, original, prepared)
					} else {
						require.NoError(t, err)
						out, _, err := normalizeOpenAIResponsesWebSocketCompatibilityBody(prepared, account, false)
						require.NoError(t, err)
						check(t, out)
					}
				} else {
					upstream := &httpUpstreamRecorder{resp: newOpenAIRejectedFieldTestResponse(http.StatusOK, `{"output":[],"usage":{"input_tokens":1,"output_tokens":1}}`)}
					c, rec := oauthReliabilityContractContext("/v1/responses", body)
					_, err := oauthReliabilityContractForward(newOpenAIRejectedFieldTestService(upstream), c, account, "responses", body)
					if provider == "public" {
						require.ErrorContains(t, err, "input[0].content")
						require.Equal(t, http.StatusBadRequest, rec.Code)
						require.Empty(t, upstream.requests)
					} else {
						require.NoError(t, err)
						require.Len(t, upstream.requests, 1)
						check(t, upstream.lastBody)
					}
				}
				require.Equal(t, original, body)
			})
		}
	}
}

func TestOpenAIResponsesReplayRejectsLossyCrossModeFailover(t *testing.T) {
	const item = `{"type":"reasoning","encrypted_content":"opaque marker","content":[{"type":"reasoning_text","text":"visible marker"}]}`
	for _, tc := range []struct{ input, param string }{
		{`[{"type":"message","content":"hello"},` + item + `]`, "input[1].content"},
		{item, "input.content"},
	} {
		body := []byte(`{"model":"gpt-5.5","input":` + tc.input + `}`)
		original := bytes.Clone(body)
		out, changed, err := SanitizeOpenAICrossModeFailoverReasoning(body)
		require.ErrorContains(t, err, tc.param)
		require.NotContains(t, err.Error(), "marker")
		require.False(t, changed)
		require.Nil(t, out)
		require.Equal(t, original, body)
	}
	for _, content := range []string{"null", "[]"} {
		body := []byte(`{"input":[{"type":"reasoning","encrypted_content":"opaque","content":` + content + `},{"type":"message","content":"keep"}]}`)
		out, changed, err := SanitizeOpenAICrossModeFailoverReasoning(body)
		require.NoError(t, err)
		require.True(t, changed)
		require.Equal(t, int64(1), gjson.GetBytes(out, "input.#").Int())
		require.Equal(t, "keep", gjson.GetBytes(out, "input.0.content").String())
	}
}
