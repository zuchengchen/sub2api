//go:build unit

package routes

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

type siwcGatewayRouteAPIKeyRepo struct{ keyBillingRouteAPIKeyRepo }

func (r *siwcGatewayRouteAPIKeyRepo) UpdateLastUsed(context.Context, int64, time.Time) error {
	return nil
}

type siwcGatewayRouteUserRepo struct {
	service.UserRepository
	user *service.User
}

func (r *siwcGatewayRouteUserRepo) GetByID(context.Context, int64) (*service.User, error) {
	return r.user, nil
}

func (r *siwcGatewayRouteUserRepo) DeductBalance(context.Context, int64, float64) error {
	return nil
}

type siwcGatewayRouteUsageLog struct {
	service.UsageLogRepository
	logs []service.UsageLog
}

func (r *siwcGatewayRouteUsageLog) Create(_ context.Context, log *service.UsageLog) (bool, error) {
	r.logs = append(r.logs, *log)
	return true, nil
}

type siwcGatewayRouteProvider func(context.Context, *service.Account) (service.OpenAISIWCGatewayGrant, error)

func (f siwcGatewayRouteProvider) AcquireOpenAISIWCGatewayGrant(ctx context.Context, account *service.Account) (service.OpenAISIWCGatewayGrant, error) {
	return f(ctx, account)
}

type siwcGatewayRouteTransport struct {
	service.HTTPUpstream
	requests    []*http.Request
	accountIDs  []int64
	response    string
	contentType string
	status      int
}

func (u *siwcGatewayRouteTransport) Do(req *http.Request, _ string, accountID int64, _ int) (*http.Response, error) {
	u.requests = append(u.requests, req)
	u.accountIDs = append(u.accountIDs, accountID)
	resp := compositeDispatchResponse(u.contentType, u.response)
	resp.StatusCode = u.status
	resp.Request = req
	return resp, nil
}

