package service

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// These requests reproduce the stored single-turn HTTP conditions without
// contacting a live model. Assertions cover the actual core transport boundary.
func TestDiagnosticOAuthHTTPAcceptanceRequestPreservation(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, fixture := range []string{"e14", "e25", "e14-tools", "e25-tools"} {
		for _, client := range []string{"generic", "codex"} {
			t.Run(fixture+"/"+client, func(t *testing.T) {
				body, err := os.ReadFile(filepath.Join("testdata", "diagnostic_http_responses", fixture+".request.json"))
				require.NoError(t, err)
				sent := diagnosticForwardHTTPFixture(t, body, client)
				var expected, after map[string]json.RawMessage
				require.NoError(t, json.Unmarshal(body, &expected))
				require.NoError(t, json.Unmarshal(sent, &after))
				expected["model"] = json.RawMessage(`"gpt-6.3-astra"`)
				for key, value := range expected {
					require.JSONEq(t, string(value), string(after[key]), "unexpected upstream field %s", key)
				}
				require.JSONEq(t, `["reasoning.encrypted_content"]`, string(after["include"]))
				// 官方 builder 总会序列化这几个字段（ensureCodexResponsesDefaults）；
				// 缺省时按官方值补，不改变已显式给定的值。client_metadata 由
				// Codex turn-metadata 投影注入（OAuth 账号的规范出线字段）。
				allowedAdded := map[string]bool{
					"include":             true,
					"tool_choice":         true,
					"parallel_tool_calls": true,
					"reasoning":           true,
					"client_metadata":     true,
				}
				var added []string
				for key := range after {
					if _, exists := expected[key]; !exists {
						require.True(t, allowedAdded[key], "unexpected injected field %s", key)
						added = append(added, key)
					}
				}
				t.Logf("fixture %s routed to gpt-6.3-astra with added fields %v", fixture, added)
			})
		}
	}
}

func TestDiagnosticOAuthHTTPExplicitToolsAndIncludePreservation(t *testing.T) {
	gin.SetMode(gin.TestMode)
	body := []byte(`{"model":"gpt-6-astra","instructions":"Preserve 中文 <tag> & literal input.","input":[{"role":"user","content":[{"type":"input_text","text":"Compute the fixture value."}]}],"reasoning":{"effort":"xhigh"},"tools":[{"type":"function","name":"fixture_math","description":"Compute a fixture expression.","parameters":{"type":"object","properties":{"expression":{"type":"string"}},"required":["expression"],"additionalProperties":false},"strict":true}],"tool_choice":"auto","parallel_tool_calls":false,"include":["message.output_text.logprobs","reasoning.encrypted_content"],"text":{"format":{"type":"text"},"verbosity":"medium"},"store":false,"stream":true}`)
	for _, model := range []string{"gpt-6-astra", "gpt-6.2-astra", "gpt-5.4"} {
		t.Run(model, func(t *testing.T) {
			request := ReplaceModelInBody(body, model)
			sent := diagnosticForwardHTTPModelFixture(t, request, "generic", model)
			var expected, after map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(request, &expected))
			require.NoError(t, json.Unmarshal(sent, &after))
			if model != "gpt-5.4" {
				expected["model"] = json.RawMessage(`"gpt-6.3-astra"`)
				// The target rejects logprobs when reasoning is enabled.
				expected["include"] = json.RawMessage(`["reasoning.encrypted_content"]`)
			}
			for _, field := range []string{"input", "instructions", "reasoning", "tools", "tool_choice", "parallel_tool_calls", "include", "text", "model", "store", "stream"} {
				require.JSONEq(t, string(expected[field]), string(after[field]), "unexpected upstream field %s", field)
			}
		})
	}
}

