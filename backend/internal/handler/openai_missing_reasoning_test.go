//go:build unit

package handler

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

type missingReasoningHTTPReply struct {
	status int
	body   string
}

type missingReasoningHTTPUpstream struct {
	service.HTTPUpstream
	replies          []missingReasoningHTTPReply
	accounts         []int64
	bodies           [][]byte
	wrongOwner       bool
	changedWorkspace bool
	incomplete       bool
}

func (u *missingReasoningHTTPUpstream) Do(req *http.Request, _ string, accountID int64, _ int) (*http.Response, error) {
	body, err := io.ReadAll(req.Body)
	_ = req.Body.Close()
	if err != nil {
		return nil, err
	}
	index := len(u.accounts)
	u.accounts = append(u.accounts, accountID)
	u.bodies = append(u.bodies, body)
	if req.Header.Get("Authorization") != "Bearer synthetic-token-1" || req.Header.Get("ChatGPT-Account-Id") != "synthetic-workspace-1" {
		u.wrongOwner = true
	}
	if index >= len(u.replies) {
		return nil, fmt.Errorf("unexpected upstream attempt %d", index+1)
	}
	reply := u.replies[index]
	header := http.Header{"Content-Type": {"application/json"}, "X-Request-Id": {fmt.Sprintf("synthetic-attempt-%d", index+1)}}
	if reply.status == http.StatusOK {
		header.Set("Content-Type", "text/event-stream")
	}
	if u.changedWorkspace {
		// The request associated with the final response can differ after a
		// redirect, even when the selected account row stayed the same.
		req = req.Clone(req.Context())
		req.Header.Set("ChatGPT-Account-Id", "synthetic-workspace-2")
	}
	var content io.Reader = strings.NewReader(reply.body)
	if u.incomplete {
		// A complete JSON prefix alone cannot prove the full rejection was received.
		content = io.MultiReader(content, iotest.ErrReader(io.ErrUnexpectedEOF))
	}
	return &http.Response{StatusCode: reply.status, Header: header, Body: io.NopCloser(content), Request: req}, nil
}

func (u *missingReasoningHTTPUpstream) DoWithTLS(req *http.Request, proxy string, accountID int64, concurrency int, _ *tlsfingerprint.Profile) (*http.Response, error) {
	return u.Do(req, proxy, accountID, concurrency)
}