func TestSIWCOrdinaryAPIKeyGatewayDispatch(t *testing.T) {
	tests := []struct{ path, body, terminal, terminalError string }{
		{"/v1/responses", `{"model":"gpt-5.4","stream":true,"input":"hello"}`, "response.completed", "response.failed"},
		{"/v1/chat/completions", `{"model":"gpt-5.4","stream":true,"messages":[{"role":"user","content":"hello"}]}`, "[DONE]", `"error":`},
		{"/v1/messages", `{"model":"gpt-5.4","max_tokens":32,"stream":true,"messages":[{"role":"user","content":"hello"}]}`, "message_stop", "event: error"},
	}
	const streamDelta = `data: {"type":"response.output_text.delta","delta":"fixture reply","item_id":"msg_1","output_index":0,"content_index":0}` + "\n\n"
	const streamCompleted = `data: {"type":"response.completed","response":{"id":"resp_siwc","status":"completed","model":"gpt-5.4","output":[{"type":"message","id":"msg_1","role":"assistant","status":"completed","content":[{"type":"output_text","text":"fixture reply"}]}],"usage":{"input_tokens":11,"output_tokens":5}}}` + "\n\n"
	const streamFailed = `data: {"type":"response.failed","response":{"id":"resp_siwc","status":"failed","model":"gpt-5.4","error":{"code":"server_error","message":"fixture stream interrupted"},"usage":{"input_tokens":11,"output_tokens":5}}}` + "\n\n"

	for _, tt := range tests {
		t.Run(tt.path, func(t *testing.T) {
			group := newPoolPolicyGroup(func(group *service.Group) {
				group.Platform = service.PlatformOpenAI
				group.AllowMessagesDispatch = true
				group.Hydrated = true
				group.SubscriptionType = service.SubscriptionTypeStandard
				group.RateMultiplier = 1
			})
			key := &service.APIKey{
				ID: 4202, Key: "synthetic-ordinary-route-key", Status: service.StatusActive,
				UserID: poolPolicyUserID, GroupID: &group.ID, Group: group,
				User: &service.User{ID: poolPolicyUserID, Role: service.RoleUser, Status: service.StatusActive, Balance: 10, Concurrency: 4},
			}
			selected := newPoolPolicyAccountWithMapping(22, service.PlatformOpenAI, 0, map[string]any{"gpt-5.4": "gpt-5.4"})
			selected.Type = service.AccountTypeOAuth
			selected.Extra = map[string]any{service.OpenAISIWCEnabledKey: true}
			selected.Credentials["access_token"] = "unused-codex-fixture"
			standby := newPoolPolicyAccountWithMapping(23, service.PlatformOpenAI, 5, map[string]any{"gpt-5.4": "gpt-5.4"})
			upstream := &siwcGatewayRouteTransport{contentType: "text/event-stream", response: streamDelta + streamCompleted, status: http.StatusOK}
			usage := &siwcGatewayRouteUsageLog{}
			router, gateway := newCompositePoolPolicyTestRouter(t, poolPolicyRouterInput{
				group: group, accounts: []service.Account{standby, selected}, upstream: upstream, apiKey: key, usageLog: usage,
			})
			var acquired []int64
			gateway.SetOpenAISIWCGatewayCredentials(siwcGatewayRouteProvider(func(_ context.Context, account *service.Account) (service.OpenAISIWCGatewayGrant, error) {
				acquired = append(acquired, account.ID)
				return service.OpenAISIWCGatewayGrant{AccessToken: "independent-siwc-grant"}, nil
			}))
			post := func(credential string) *httptest.ResponseRecorder {
				req := httptest.NewRequest(http.MethodPost, tt.path, strings.NewReader(tt.body))
				req.Header.Set("Content-Type", "application/json")
				if credential != "" {
					req.Header.Set("Authorization", "Bearer "+credential)
				}
				recorder := httptest.NewRecorder()
				router.ServeHTTP(recorder, req)
				return recorder
			}
			require.Equal(t, http.StatusUnauthorized, post("").Code)
			require.Equal(t, http.StatusUnauthorized, post("invalid-ordinary-route-key").Code)
			require.Empty(t, upstream.requests)
			w := post(key.Key)
			require.Equal(t, http.StatusOK, w.Code, w.Body.String())
			require.Contains(t, w.Body.String(), "fixture reply")
			require.Contains(t, w.Body.String(), tt.terminal)
			require.Equal(t, []int64{selected.ID}, acquired)
			require.Equal(t, []int64{selected.ID}, upstream.accountIDs)
			require.Equal(t, "https://api.openai.com/v1/responses", upstream.requests[0].URL.String())
			require.Equal(t, "Bearer independent-siwc-grant", upstream.requests[0].Header.Get("Authorization"))
			require.Len(t, usage.logs, 1)
			require.Equal(t, key.ID, usage.logs[0].APIKeyID)
			require.Equal(t, selected.ID, usage.logs[0].AccountID)
			require.Equal(t, 11, usage.logs[0].InputTokens)
			require.Equal(t, 5, usage.logs[0].OutputTokens)

			upstream.contentType = "application/json"
			upstream.response = `{"error":{"code":"subscription_sharing_user_not_eligible","message":"private fixture diagnostic"}}`
			upstream.status = http.StatusForbidden
			w = post(key.Key)
			require.Equal(t, http.StatusBadGateway, w.Code, w.Body.String())
			require.Contains(t, w.Body.String(), "subscription_sharing_user_not_eligible")
			require.NotContains(t, w.Body.String(), "private fixture diagnostic")
			require.Equal(t, []int64{selected.ID, selected.ID}, upstream.accountIDs)

			upstream.contentType = "text/event-stream"
			upstream.response = streamDelta + streamFailed
			upstream.status = http.StatusOK
			w = post(key.Key)
			require.Equal(t, http.StatusOK, w.Code, w.Body.String())
			require.Contains(t, w.Body.String(), "fixture reply")
			require.Contains(t, w.Body.String(), tt.terminalError)
			require.Equal(t, []int64{selected.ID, selected.ID, selected.ID}, upstream.accountIDs, "a started stream cannot fail over")
		})
	}
}
