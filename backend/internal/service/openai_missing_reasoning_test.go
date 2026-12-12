//go:build unit

package service

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

const missingReasoningHTTPError = `{"error":` + wsMissingReasoningObject + `}`

func TestOpenAIMissingReasoningClassification(t *testing.T) {
	const id = "rs_resp_chatcmpl-synthetic"
	complete := strings.Replace(missingReasoningHTTPError, "false.", "false. Try again with `store` set to true, or remove this item from your input.", 1)
	message := gjson.Get(complete, "error.message").Raw
	failed := oauthReliabilityContractFailed(wsMissingReasoningObject, "")
	for _, status := range []int{401, 403, 429, 500} {
		contradictory, err := sjson.Set(failed, "response.status_code", status)
		require.NoError(t, err)
		require.Empty(t, openAIMissingReasoningItemID([]byte(contradictory)))
	}
	for _, status := range []int{400, 404} {
		for _, payload := range []string{complete, missingReasoningHTTPError, `{"detail":` + message + `}`, `{"message":` + message + `}`, `{"error":{"message":` + message + `,"code":null,"param":null}}`} {
			require.Equal(t, id, openAIMissingReasoningHTTPItemID(status, []byte(payload)))
		}
	}
	for _, status := range []int{0, 200, 401, 403, 409, 429, 500, 502, 503, 529} {
		require.Empty(t, openAIMissingReasoningHTTPItemID(status, []byte(complete)))
	}
	for _, payload := range []string{wsMissingReasoningBare, oauthReliabilityContractFailed(wsMissingReasoningObject, ""), `{"type":"error","message":` + message + `,"param":"input[1].id","code":"item_not_found"}`} {
		require.Equal(t, id, openAIMissingReasoningItemID([]byte(payload)))
	}
	for _, payload := range []string{
		`{"error":{"message":"Not found"}}`, `{"error":{"message":"Item with id 'rs_example' not found."}}`,
		`{"detail":` + message + `,"usage":{"input_tokens":8}}`, `{"message":` + message + `,"output":[{}]}`,
		`{"detail":` + message + `,"status":403}`, `{"response":{"status":"completed","error":` + wsMissingReasoningObject + `}}`,
		`{"error":` + wsMissingReasoningObject + `,"error":null}`,
		`{"error":` + wsMissingReasoningObject + `,"status_code":400}`,
		`{"error":` + wsMissingReasoningObject + `,"response":{"error":` + wsMissingReasoningObject + `}}`,
		strings.Replace(complete, id, "msg_example", 1), strings.Replace(complete, id, "rs_bad value", 1),
		strings.Replace(complete, "invalid_request_error", "authentication_error", 1),
		strings.Replace(complete, "Item with", "Quoted provider message: Item with", 1),
		strings.Replace(complete, "false.", "true.", 1),
		strings.Replace(complete, `"message":`, `"param":"previous_response_id","message":`, 1),
		strings.Replace(complete, `"message":`, `"code":"model_not_found","message":`, 1),
		strings.Replace(complete, `"message":`, `"code":"rate_limit_exceeded","message":`, 1),
		strings.Replace(complete, `"message":`, `"code":"previous_response_not_found","message":`, 1),
		strings.Replace(complete, `"message":`, `"code":"insufficient_quota","message":`, 1),
		complete + complete, strings.Repeat(" ", maxOpenAIErrorNormalizationBytes) + complete,
	} {
		require.Empty(t, openAIMissingReasoningHTTPItemID(404, []byte(payload)))
	}
}

// Model net/http's request provenance. A detached or redirected response
// must not authorize replay with the selected credential.
func bindMissingReasoningTestTransport(svc *OpenAIGatewayService, account *Account) {
	svc.accountRepo = &openAIInferenceUnauthorizedHTTPRepo{openAIRecoveryRepo: &openAIRecoveryRepo{account: account}}
	transport := svc.httpUpstream
	svc.httpUpstream = &openAIRecoveryUpstream{do: func(req *http.Request, proxy string, id int64, concurrency int) (*http.Response, error) {
		resp, err := transport.Do(req, proxy, id, concurrency)
		if resp != nil {
			resp.Request = req
		}
		return resp, err
	}}
}

