//go:build unit

package service

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

func TestOpenAIReasoningEffortNoneFinalModels(t *testing.T) {
	for _, model := range []string{"gpt-6-astra", "gpt-6.1-sol", "gpt-6.2-sol", "gpt-6.2-astra", "gpt-6.3-astra"} {
		for _, route := range []string{"responses", "passthrough", "chat", "messages"} {
			t.Run(model+"/"+route, func(t *testing.T) {
				body := oauthReliabilityContractBody(route, false)
				field := "reasoning.effort"
				if route == "chat" {
					field = "reasoning_effort"
				} else if route == "messages" {
					field = "output_config.effort"
				}
				var err error
				for path, v := range map[string]string{"model": model, field: "none", "instructions": "fixture"} {
					body, err = sjson.SetBytes(body, path, v)
					require.NoError(t, err)
				}
				original := bytes.Clone(body)
				upstream := &httpUpstreamRecorder{resp: openAICompatSSECompletedResponse("resp_effort_none", model)}
				svc := newOpenAIRejectedFieldTestService(upstream)
				account := newOpenAIOAuthNamespaceTestAccount()
				account.Extra["openai_passthrough"] = route == "passthrough"
				c, _ := oauthReliabilityContractContext("/v1/"+route, body)
				requested := CanonicalRequestedReasoningEffort(body, model)
				require.NotNil(t, requested)
				require.Equal(t, "none", *requested)
				c.Request = c.Request.WithContext(WithRequestedReasoningEffort(c.Request.Context(), *requested))
				result, err := oauthReliabilityContractForward(svc, c, account, route, body)
				require.NoError(t, err)
				require.Equal(t, original, body)
				require.Len(t, upstream.bodies, 1)
				require.Equal(t, "low", gjson.GetBytes(upstream.lastBody, "reasoning.effort").String())
				require.NotNil(t, result)
				require.Equal(t, requested, RequestedReasoningEffortFromContext(c.Request.Context()))
				require.NotNil(t, result.ReasoningEffort)
				require.Equal(t, "low", *result.ReasoningEffort)
			})
		}
	}
}

func TestOpenAIReasoningEffortCompatibilityBoundaries(t *testing.T) {
	account := newOpenAIOAuthNamespaceTestAccount()
	explicit := []byte(`{"reasoning":{"effort":"none"}}`)
	for _, model := range []string{"gpt-6.1-terra", "gpt-6-sol", "gpt-6.3-sol", "gpt-6.3-astra-preview", "gpt-6.2-sol-other", "custom"} {
		body, changed, err := normalizeOpenAIExplicitNone(account, model, explicit, "")
		require.NoError(t, err)
		require.False(t, changed, model)
		require.Equal(t, explicit, body)
	}
	const target = "gpt-6.3-astra"
	for _, source := range []string{`{"model":"gpt-6.3-astra-none"}`, `{"reasoning":{"effort":"minimal"}}`, `{"thinking":{"type":"disabled"}}`, `{"input":[{"role":"user","content":"none"}]}`, `{"reasoning":{"effort":null}}`, `{"reasoning":{"effort":"disabled"}}`} {
		body, changed, err := normalizeOpenAIExplicitNone(account, target, []byte(source), "")
		require.NoError(t, err)
		require.False(t, changed)
		require.Equal(t, source, string(body))
	}
	for _, provider := range []*Account{nil, rawChatCompletionsTestAccount(), {Platform: PlatformGrok, Type: AccountTypeOAuth}} {
		body, changed, err := normalizeOpenAIExplicitNone(provider, target, explicit, "")
		require.NoError(t, err)
		require.False(t, changed)
		require.Equal(t, explicit, body)
	}
	body, changed, err := normalizeOpenAIExplicitNone(account, target, explicit, "minimal")
	require.ErrorContains(t, err, "group limit")
	require.False(t, changed)
	require.Equal(t, explicit, body)
	_, err = normalizeOpenAIWSEffort(account, explicit, target, &OpenAIWSIngressHooks{MaxReasoningEffort: "minimal"})
	require.ErrorContains(t, err, "group limit")
}

func TestOpenAIReasoningEffortCompatibilityActiveUpdate(t *testing.T) {
	const target = "gpt-6.2-sol"
	body := []byte(`{"model":"gpt-6.2-sol","reasoning":{"effort":"high"},"input":[{"type":"configuration_update","reasoning":{"effort":"none"}},{"type":"function_call_output","call_id":"call_a","output":"keep","n":9007199254740993},{"type":"configuration_update","reasoning":{"effort":"\u006eone"}}]}`)
	account := newOpenAIOAuthNamespaceTestAccount()
	out, err := normalizeOpenAIWSEffort(account, body, target, nil)
	require.NoError(t, err)
	require.Equal(t, bytes.Replace(body, []byte(`"\u006eone"`), []byte(`"low"`), 1), out)
	require.Equal(t, "none", *CanonicalRequestedReasoningEffort(body, target))
	require.Equal(t, "low", *extractOpenAIReasoningEffortFromBody(out, target))
	require.Equal(t, "low", *extractOpenAIReasoningEffortFromView(newOpenAIRequestView(out), target))
	var decoded map[string]any
	require.NoError(t, decodeOpenAIJSONUseNumber(out, &decoded))
	require.Equal(t, "low", *extractOpenAIReasoningEffort(decoded, target))
	again, err := normalizeOpenAIWSEffort(account, out, target, nil)
	require.NoError(t, err)
	require.Equal(t, out, again)
}