// Exercise the normal billing path. A nil usage worker keeps both the billing
// command and the usage row synchronous, so even a transient zero row is visible.
func TestOpenAIMissingReasoningHTTPHandlerSettlement(t *testing.T) {
	const (
		clientRequestID = "019baafe-cc22-745b-8872-54f71a95a506"
		sessionID       = "019baafe-cc22-745b-8872-54f71a95a507"
		request         = `{"model":"gpt-6.2-sol","stream":%t,"store":%t,"instructions":"Answer briefly","input":[
			{"type":"message","role":"user","content":"First question"},
			{"type":"reasoning","id":"rs_resp_chatcmpl-first","summary":[],"encrypted_content":"opaque-first"},
			{"type":"message","role":"assistant","content":"First answer"},
			{"type":"message","role":"user","content":"Second question"},
			{"type":"reasoning","id":"rs_resp_chatcmpl-second","summary":[],"encrypted_content":"opaque-second"},
			{"type":"message","role":"assistant","content":"Second answer"},
			{"type":"message","role":"user","content":[{"type":"input_text","text":"Continue"}]}]}`
		problem    = "{\"type\":\"invalid_request_error\",\"code\":\"item_not_found\",\"param\":\"input\",\"message\":\"Item with id 'rs_resp_chatcmpl-first' not found. Items are not persisted when `store` is set to false.\"}"
		usageField = `,"usage":{"input_tokens":11,"input_tokens_details":{"cached_tokens":4},"output_tokens":3,"total_tokens":14}`
		bare       = "data: " + `{"type":"error","status":404,"error":` + problem + "}" + "\n\n"
		failed     = "data: " + `{"type":"response.failed","response":{"id":"resp_rejected","status":"failed","output":[],"error":` + problem
		zero       = "data: " + `{"type":"response.in_progress","response":{"id":"resp_rejected","usage":{"input_tokens":0,"output_tokens":0}}}` + "\n\n"
	)
	rejected := missingReasoningHTTPReply{404, `{"error":` + problem + "}"}
	terminal := missingReasoningHTTPReply{200, failed + "}}\n\n"}
	success := missingReasoningHTTPReply{200, "data: " + `{"type":"response.completed","response":{"id":"resp_ok","model":"gpt-6.2-sol","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"recovered"}]}]` + usageField + "}}\n\n"}
	for _, tc := range []struct {
		name                                 string
		replies                              []missingReasoningHTTPReply
		disable, store, success, billed      bool
		anchor, changedWorkspace, incomplete bool
	}{
		{name: "recovered", replies: []missingReasoningHTTPReply{rejected, success}, success: true, billed: true},
		{name: "detail_only", replies: []missingReasoningHTTPReply{{404, `{"detail":` + gjson.Get(problem, "message").Raw + `}`}, success}, success: true, billed: true},
		{name: "message_only", replies: []missingReasoningHTTPReply{{400, `{"message":` + gjson.Get(problem, "message").Raw + `}`}, success}, success: true, billed: true},
		{name: "sse_recovered", replies: []missingReasoningHTTPReply{terminal, success}, success: true, billed: true},
		// The second rejection names another eligible item. The HTTP status
		// and the SSE reader must share the same one-repair budget.
		{name: "second_id", replies: []missingReasoningHTTPReply{rejected, {200, strings.Replace(terminal.body, "-first", "-second", 1)}}},
		{name: "disabled", replies: []missingReasoningHTTPReply{rejected}, disable: true},
		{name: "original_store_true", replies: []missingReasoningHTTPReply{rejected}, store: true},
		{name: "original_anchor", replies: []missingReasoningHTTPReply{rejected}, anchor: true},
		{name: "changed_workspace", replies: []missingReasoningHTTPReply{rejected}, changedWorkspace: true},
		{name: "interrupted_detail", replies: []missingReasoningHTTPReply{{404, `{"detail":` + gjson.Get(problem, "message").Raw + `}`}}, incomplete: true},
		{name: "interrupted_envelope", replies: []missingReasoningHTTPReply{rejected}, incomplete: true},
		{name: "explicit_zero", replies: []missingReasoningHTTPReply{{400, `{"error":` + problem + `,"usage":{"input_tokens":0,"output_tokens":0}}`}}},
		{name: "prior_zero", replies: []missingReasoningHTTPReply{{200, zero + terminal.body}}},
		{name: "metered_failure", replies: []missingReasoningHTTPReply{{400, `{"error":` + problem + usageField + "}"}}, billed: true},
		{name: "bare_then_metered_failure", replies: []missingReasoningHTTPReply{{200, bare + failed + usageField + "}}\n\n"}}, billed: true},
	} {
		for _, passthrough := range []bool{false, true} {
			for _, stream := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/passthrough=%t/stream=%t", tc.name, passthrough, stream), func(t *testing.T) {
					upstream := &missingReasoningHTTPUpstream{replies: tc.replies, changedWorkspace: tc.changedWorkspace, incomplete: tc.incomplete}
					h, repo, usage, billing := missingReasoningHTTPHandler(t, upstream, passthrough, !tc.disable)
					ctx := context.WithValue(t.Context(), ctxkey.ClientRequestID, clientRequestID)
					c, recorder := newOpenAIResponsesFailoverTestContext(t, ctx)
					key, ok := middleware.GetAPIKeyFromContext(c)
					require.True(t, ok)
					key.UserID, key.User.Balance, key.User.Status = key.User.ID, 100, service.StatusActive
					key.Group.Hydrated, key.Group.Status, key.Group.RateMultiplier = true, service.StatusActive, 1
					body := fmt.Sprintf(request, stream, tc.store)
					if tc.anchor {
						body = `{"previous_response_id":null,` + body[1:]
					}
					c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body)).WithContext(ctx)
					c.Request.Header.Set("Content-Type", "application/json")
					c.Request.Header.Set("Session-Id", sessionID)
					c.Request.Header.Set("User-Agent", "Codex Desktop/0.171.0-alpha.13")
					h.Responses(c)

					ids := []int64{1}
					if len(tc.replies) == 2 {
						ids = append(ids, 1)
					}
					require.Equal(t, ids, upstream.accounts, recorder.Body.String())
					require.False(t, upstream.wrongOwner)
					repo.requireHealthy(t)
					require.Equal(t, passthrough, c.GetBool("openai_passthrough"))
					if len(tc.replies) == 2 {
						requireMissingReasoningHTTPRepair(t, upstream.bodies[0], upstream.bodies[1])
					}
					out := recorder.Body.String()
					require.NotContains(t, out, "rs_resp_chatcmpl-")
					require.NotContains(t, out, "opaque-")
					if tc.success {
						require.Equal(t, http.StatusOK, recorder.Code, out)
						require.Contains(t, out, "recovered")
						require.NotContains(t, out, "continuation_context_missing")
					} else {
						require.Equal(t, 1, strings.Count(out, "continuation_context_missing"), out)
						require.NotContains(t, out, "response.completed")
					}

					billing.mu.Lock()
					defer billing.mu.Unlock()
					if !tc.billed {
						require.Empty(t, billing.commands)
						require.Empty(t, usage.created)
						return
					}
					require.Len(t, billing.commands, 1)
					require.Len(t, usage.created, 1)
					log, command := <-usage.created, billing.commands[0]
					require.Equal(t, "client:"+clientRequestID, log.RequestID)
					require.Equal(t, log.RequestID, command.RequestID)
					require.NotNil(t, log.SessionID)
					require.Equal(t, sessionID, *log.SessionID)
					require.Equal(t, int64(1), command.AccountID)
					require.Equal(t, log.AccountID, command.AccountID)
					require.Equal(t, key.ID, command.APIKeyID)
					require.Equal(t, key.UserID, command.UserID)
					require.Equal(t, 11, log.InputTokens+log.CacheReadTokens)
					require.Equal(t, 4, log.CacheReadTokens)
					require.Equal(t, 3, log.OutputTokens)
					require.Equal(t, log.InputTokens, command.InputTokens)
					require.Equal(t, log.CacheReadTokens, command.CacheReadTokens)
					require.Equal(t, log.OutputTokens, command.OutputTokens)
					require.Positive(t, command.BalanceCost)
				})
			}
		}
	}
}