// Run an actual WS upgrade rejection followed by the HTTP fallback which
// originally hid a missing reasoning reference behind a generic 502.
func TestOpenAIMissingReasoningHandshake403HTTP404(t *testing.T) {
	var upgrades atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upgrades.Add(1)
		w.Header().Set("Cf-Mitigated", "challenge")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte("<html>fixture</html>"))
	}))
	defer server.Close()
	for _, repair := range []bool{false, true} {
		t.Run(fmt.Sprint(repair), func(t *testing.T) {
			svc, account, upstream := httpBridgeFixture(t, server.URL)
			bindMissingReasoningTestTransport(svc, account)
			svc.cfg.Gateway.OpenAIWS.DeltaContextEnabled = false
			svc.cfg.Gateway.OpenAIMissingReasoningRecoveryEnabled = true
			upstream.responses[0] = newOpenAIRejectedFieldTestResponse(404, missingReasoningHTTPError)
			upstream.responses[0].Header.Set("x-request-id", "upstream-404")
			upstream.responses[1] = oauthReliabilityContractSSE(oauthReliabilityContractCompleted)
			c, rec := httpBridgeContext("synthetic-403-http-fallback")
			c.Request.URL.Path = "/responses"
			SetOpenAIHTTPResponseOwner(c, 7, 123)
			item := wsMissingReasoningRef
			if repair {
				item = wsMissingReasoningInline
			}
			before := upgrades.Load()
			result, err := svc.Forward(c.Request.Context(), c, account, autoContinuationBody(true, item))
			require.Equal(t, int32(1), upgrades.Load()-before)
			require.Equal(t, openAIWSUpstreamForbiddenReason, c.GetString("openai_ws_session_fallback_reason"))
			if repair {
				require.NoError(t, err)
				require.NotNil(t, result)
				require.Equal(t, 7, result.Usage.InputTokens)
				require.Equal(t, 2, upstream.callCount)
				require.Contains(t, rec.Body.String(), "contract answer")
				return
			}
			require.ErrorIs(t, err, openAIMissingReasoningError())
			require.Nil(t, result)
			require.Equal(t, 1, upstream.callCount)
			require.Equal(t, 404, c.GetInt(OpsUpstreamStatusCodeKey))
			require.Equal(t, 400, rec.Code)
			require.Equal(t, openAIMissingReasoningCode, gjson.Get(rec.Body.String(), "error.code").Str)
			require.NotContains(t, rec.Body.String(), "rs_resp")
		})
	}
}

