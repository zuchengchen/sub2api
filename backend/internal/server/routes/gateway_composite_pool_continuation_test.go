//go:build unit

package routes

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// 跨族账号池上的 Responses 续链：归属账号必然是 OpenAI 兼容族（只有 OpenAI 网关链
// 创建续链绑定），候选池收窄到兼容族后交 OpenAI handler 按归属钉住并校验租户；
// 首轮经 generic 池委派创建的响应同样记录了下游归属，续链可继续。
func TestCompositeCrossFamilyPoolContinuationPinsOwner(t *testing.T) {
	upstream := &captureUpstream{}
	deepseek := newPoolPolicyAccountWithMapping(4301, service.PlatformDeepseek, 0, map[string]any{"xpool-model": "deepseek-chat"})
	deepseek.Credentials["api_protocol"] = service.APIProtocolResponses
	anthropic := newPoolPolicyAccountWithMapping(4302, service.PlatformAnthropic, 5, map[string]any{"xpool-model": "claude-sonnet-4-5"})
	router, _ := newCompositePoolPolicyTestRouter(t, poolPolicyRouterInput{
		group:    newPoolPolicyGroup(nil),
		accounts: []service.Account{deepseek, anthropic},
		upstream: upstream,
	})

	first := postPoolPolicyRequest(t, router, "/v1/responses",
		`{"model":"xpool-model","input":"hi","prompt_cache_key":"sess-x-a","stream":false}`)
	require.Equal(t, http.StatusOK, first.Code, first.Body.String())
	responseID := gjson.GetBytes(first.Body.Bytes(), "id").String()
	require.True(t, strings.HasPrefix(responseID, "resp_"), "got %q", responseID)
	captured := upstream.capturedSnapshot()
	require.Len(t, captured, 1)
	require.Equal(t, "deepseek-pool-fake.test", captured[0].host)

	before := len(upstream.capturedSnapshot())
	second := postPoolPolicyRequest(t, router, "/v1/responses",
		`{"model":"xpool-model","input":"continue","prompt_cache_key":"sess-x-b","previous_response_id":"`+responseID+`","stream":false}`)
	require.Equal(t, http.StatusOK, second.Code, second.Body.String())
	after := upstream.capturedSnapshot()[before:]
	require.NotEmpty(t, after)
	for _, record := range after {
		require.Equal(t, "deepseek-pool-fake.test", record.host, "continuation must stay on the owning account")
	}
}

// 续链请求里优先级更高的 Anthropic 账号绝不能收到带 previous_response_id 的请求。
func TestCompositeCrossFamilyPoolContinuationNeverReachesNonOpenAIAccount(t *testing.T) {
	upstream := &captureUpstream{}
	deepseek := newPoolPolicyAccountWithMapping(4311, service.PlatformDeepseek, 5, map[string]any{
		"ds-only":     "deepseek-chat",
		"xpool-model": "deepseek-chat",
	})
	deepseek.Credentials["api_protocol"] = service.APIProtocolResponses
	anthropic := newPoolPolicyAccountWithMapping(4312, service.PlatformAnthropic, 0, map[string]any{"xpool-model": "claude-sonnet-4-5"})
	router, _ := newCompositePoolPolicyTestRouter(t, poolPolicyRouterInput{
		group:    newPoolPolicyGroup(nil),
		accounts: []service.Account{deepseek, anthropic},
		upstream: upstream,
	})

	first := postPoolPolicyRequest(t, router, "/v1/responses",
		`{"model":"ds-only","input":"hi","prompt_cache_key":"sess-y-a","stream":false}`)
	require.Equal(t, http.StatusOK, first.Code, first.Body.String())
	responseID := gjson.GetBytes(first.Body.Bytes(), "id").String()
	require.True(t, strings.HasPrefix(responseID, "resp_"), "got %q", responseID)

	before := len(upstream.capturedSnapshot())
	second := postPoolPolicyRequest(t, router, "/v1/responses",
		`{"model":"xpool-model","input":"continue","prompt_cache_key":"sess-y-b","previous_response_id":"`+responseID+`","stream":false}`)
	require.Equal(t, http.StatusOK, second.Code, second.Body.String())
	for _, record := range upstream.capturedSnapshot()[before:] {
		require.Equal(t, "deepseek-pool-fake.test", record.host)
	}
}

