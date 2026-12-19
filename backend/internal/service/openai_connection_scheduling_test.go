//go:build unit

package service

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func managedConnectionSchedulingAccount(kind string, capabilities ...string) Account {
	return Account{
		ID:          891,
		Platform:    PlatformOpenAI,
		Type:        AccountTypeOAuth,
		Status:      StatusActive,
		Schedulable: true,
		Concurrency: 1,
		Extra: map[string]any{
			"openai_connections_managed": true,
			"openai_auth_connections": []map[string]any{{
				"id":            "synthetic",
				"kind":          kind,
				"status":        "active",
				"preferred":     true,
				"capabilities":  capabilities,
				"refresh_state": "idle",
			}},
		},
	}
}

func managedConnectionSchedulingContext(path string) context.Context {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, path, nil)
	return WithOpenAIConnectionCapabilityForRequest(c.Request.Context(), c)
}

func TestManagedConnectionSchedulingMatchesSendPathCapability(t *testing.T) {
	responsesOnly := managedConnectionSchedulingAccount("bps", "responses")
	siwc := managedConnectionSchedulingAccount("siwc", "responses", "chat_completions")
	codex := managedConnectionSchedulingAccount("codex", "responses", "chat_completions", "responses_compact")
	chatOnly := Account{Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Extra: map[string]any{"openai_responses_supported": false}}
	projected := siwc
	projected.AuthConnectionID = "synthetic"
	for _, tc := range []struct {
		name       string
		account    Account
		path       string
		capability OpenAIEndpointCapability
		want       bool
	}{
		{"managed Responses-only grant on Responses", responsesOnly, "/v1/responses", OpenAIEndpointCapabilityChatCompletions, true},
		{"managed Responses-only grant on root alias", responsesOnly, "/responses", OpenAIEndpointCapabilityChatCompletions, true},
		{"managed Responses-only grant cannot serve Chat", responsesOnly, "/v1/chat/completions", OpenAIEndpointCapabilityChatCompletions, false},
		{"managed SIWC grant can serve Messages", siwc, "/v1/messages", OpenAIEndpointCapabilityChatCompletions, true},
		{"managed SIWC grant cannot serve native compact endpoint", siwc, "/v1/responses/compact", OpenAIEndpointCapabilityResponses, false},
		{"managed Codex grant can serve native compact endpoint", codex, "/v1/responses/compact", OpenAIEndpointCapabilityResponses, true},
		{"unmanaged Chat-only account stays eligible", chatOnly, "/v1/responses", OpenAIEndpointCapabilityChatCompletions, true},
		{"unmanaged Chat-only account cannot serve a required Responses wire", chatOnly, "/v1/responses", OpenAIEndpointCapabilityResponses, false},
		{"embeddings do not use a Responses hint", siwc, "/v1/responses", OpenAIEndpointCapabilityEmbeddings, false},
		{"projected connection follows its original capability checks", projected, "/v1/responses/compact", OpenAIEndpointCapabilityResponses, projected.SupportsOpenAIEndpointCapability(OpenAIEndpointCapabilityResponses)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := managedConnectionSchedulingContext(tc.path)
			require.Equal(t, tc.want, tc.account.supportsOpenAIEndpointCapabilityForRequest(ctx, tc.capability))
		})
	}
	require.False(t, responsesOnly.supportsOpenAIEndpointCapabilityForRequest(context.Background(), OpenAIEndpointCapabilityChatCompletions))
}

func TestManagedConnectionSchedulingAdmitsResponsesOnlyGrantAcrossSchedulers(t *testing.T) {
	for _, mode := range []struct {
		name      string
		advanced  bool
		loadBatch bool
	}{
		{"legacy simple", false, false},
		{"legacy load aware", false, true},
		{"advanced", true, false},
	} {
		t.Run(mode.name, func(t *testing.T) {
			resetOpenAIAdvancedSchedulerSettingCacheForTest()
			t.Cleanup(resetOpenAIAdvancedSchedulerSettingCacheForTest)
			groupID := int64(77132)
			account := managedConnectionSchedulingAccount("bps", "responses")
			cfg := &config.Config{}
			cfg.Gateway.Scheduling.LoadBatchEnabled = mode.loadBatch
			gateway := &OpenAIGatewayService{
				accountRepo:        schedulerTestOpenAIAccountRepo{accounts: []Account{account}},
				cache:              &schedulerTestGatewayCache{},
				cfg:                cfg,
				concurrencyService: NewConcurrencyService(schedulerTestConcurrencyCache{}),
			}
			if mode.advanced {
				gateway.rateLimitService = newOpenAIAdvancedSchedulerRateLimitService("true")
			}
			selectAccount := func(path string) (*AccountSelectionResult, error) {
				ctx := managedConnectionSchedulingContext(path)
				selection, _, err := gateway.SelectAccountWithSchedulerForCapability(ctx, &groupID, "", "", "gpt-5.6-sol", nil, OpenAIUpstreamTransportAny, OpenAIEndpointCapabilityChatCompletions, false, false, true)
				if selection != nil && selection.ReleaseFunc != nil {
					selection.ReleaseFunc()
				}
				return selection, err
			}
			selection, err := selectAccount("/v1/responses")
			require.NoError(t, err)
			require.Equal(t, account.ID, selection.Account.ID)

			_, err = selectAccount("/v1/chat/completions")
			require.ErrorIs(t, err, ErrNoAvailableAccounts)
		})
	}
}