func TestOpenAIMissingReasoningRetryBoundaries(t *testing.T) {
	wire := autoContinuationBody(false, wsMissingReasoningInline)
	for _, tc := range []string{"ok", "anchor", "source_reference", "mismatched_history", "wrong_index", "account", "user", "owner_refresh", "no_owner", "delta", "disabled", "committed", "canceled", "policy", "transport", "untracked", "unverified", "budget"} {
		t.Run(tc, func(t *testing.T) {
			c, _ := httpBridgeContext("synthetic-guard")
			SetOpenAIHTTPResponseOwner(c, 7, 123)
			svc := newOpenAIRejectedFieldTestService(nil)
			svc.cfg.Gateway.OpenAIMissingReasoningRecoveryEnabled = tc != "disabled"
			account := newOpenAIOAuthNamespaceTestAccount()
			source := wire
			if tc == "anchor" {
				source, _ = sjson.SetBytes(wire, "previous_response_id", "resp_anchor")
			}
			if tc == "source_reference" {
				source, _ = sjson.SetBytes(wire, "metadata.parent", "rs_resp_chatcmpl-synthetic")
			}
			if tc == "mismatched_history" {
				source, _ = sjson.SetBytes(wire, "input.2.encrypted_content", "other")
			}
			if tc == "no_owner" {
				c.Set(openAIHTTPResponseOwnerContextKey, openAIHTTPResponseOwner{})
			}
			SetOpenAIResponsesReplaySource(c, source)
			svc.bindMissingReasoningSource(c, account, wire)
			if tc == "account" {
				account.ID++
			}
			state := svc.openAIResponsesRetryState(c, account, wire)
			payload, _ := sjson.Set(missingReasoningHTTPError, "error.param", "input[2].id")
			switch tc {
			case "user":
				SetOpenAIHTTPResponseOwner(c, 8, 123)
			case "owner_refresh":
				account.Credentials["chatgpt_account_id"] = "another"
			case "wrong_index":
				payload, _ = sjson.Set(payload, "error.param", "input[1].id")
			case "delta":
				c.Set("openai_ws_auto_incremental_attempted", true)
			case "committed":
				c.Writer.WriteHeaderNow()
			case "canceled":
				ctx, cancel := context.WithCancel(c.Request.Context())
				cancel()
				c.Request = c.Request.WithContext(ctx)
			case "policy":
				MarkOpsCyberPolicy(c, CyberPolicyMark{Code: "fixture"})
			case "transport", "untracked", "unverified":
				req := httptest.NewRequest("POST", "/responses", nil)
				resp := &http.Response{Request: req, StatusCode: 404}
				if tc == "transport" {
					markOpenAIUpstreamAttempt(resp, req, nil, true, "test")
				} else if tc == "unverified" {
					markOpenAIUpstreamAttempt(resp, req, account, true, "test")
					markOpenAIModelUnverifiedResponse(resp)
				}
				state.checkMissingReasoningOwner(account, resp)
			case "budget":
				require.NotNil(t, state.repairMissingReasoning(c, wire, []byte(payload), openAIMissingReasoningItemID([]byte(payload))))
				state = svc.openAIResponsesRetryState(c, account, wire)
			}
			got := state.repairMissingReasoning(c, wire, []byte(payload), openAIMissingReasoningItemID([]byte(payload)))
			if tc == "ok" {
				require.NotNil(t, got)
			} else {
				require.Nil(t, got)
			}
		})
	}
}