// 候选池没有 OpenAI 兼容族时续链无法继续：入口明确拒绝，不转发任何请求。
func TestCompositePoolContinuationWithoutOpenAICompatibleCandidateRejected(t *testing.T) {
	upstream := &captureUpstream{}
	router, _ := newCompositePoolPolicyTestRouter(t, poolPolicyRouterInput{
		group: newPoolPolicyGroup(nil),
		accounts: []service.Account{
			newPoolPolicyAccountWithMapping(4321, service.PlatformAnthropic, 0, map[string]any{"np-model": "claude-sonnet-4-5"}),
			newPoolPolicyAccountWithMapping(4322, service.PlatformGemini, 1, map[string]any{"np-model": "gemini-3.1-pro"}),
		},
		upstream: upstream,
	})

	w := postPoolPolicyRequest(t, router, "/v1/responses",
		`{"model":"np-model","input":"continue","previous_response_id":"resp_abc","stream":false}`)
	require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
	require.Contains(t, w.Body.String(), "previous_response_id")
	require.Empty(t, upstream.capturedSnapshot())
}

// 跨族账号池访问 /v1/responses/compact：候选池收窄到 OpenAI 兼容族交由 OpenAI handler
// 处理，优先级更高的 Anthropic 账号不会收到 compact 请求；无兼容族候选时入口明确拒绝。
func TestCompositeCrossFamilyPoolCompactNarrowsToOpenAICompatible(t *testing.T) {
	upstream := &captureUpstream{}
	openai := newPoolPolicyAccountWithMapping(4331, service.PlatformOpenAI, 5, map[string]any{"compact-model": "gpt-5.4"})
	anthropic := newPoolPolicyAccountWithMapping(4332, service.PlatformAnthropic, 0, map[string]any{"compact-model": "claude-sonnet-4-5"})
	router, _ := newCompositePoolPolicyTestRouter(t, poolPolicyRouterInput{
		group:    newPoolPolicyGroup(nil),
		accounts: []service.Account{openai, anthropic},
		upstream: upstream,
	})

	w := postPoolPolicyRequest(t, router, "/v1/responses/compact",
		`{"model":"compact-model","input":"compact this"}`)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	captured := upstream.capturedSnapshot()
	require.Len(t, captured, 1)
	require.Equal(t, "openai-pool-fake.test", captured[0].host)
	require.True(t, strings.HasSuffix(captured[0].path, "/responses/compact"), "path=%q", captured[0].path)

	upstreamNone := &captureUpstream{}
	routerNone, _ := newCompositePoolPolicyTestRouter(t, poolPolicyRouterInput{
		group: newPoolPolicyGroup(nil),
		accounts: []service.Account{
			newPoolPolicyAccountWithMapping(4333, service.PlatformAnthropic, 0, map[string]any{"np-compact": "claude-sonnet-4-5"}),
			newPoolPolicyAccountWithMapping(4334, service.PlatformGemini, 1, map[string]any{"np-compact": "gemini-3.1-pro"}),
		},
		upstream: upstreamNone,
	})
	wNone := postPoolPolicyRequest(t, routerNone, "/v1/responses/compact",
		`{"model":"np-compact","input":"compact this"}`)
	require.Equal(t, http.StatusBadRequest, wNone.Code, wNone.Body.String())
	require.Contains(t, wNone.Body.String(), "/responses/compact")
	require.Empty(t, upstreamNone.capturedSnapshot())
}