func requireMissingReasoningHTTPRepair(t *testing.T, before, after []byte) {
	t.Helper()
	require.Equal(t, gjson.False, gjson.GetBytes(before, "store").Type)
	require.Equal(t, gjson.False, gjson.GetBytes(after, "store").Type)
	beforeInput := gjson.GetBytes(before, "input")
	for i, item := range beforeInput.Array() {
		if item.Get("id").Str == "rs_resp_chatcmpl-first" {
			expected, err := sjson.Delete(beforeInput.Raw, fmt.Sprintf("%d.id", i))
			require.NoError(t, err)
			require.JSONEq(t, expected, gjson.GetBytes(after, "input").Raw)
			require.Contains(t, expected, "opaque-first")
			require.Contains(t, expected, "rs_resp_chatcmpl-second")
			return
		}
	}
	t.Fatal("the original upstream request lost the rejected inline reasoning item")
}

func missingReasoningHTTPHandler(t *testing.T, upstream service.HTTPUpstream, passthrough, enabled bool) (*OpenAIGatewayHandler, *oauthReliabilityModelAccountRepo, *openAIWSUsageHandlerUsageLogRepoStub, *compatStreamUsageBillingRepo) {
	t.Helper()
	cfg := &config.Config{}
	cfg.Default.RateMultiplier = 1
	cfg.Gateway.MaxAccountSwitches = 1
	cfg.Gateway.OpenAIMissingReasoningRecoveryEnabled = enabled
	repo := &oauthReliabilityModelAccountRepo{}
	for _, id := range []int64{1, 2} {
		extra := astraHandlerExtra("healthy")
		extra["openai_passthrough"] = passthrough
		repo.accounts = append(repo.accounts, service.Account{
			ID: id, Name: fmt.Sprintf("synthetic-%d", id), Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth,
			Status: service.StatusActive, Schedulable: true, Priority: int(id) * 100, Extra: extra,
			Credentials:   map[string]any{"access_token": fmt.Sprintf("synthetic-token-%d", id), "chatgpt_account_id": fmt.Sprintf("synthetic-workspace-%d", id), "chatgpt_user_id": fmt.Sprintf("synthetic-user-%d", id)},
			AccountGroups: []service.AccountGroup{{AccountID: id, GroupID: 3131}},
		})
	}
	usage := &openAIWSUsageHandlerUsageLogRepoStub{created: make(chan *service.UsageLog, 8)}
	billing := &compatStreamUsageBillingRepo{}
	cache := service.NewBillingCacheService(newHandlerInflightCache(100), nil, nil, nil, nil, nil, cfg, nil)
	t.Cleanup(cache.Stop)
	svc := service.NewOpenAIGatewayService(repo, usage, billing, nil, nil, nil, nil, cfg, nil, nil, service.NewBillingService(cfg, nil), nil, nil, upstream, &service.DeferredService{}, nil, nil, nil, nil, nil, nil, nil)
	svc.DisableOpenAITiboRouteForTest()
	svc.StopOpenAICodexTicketHarvester()
	t.Cleanup(svc.CloseOpenAIWSPool)
	h := NewOpenAIGatewayHandler(svc, service.NewConcurrencyService(&fakeConcurrencyCache{}), cache, &service.APIKeyService{}, nil, nil, nil, nil, cfg)
	return h, repo, usage, billing
}