func TestOpenAIMissingReasoningStreamSafety(t *testing.T) {
	for _, pass := range []bool{false, true} {
		for _, stream := range []bool{false, true} {
			for _, tc := range []string{"bare_eof", "bare_json", "paired", "sparse", "complete", "conflict", "output", "metered", "earlier_zero", "tool", "tool_header", "json_terminal", "escaped_usage"} {
				t.Run(fmt.Sprintf("passthrough=%v/stream=%v/%s", pass, stream, tc), func(t *testing.T) {
					failed := oauthReliabilityContractFailed(wsMissingReasoningObject, "")
					resp := oauthReliabilityContractSSE(wsMissingReasoningBare)
					switch tc {
					case "bare_json":
						resp = newOpenAIRejectedFieldTestResponse(200, wsMissingReasoningBare)
					case "json_terminal":
						resp = newOpenAIRejectedFieldTestResponse(200, failed)
					case "paired":
						resp = oauthReliabilityContractSSE(wsMissingReasoningBare, failed)
					case "sparse":
						resp = oauthReliabilityContractSSE(wsMissingReasoningBare, `{"type":"response.failed","response":{"status":"failed","id":"resp_usage","usage":`+wsMissingReasoningUsage+`}}`)
					case "complete":
						resp = oauthReliabilityContractSSE(wsMissingReasoningBare, oauthReliabilityContractCompleted)
					case "conflict":
						resp = oauthReliabilityContractSSE(strings.Replace(wsMissingReasoningBare, "-synthetic", "-other", 1), failed)
					case "output":
						resp = oauthReliabilityContractSSE(`{"type":"response.output_text.delta","delta":"allowed visible output"}`, oauthReliabilityContractFailed(wsMissingReasoningObject, wsMissingReasoningUsage))
					case "metered":
						resp = oauthReliabilityContractSSE(`{"type":"response.in_progress","response":{"usage":`+wsMissingReasoningUsage+`}}`, failed)
					case "earlier_zero":
						resp = oauthReliabilityContractSSE(`{"type":"response.in_progress","response":{"usage":{"input_tokens":0}}}`, failed)
					case "tool_header":
						resp = oauthReliabilityContractSSE(`{"type":"response.output_item.added","item":{"type":"function_call","id":"fc_1","name":"lookup","call_id":"call_1"}}`, failed)
					case "escaped_usage":
						resp = oauthReliabilityContractSSE(strings.Replace(oauthReliabilityContractFailed(wsMissingReasoningObject, wsMissingReasoningUsage), `"usage"`, `"\u0075sage"`, 1))
					case "tool":
						resp = oauthReliabilityContractSSE(`{"type":"response.output_item.added","item":{"type":"function_call","id":"fc_1","name":"lookup","call_id":"call_1","arguments":"{}"}}`, failed)
					}
					upstream := &httpUpstreamRecorder{responses: []*http.Response{resp, oauthReliabilityContractSSE(oauthReliabilityContractCompleted)}}
					svc := newOpenAIRejectedFieldTestService(upstream)
					svc.cfg.Gateway.OpenAIMissingReasoningRecoveryEnabled = true
					svc.toolCorrector = NewCodexToolCorrector()
					account := newOpenAIOAuthNamespaceTestAccount()
					bindMissingReasoningTestTransport(svc, account)
					account.Extra["openai_passthrough"] = pass
					body := autoContinuationBody(stream, wsMissingReasoningInline)
					c, rec := oauthReliabilityContractContext("/v1/responses", body)
					SetOpenAIHTTPResponseOwner(c, 42, 123)
					result, err := svc.Forward(c.Request.Context(), c, account, body)
					response := rec.Body.String()
					require.NotContains(t, response, "rs_resp_chatcmpl-synthetic")
					if tc == "paired" || tc == "json_terminal" || tc == "complete" {
						require.NoError(t, err)
						if tc == "complete" {
							require.Len(t, upstream.requests, 1)
						} else {
							require.Len(t, upstream.requests, 2)
							require.Contains(t, string(upstream.bodies[0]), "rs_resp_chatcmpl-synthetic")
							require.NotContains(t, string(upstream.bodies[1]), "rs_resp_chatcmpl-synthetic")
							require.Contains(t, string(upstream.bodies[1]), "opaque-history")
						}
						require.NotNil(t, result)
						require.Equal(t, 7, result.Usage.InputTokens)
						require.Contains(t, response, "contract answer")
						return
					}
					require.ErrorIs(t, err, openAIMissingReasoningError())
					require.Len(t, upstream.requests, 1)
					require.Equal(t, 1, strings.Count(response, openAIMissingReasoningCode), response)
					if stream && (tc == "output" || tc == "tool") {
						require.Equal(t, 200, rec.Code)
						require.Equal(t, 1, strings.Count(response, `"type":"response.failed"`))
						if tc == "output" {
							require.Contains(t, response, "allowed visible output")
							require.Contains(t, response, `"input_tokens":17`)
						}
					} else {
						require.Equal(t, 400, rec.Code)
						require.Contains(t, rec.Header().Get("Content-Type"), "application/json")
						require.Equal(t, openAIMissingReasoningCode, gjson.Get(response, "error.code").Str)
					}
					if tc == "output" || tc == "metered" || tc == "sparse" || tc == "escaped_usage" {
						require.NotNil(t, result)
						require.Equal(t, 17, result.Usage.InputTokens)
						require.Equal(t, 3, result.Usage.OutputTokens)
					} else {
						require.Nil(t, result)
					}
				})
			}
		}
	}
}