// A single native platform can be the result of account ownership resolution,
// including when other candidates are retired. It cannot consume OpenAI state.
func TestCompositeSingleResponsesAdmission(t *testing.T) {
	upstream := &captureUpstream{}
	router, _ := newCompositePoolPolicyTestRouter(t, poolPolicyRouterInput{
		group: newPoolPolicyGroup(nil),
		accounts: []service.Account{
			newPoolPolicyAccountWithMapping(4341, service.PlatformAnthropic, 0, map[string]any{"native-only": "claude-sonnet-4-5"}),
			newPoolPolicyAccountWithMapping(4342, service.PlatformOpenAI, 1, map[string]any{"responses-only": "gpt-5.4"}),
		},
		upstream: upstream,
	})
	for _, tc := range []struct {
		name, path, body, want string
	}{
		{"continuation", "/responses", `{"model":"native-only","input":"continue","previous_response_id":"resp_abc"}`, "previous_response_id"},
		{"compact", "/v1/responses/compact", `{"model":"native-only","input":"compact this"}`, "/responses/compact"},
		{"inline_compact", "/backend-api/codex/responses", `{"model":"native-only","input":[{"type":"compaction_trigger"}]}`, "/responses/compact"},
		{"input_tokens", "/v1/responses/input_tokens", `{"model":"native-only","input":"count this"}`, "/responses/input_tokens"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := postPoolPolicyRequest(t, router, tc.path, tc.body)
			require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
			require.Equal(t, "invalid_request_error", gjson.GetBytes(w.Body.Bytes(), "error.type").String())
			require.Contains(t, gjson.GetBytes(w.Body.Bytes(), "error.message").String(), tc.want)
			require.Empty(t, upstream.capturedSnapshot())
		})
	}

	// The same router must still send a supported single target exactly once.
	w := postPoolPolicyRequest(t, router, "/v1/responses/compact", `{"model":"responses-only","input":"compact this"}`)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	captured := upstream.capturedSnapshot()
	require.Len(t, captured, 1)
	require.Equal(t, "openai-pool-fake.test", captured[0].host)
	require.True(t, strings.HasSuffix(captured[0].path, "/responses/compact"), captured[0].path)
}

func TestCompositePoolChatContinuationRequiresTenantAndPin(t *testing.T) {
	cache := &countingConcurrencyCache{}
	upstream := &captureUpstream{}
	router, gateway := newCompositePoolPolicyTestRouter(t, poolPolicyRouterInput{
		group: newPoolPolicyGroup(nil),
		accounts: []service.Account{
			newPoolPolicyAccount(4351, service.PlatformOpenAI, 0),
			newPoolPolicyAccount(4352, service.PlatformAnthropic, 5),
		},
		cache:    cache,
		upstream: upstream,
	})
	const path = "/v1/chat/completions"
	require.NoError(t, gateway.BindOpenAIHTTPResponseOwner(context.Background(), poolPolicyGroupID, "resp_foreign", poolPolicyUserID+1, 4203))
	foreign := postPoolPolicyRequest(t, router, path,
		`{"model":"deepseek-flash","input":"hi","previous_response_id":"resp_foreign"}`)
	require.Equal(t, http.StatusBadRequest, foreign.Code, foreign.Body.String())
	require.Contains(t, foreign.Body.String(), "previous_response_id is not available for this user")
	require.Zero(t, cache.acquireAccountCalls.Load())
	require.Empty(t, upstream.capturedSnapshot())

	require.NoError(t, gateway.BindOpenAIHTTPResponseOwner(context.Background(), poolPolicyGroupID, "resp_missing", poolPolicyUserID, 4202))
	missing := postPoolPolicyRequest(t, router, path,
		`{"model":"deepseek-flash","input":"hi","previous_response_id":"resp_missing"}`)
	require.Equal(t, http.StatusBadRequest, missing.Code, missing.Body.String())
	require.Contains(t, missing.Body.String(), "previous_response_id is not available on this account")
	require.Equal(t, cache.acquireAccountCalls.Load(), cache.releaseAccountCalls.Load())
	require.Empty(t, upstream.capturedSnapshot())

	// The same user's existing response can continue on its original account.
	first := postPoolPolicyRequest(t, router, "/v1/responses", `{"model":"deepseek-flash","input":"hello","stream":false}`)
	require.Equal(t, http.StatusOK, first.Code, first.Body.String())
	require.Equal(t, "resp_pool", gjson.GetBytes(first.Body.Bytes(), "id").String())
	next := postPoolPolicyRequest(t, router, path,
		`{"model":"deepseek-flash","input":"continue","previous_response_id":"resp_pool","stream":false}`)
	require.Equal(t, http.StatusOK, next.Code, next.Body.String())
	calls := upstream.capturedSnapshot()
	require.Len(t, calls, 2)
	require.Equal(t, int64(4351), calls[0].accountID)
	require.Equal(t, calls[0].accountID, calls[1].accountID)
	require.Equal(t, "resp_pool", gjson.GetBytes(calls[1].body, "previous_response_id").String())
}
