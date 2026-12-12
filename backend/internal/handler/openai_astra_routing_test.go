//go:build unit

package handler

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/pkg/openai_compat"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

const astraRoutingTarget = "gpt-6.3-astra"
const astraRoutingPrompt = "Compare gpt-6-astra with gpt-6.2-astra."

func TestOpenAIAstraRoutingHTTP(t *testing.T) {
	for _, tc := range []struct {
		path        string
		model       string
		passthrough bool
	}{
		{"/v1/responses", "gpt-6-astra", true},
		{"/v1/chat/completions", "gpt-6.2-astra", false},
	} {
		t.Run(tc.model, func(t *testing.T) {
			upstream := &oauthReliabilityMessagesMappingUpstream{}
			h, usage, repo := oauthReliabilityModelHandlerWithAccounts(t, upstream, tc.passthrough, false)
			account := repo.accounts[1] // The only upstream account advertises the new model.
			account.Credentials["model_mapping"] = map[string]any{astraRoutingTarget: astraRoutingTarget}
			account.Credentials["base_url"] = "https://mapping.example/v1"
			if tc.passthrough {
				account.Extra["openai_passthrough_model_filter"] = true
			} else {
				account.Extra[openai_compat.ExtraKeyResponsesMode] = string(openai_compat.ResponsesSupportModeForceChatCompletions)
			}
			repo.accounts = []service.Account{account}

			group := wsAllowlistGroup(true, tc.model)
			key := &service.APIKey{ID: 99, UserID: 100, User: &service.User{ID: 100}, GroupID: &group.ID, Group: group}
			router := gin.New()
			router.Use(func(c *gin.Context) {
				c.Set(string(middleware.ContextKeyAPIKey), key)
				c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: key.UserID})
				c.Next()
			}, middleware.GroupModelAllowlist())
			input := fmt.Sprintf(`"input":[{"role":"user","content":[{"type":"input_text","text":%q}]}]`, astraRoutingPrompt)
			textPath := "input.0.content.0.text"
			if tc.passthrough {
				router.POST(tc.path, h.Responses)
			} else {
				router.POST(tc.path, h.ChatCompletions)
				input = fmt.Sprintf(`"messages":[{"role":"user","content":%q}]`, astraRoutingPrompt)
				textPath = "messages.0.content"
			}
			request := func(model string) *httptest.ResponseRecorder {
				body := fmt.Sprintf(`{"model":%q,"stream":%t,%s}`, model, tc.passthrough, input)
				req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(body))
				req.Header.Set("Content-Type", "application/json")
				rec := httptest.NewRecorder()
				router.ServeHTTP(rec, req)
				return rec
			}

			rec := request(astraRoutingTarget)
			require.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
			require.Empty(t, upstream.bodies)
			rec = request(tc.model)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			require.Contains(t, rec.Body.String(), "mapping contract answer")
			require.Contains(t, rec.Body.String(), `"model":"`+tc.model+`"`)
			require.NotContains(t, rec.Body.String(), astraRoutingTarget)
			require.Equal(t, []string{tc.path}, upstream.paths)
			require.Len(t, upstream.bodies, 1)
			require.Equal(t, astraRoutingTarget, gjson.GetBytes(upstream.bodies[0], "model").String())
			require.Equal(t, astraRoutingPrompt, gjson.GetBytes(upstream.bodies[0], textPath).String())
			require.Len(t, usage.created, 1)
			requireAstraRoutingUsage(t, <-usage.created, tc.model)
		})
	}
}

func TestOpenAIAstraRoutingWebSocketTurns(t *testing.T) {
	frame := func(model string) string {
		return fmt.Sprintf(`{"type":"response.create","model":%q,"input":[{"role":"user","content":[{"type":"input_text","text":%q}]}]}`, model, astraRoutingPrompt)
	}
	const first = "gpt-6-astra"
	const second = "gpt-6.2-astra"
	for _, mode := range []string{service.OpenAIWSIngressModePassthrough, service.OpenAIWSIngressModeDedicated} {
		t.Run(mode, func(t *testing.T) {
			got := runOpenAIResponsesWebSocketUsageLogCase(t, openAIResponsesWSUsageLogCase{
				firstPayload:        frame(first),
				secondPayload:       frame(second),
				group:               wsAllowlistGroup(true, first, second),
				accountModelMapping: map[string]any{astraRoutingTarget: "gpt-6.2-sol"},
				ingressMode:         mode,
			})
			require.Len(t, got.upstreamPayloads, 2)
			require.Len(t, got.logs, 2)
			for i, requested := range []string{first, second} {
				require.Equal(t, astraRoutingTarget, gjson.GetBytes(got.upstreamPayloads[i], "model").String())
				require.Equal(t, astraRoutingPrompt, gjson.GetBytes(got.upstreamPayloads[i], "input.0.content.0.text").String())
				requireAstraRoutingUsage(t, got.logs[i], requested)
			}
		})
	}
}

func requireAstraRoutingUsage(t *testing.T, log *service.UsageLog, requested string) {
	t.Helper()
	require.Equal(t, requested, log.RequestedModel)
	require.NotNil(t, log.UpstreamModel)
	require.Equal(t, astraRoutingTarget, *log.UpstreamModel)
	require.NotNil(t, log.UpstreamResponseModel)
	require.Equal(t, astraRoutingTarget, *log.UpstreamResponseModel)
	wantCost := float64(log.InputTokens)*8e-6 + float64(log.OutputTokens)*40e-6 + float64(log.CacheReadTokens)*0.4e-6
	require.Positive(t, wantCost)
	require.InDelta(t, wantCost, log.TotalCost, 1e-10)
}