func TestDiagnosticOAuthHTTPC01FullHistoryOnlyRemovesAssistantID(t *testing.T) {
	gin.SetMode(gin.TestMode)
	body, err := os.ReadFile(filepath.Join("testdata", "diagnostic_http_responses", "c01-full-history-redacted.request.json"))
	require.NoError(t, err)
	for _, client := range []string{"generic", "codex"} {
		t.Run(client, func(t *testing.T) {
			sent := diagnosticForwardHTTPFixture(t, body, client)
			var expected map[string]any
			require.NoError(t, decodeOpenAIJSONUseNumber(body, &expected))
			expected["model"] = "gpt-6.3-astra"
			input, ok := expected["input"].([]any)
			require.True(t, ok)
			require.Len(t, input, 3)
			assistant, ok := input[1].(map[string]any)
			require.True(t, ok)
			require.Equal(t, "message", assistant["type"])
			require.Equal(t, "assistant", assistant["role"])
			require.Equal(t, "final_answer", assistant["phase"])
			require.Equal(t, "completed", assistant["status"])
			require.Contains(t, assistant, "id")
			delete(assistant, "id")
			// 官方 builder 总会序列化这些字段（ensureCodexResponsesDefaults），
			// 缺省时按官方值补齐，与出站模型一起纳入整包比对。
			if _, ok := expected["tool_choice"]; !ok {
				expected["tool_choice"] = "auto"
			}
			if _, ok := expected["parallel_tool_calls"]; !ok {
				expected["parallel_tool_calls"] = openAIRequestBodyHasToolsMap(expected)
			}
			if _, ok := expected["reasoning"]; !ok {
				expected["reasoning"] = map[string]any{}
			}
			if _, ok := expected["include"]; !ok {
				expected["include"] = []any{"reasoning.encrypted_content"}
			}
			expectedBody, err := json.Marshal(expected)
			require.NoError(t, err)
			// client_metadata 是运行时派生的 Codex turn-metadata 投影（OAuth 规范
			// 出线字段）：断言它已注入为对象，然后从整包对比中剔除。
			var actual map[string]any
			require.NoError(t, decodeOpenAIJSONUseNumber(sent, &actual))
			injected, ok := actual["client_metadata"].(map[string]any)
			require.True(t, ok, "client_metadata must be injected for OAuth codex lane")
			require.NotEmpty(t, injected)
			delete(actual, "client_metadata")
			actualBody, err := json.Marshal(actual)
			require.NoError(t, err)
			// Whole-body equality after deleting this single key proves that all
			// messages, content, phase, status, and unrelated fields are intact.
			require.JSONEq(t, string(expectedBody), string(actualBody))
			t.Log("routed the Astra model and removed /input/1/id, preserving all 3 input items and their contents")
		})
	}
}

func diagnosticForwardHTTPFixture(t *testing.T, body []byte, client string) []byte {
	t.Helper()
	return diagnosticForwardHTTPModelFixture(t, body, client, "gpt-6-astra")
}

func diagnosticForwardHTTPModelFixture(t *testing.T, body []byte, client, requested string) []byte {
	t.Helper()
	require.Equal(t, requested, gjson.GetBytes(body, "model").String())
	target := requested
	if requested == "gpt-6-astra" || requested == "gpt-6.2-astra" {
		target = "gpt-6.3-astra"
	}
	cfg := diagnosticContinuationConfig()
	upstream := &httpUpstreamRecorder{resp: openAICompatSSECompletedResponse("resp_http_fixture", target)}
	svc := &OpenAIGatewayService{cfg: cfg, httpUpstream: upstream, openaiWSResolver: NewOpenAIWSProtocolResolver(cfg), tiboRouteDisabled: true}
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(body))
	c.Request.Header.Set("User-Agent", "Python-urllib/3.12")
	if client == "codex" {
		c.Request.Header.Set("User-Agent", "codex-tui/0.160.1 (Ubuntu 22.4.0; x86_64) xterm-256color")
		c.Request.Header.Set("originator", "codex-tui")
	}
	SetOpenAIClientTransport(c, OpenAIClientTransportHTTP)
	result, err := svc.Forward(context.Background(), c, diagnosticContinuationAccount(), body)
	require.NoError(t, err)
	require.NotNil(t, result)
	decision, _ := c.Get("openai_ws_transport_decision")
	require.Equal(t, string(OpenAIUpstreamTransportHTTPSSE), decision)
	return upstream.lastBody
}
