//go:build unit

package handler

import (
	"context"
	"net/http"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// The second credential becomes preferable as soon as the first business
// attempt finishes. The gateway must still re-evaluate the original owner.
type retryPinAccountRepo struct {
	openAIImagesFailoverAccountRepo
	next     openAIImagesFailoverAccountRepo
	upstream *astraProCapturedUpstream
}

func (r retryPinAccountRepo) current() openAIImagesFailoverAccountRepo {
	_, ids, _ := r.upstream.snapshot()
	if len(ids) > 0 {
		return r.next
	}
	return r.openAIImagesFailoverAccountRepo
}
func (r retryPinAccountRepo) GetByID(ctx context.Context, id int64) (*service.Account, error) {
	return r.current().GetByID(ctx, id)
}
func (r retryPinAccountRepo) ListSchedulableByPlatform(ctx context.Context, platform string) ([]service.Account, error) {
	return r.current().ListSchedulableByPlatform(ctx, platform)
}
func (r retryPinAccountRepo) ListSchedulableByGroupIDAndPlatform(ctx context.Context, groupID int64, platform string) ([]service.Account, error) {
	return r.current().ListSchedulableByGroupIDAndPlatform(ctx, groupID, platform)
}
func (r retryPinAccountRepo) ListSchedulableUngroupedByPlatform(ctx context.Context, platform string) ([]service.Account, error) {
	return r.current().ListSchedulableUngroupedByPlatform(ctx, platform)
}

func TestOpenAISameAccountRetryReselectsOnlyEligibleOwner(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const history = `{"model":"gpt-5.4","stream":false,"input":[{"type":"reasoning","summary":[],"encrypted_content":"synthetic-ciphertext"},{"role":"user","content":"continue"}]}`
	require.False(t, service.OpenAIContinuationMaySwitchAccount([]byte(history)))
	for _, tt := range []struct {
		name, path, body string
		serve            func(*OpenAIGatewayHandler, *gin.Context)
		reorderOnly      bool
	}{
		{"responses_owner_gone", "/v1/responses", history, (*OpenAIGatewayHandler).Responses, false},
		{"chat_owner_gone", "/v1/chat/completions", history, (*OpenAIGatewayHandler).ChatCompletions, false},
		{"messages_owner_gone", "/v1/messages", `{"model":"gpt-5.4","max_tokens":32,"messages":[{"role":"user","content":"hello"}]}`, (*OpenAIGatewayHandler).Messages, false},
		{"responses_owner_still_eligible", "/v1/responses", astraProRequestBody, (*OpenAIGatewayHandler).Responses, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			a := service.Account{ID: 1, Name: "first", Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth, Status: service.StatusActive,
				Schedulable: true, Priority: 1, Credentials: map[string]any{"access_token": "synthetic-a"}, Extra: astraHandlerExtra("healthy")}
			b := service.Account{ID: 2, Name: "second", Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth, Status: service.StatusActive,
				Schedulable: true, Priority: 2, Credentials: map[string]any{"access_token": "synthetic-b"}, Extra: astraHandlerExtra("healthy")}
			upstream := newAstraProCapturedUpstream(capacityShedHTTPOverloadResponse("10"), astra200())
			repo := retryPinAccountRepo{
				openAIImagesFailoverAccountRepo: openAIImagesFailoverAccountRepo{accounts: []service.Account{a, b}},
				next:                            openAIImagesFailoverAccountRepo{accounts: []service.Account{b}}, upstream: upstream,
			}
			if tt.reorderOnly {
				a.Priority = 3
				repo.next.accounts = append(repo.next.accounts, a)
			}
			h := newResponsesTestHandlerWithRepo(t, upstream, repo)
			c, rec := newAstraProFailoverContext(t, tt.body)
			c.Request.URL.Path = tt.path
			key, ok := middleware.GetAPIKeyFromContext(c)
			require.True(t, ok)
			key.Group.AllowMessagesDispatch = true
			tt.serve(h, c)
			_, ids, _ := upstream.snapshot()
			if tt.reorderOnly {
				require.Equal(t, []int64{1, 1}, ids)
				require.Equal(t, http.StatusOK, rec.Code)
				return
			}
			require.Equal(t, []int64{1}, ids)
			require.Equal(t, http.StatusServiceUnavailable, rec.Code)
			require.Contains(t, rec.Body.String(), "overloaded")
		})
	}
}
