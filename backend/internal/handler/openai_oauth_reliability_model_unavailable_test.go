//go:build unit

package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai_compat"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	middleware2 "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// Use a native model that is unchanged by Codex alias normalization so the
// assertions isolate account failover from the existing model-mapping policy.
const oauthReliabilityHandlerModelError = `{"error":{"type":"invalid_request_error","code":"model_not_found","param":"model","message":"The requested model is unavailable on this credential"}}`
const oauthReliabilityHandlerModelDetail = `{"detail":"The 'gpt-5.6-sol' model is not supported when using Codex with a ChatGPT account."}`
const oauthReliabilityHandlerModelSuccess = `{"type":"response.completed","response":{"id":"resp_model_available","object":"response","model":"gpt-5.6-sol","status":"completed","output":[{"type":"message","id":"msg_model_available","role":"assistant","status":"completed","content":[{"type":"output_text","text":"model available on the next credential"}]}],"usage":{"input_tokens":7,"output_tokens":2,"total_tokens":9}}}`

type oauthReliabilityModelHandlerUpstream struct {
	service.HTTPUpstream
	mu              sync.Mutex
	status          int
	body            string
	succeedSecond   bool
	accountIDs      []int64
	models          []string
	onFirst         func()
	responseRequest func(*http.Request) *http.Request
}

func (u *oauthReliabilityModelHandlerUpstream) Do(req *http.Request, _ string, accountID int64, _ int) (*http.Response, error) {
	wire, err := io.ReadAll(req.Body)
	if err != nil {
		return nil, err
	}
	_ = req.Body.Close()
	u.mu.Lock()
	u.accountIDs = append(u.accountIDs, accountID)
	u.models = append(u.models, gjson.GetBytes(wire, "model").String())
	first := len(u.accountIDs) == 1
	u.mu.Unlock()
	if first && u.onFirst != nil {
		u.onFirst()
	}
	status, body, contentType := u.status, u.body, "application/json"
	if u.succeedSecond && accountID == 2 {
		status, body = http.StatusOK, "data: "+oauthReliabilityHandlerModelSuccess+"\n\n"
	}
	if status == http.StatusOK && !json.Valid([]byte(body)) {
		contentType = "text/event-stream"
	}
	if u.responseRequest != nil {
		req = u.responseRequest(req)
	}
	return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {contentType}, "X-Request-Id": {fmt.Sprintf("synthetic-model-%d", accountID)}}, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
}

func (u *oauthReliabilityModelHandlerUpstream) DoWithTLS(req *http.Request, proxy string, accountID int64, concurrency int, _ *tlsfingerprint.Profile) (*http.Response, error) {
	return u.Do(req, proxy, accountID, concurrency)
}

func (u *oauthReliabilityModelHandlerUpstream) calls() ([]int64, []string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]int64(nil), u.accountIDs...), append([]string(nil), u.models...)
}

type oauthReliabilityModelAccountRepo struct {
	openAIImagesFailoverAccountRepo
	disableCalls  []int64
	cooldownCalls []int64
}

func (r *oauthReliabilityModelAccountRepo) SetOpenAIModelCooldownIfUnchanged(_ context.Context, attempted *service.Account, model string, until time.Time, reason string) (bool, error) {
	for i := range r.accounts {
		account := &r.accounts[i]
		if account.ID == attempted.ID && account.Schedulable && account.Type == attempted.Type &&
			account.Platform == attempted.Platform && reflect.DeepEqual(account.Credentials, attempted.Credentials) &&
			reflect.DeepEqual(account.ProxyID, attempted.ProxyID) &&
			reflect.DeepEqual(service.OpenAIModelUnavailableRoute(account), service.OpenAIModelUnavailableRoute(attempted)) {
			account.Extra = maps.Clone(account.Extra)
			account.Extra["model_rate_limits"] = map[string]any{
				model: map[string]any{"rate_limit_reset_at": until.UTC().Format(time.RFC3339Nano), "reason": reason},
			}
			r.cooldownCalls = append(r.cooldownCalls, account.ID)
			return true, nil
		}
	}
	return false, nil
}

func (r *oauthReliabilityModelAccountRepo) SetSchedulable(_ context.Context, id int64, schedulable bool) error {
	if !schedulable {
		r.disableCalls = append(r.disableCalls, id)
	}
	return nil
}

func (r *oauthReliabilityModelAccountRepo) SetError(_ context.Context, id int64, _ string) error {
	r.disableCalls = append(r.disableCalls, id)
	return nil
}

func (r *oauthReliabilityModelAccountRepo) requireHealthy(t *testing.T) {
	t.Helper()
	require.Empty(t, r.disableCalls)
	require.Empty(t, r.cooldownCalls)
	for _, account := range r.accounts {
		require.True(t, account.IsSchedulable(), "account %d", account.ID)
	}
}

func (r *oauthReliabilityModelAccountRepo) requireOnlyFirstModelCooled(t *testing.T) {
	t.Helper()
	require.Empty(t, r.disableCalls)
	require.Equal(t, []int64{r.accounts[0].ID}, r.cooldownCalls)
	require.Equal(t, service.StatusActive, r.accounts[0].Status)
	require.True(t, r.accounts[0].Schedulable)
	require.False(t, r.accounts[0].IsSchedulableForModel("gpt-5.6-sol"))
	require.True(t, r.accounts[0].IsSchedulableForModel("gpt-5.2"))
	require.True(t, r.accounts[1].IsSchedulableForModel("gpt-5.6-sol"))
}

func oauthReliabilityModelHandler(t *testing.T, upstream service.HTTPUpstream, passthrough, ws bool) (*OpenAIGatewayHandler, *openAIWSUsageHandlerUsageLogRepoStub) {
	t.Helper()
	h, usage, _ := oauthReliabilityModelHandlerWithAccounts(t, upstream, passthrough, ws)
	return h, usage
}

func oauthReliabilityModelHandlerWithAccounts(t *testing.T, upstream service.HTTPUpstream, passthrough, ws bool) (*OpenAIGatewayHandler, *openAIWSUsageHandlerUsageLogRepoStub, *oauthReliabilityModelAccountRepo) {
	t.Helper()
	accounts := []service.Account{
		{ID: 1, Name: "synthetic-model-oauth", Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth, Status: service.StatusActive, Schedulable: true, Priority: 0,
			Credentials: map[string]any{"access_token": "synthetic-token"}, Extra: astraHandlerExtra("healthy")},
		{ID: 2, Name: "synthetic-model-api-key", Platform: service.PlatformOpenAI, Type: service.AccountTypeAPIKey, Status: service.StatusActive, Schedulable: true, Priority: 10,
			Credentials: map[string]any{"api_key": "synthetic-key", "base_url": "https://upstream.example", "pool_mode": true, "pool_mode_retry_status_codes": []any{400, 502}}, Extra: astraHandlerExtra("healthy")},
	}
	for i := range accounts {
		accounts[i].Extra["openai_passthrough"] = passthrough
		accounts[i].Extra[openai_compat.ExtraKeyResponsesMode] = string(openai_compat.ResponsesSupportModeForceResponses)
		if ws {
			accounts[i].Extra["responses_websockets_v2_enabled"] = true
			accounts[i].Extra["openai_oauth_responses_websockets_v2_mode"] = service.OpenAIWSIngressModeHTTPBridge
			accounts[i].Extra["openai_apikey_responses_websockets_v2_mode"] = service.OpenAIWSIngressModeHTTPBridge
		}
	}
	cfg := &config.Config{RunMode: config.RunModeSimple}
	cfg.Default.RateMultiplier = 1
	cfg.Gateway.MaxAccountSwitches = 1
	cfg.Gateway.OpenAIWS.Enabled = ws
	cfg.Gateway.OpenAIWS.OAuthEnabled = ws
	cfg.Gateway.OpenAIWS.APIKeyEnabled = ws
	cfg.Gateway.OpenAIWS.ResponsesWebsocketsV2 = ws
	cfg.Gateway.OpenAIWS.ModeRouterV2Enabled = ws
	cfg.Gateway.OpenAIWS.ReadTimeoutSeconds = 3
	cfg.Gateway.OpenAIWS.WriteTimeoutSeconds = 3
	usage := &openAIWSUsageHandlerUsageLogRepoStub{created: make(chan *service.UsageLog, 8)}
	billingCache := service.NewBillingCacheService(nil, nil, nil, nil, nil, nil, cfg, nil)
	t.Cleanup(billingCache.Stop)
	repo := &oauthReliabilityModelAccountRepo{openAIImagesFailoverAccountRepo: openAIImagesFailoverAccountRepo{accounts: accounts}}
	svc := service.NewOpenAIGatewayService(repo, usage, nil, nil, nil, nil, nil, cfg, nil, nil,
		service.NewBillingService(cfg, nil), nil, billingCache, upstream, &service.DeferredService{}, nil, nil, nil, nil, nil, nil, nil)
	svc.DisableOpenAITiboRouteForTest()
	svc.StopOpenAICodexTicketHarvester()
	t.Cleanup(svc.CloseOpenAIWSPool)
	h := NewOpenAIGatewayHandler(svc, service.NewConcurrencyService(nil), billingCache, &service.APIKeyService{}, nil, nil, nil, nil, cfg)
	h.maxAccountSwitches = 1
	return h, usage, repo
}

func oauthReliabilityModelRequest(t *testing.T, route string, stream bool, ctx context.Context) (*gin.Context, *httptest.ResponseRecorder) {
	t.Helper()
	return oauthReliabilityModelRequestForModel(t, route, "gpt-5.6-sol", stream, ctx)
}

func oauthReliabilityModelRequestForModel(t *testing.T, route, model string, stream bool, ctx context.Context) (*gin.Context, *httptest.ResponseRecorder) {
	t.Helper()
	c, recorder := newOpenAIResponsesFailoverTestContext(t, ctx)
	key, _ := middleware2.GetAPIKeyFromContext(c)
	key.Group.AllowMessagesDispatch = true
	path, input := "/v1/responses", `"input":"synthetic request"`
	if route == "chat" {
		path, input = "/v1/chat/completions", `"messages":[{"role":"user","content":"synthetic request"}]`
	} else if route == "messages" {
		path, input = "/v1/messages", `"max_tokens":32,"messages":[{"role":"user","content":"synthetic request"}]`
	}
	c.Request = httptest.NewRequest(http.MethodPost, path, strings.NewReader(fmt.Sprintf(`{"model":%q,"stream":%t,%s}`, model, stream, input))).WithContext(ctx)
	c.Request.Header.Set("Content-Type", "application/json")
	return c, recorder
}

func oauthReliabilityRunModelHandler(h *OpenAIGatewayHandler, c *gin.Context, route string) {
	switch route {
	case "chat":
		h.ChatCompletions(c)
	case "messages":
		h.Messages(c)
	default:
		h.Responses(c)
	}
}

func TestOAuthReliabilityModelUnavailableHandlerStopsAndCoolsOnlyRejectedModel(t *testing.T) {
	for _, route := range []string{"responses", "passthrough", "chat", "messages"} {
		for _, status := range []int{400, 401, 403, 404, 502} {
			for _, stream := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%d/stream=%t", route, status, stream), func(t *testing.T) {
					upstream := &oauthReliabilityModelHandlerUpstream{status: status, body: oauthReliabilityHandlerModelDetail, succeedSecond: true}
					h, usage, repo := oauthReliabilityModelHandlerWithAccounts(t, upstream, route == "passthrough", false)
					c, recorder := oauthReliabilityModelRequest(t, route, stream, context.Background())
					oauthReliabilityRunModelHandler(h, c, route)
					ids, models := upstream.calls()
					require.Equal(t, []int64{1}, ids)
					require.Equal(t, []string{"gpt-5.6-sol"}, models)
					repo.requireOnlyFirstModelCooled(t)
					require.Equal(t, http.StatusBadRequest, recorder.Code)
					require.Equal(t, "model_not_found", gjson.GetBytes(recorder.Body.Bytes(), "error.code").String())
					require.Equal(t, "model", gjson.GetBytes(recorder.Body.Bytes(), "error.param").String())
					require.Equal(t, "invalid_request_error", gjson.GetBytes(recorder.Body.Bytes(), "error.type").String())
					require.Equal(t, status, c.GetInt(service.OpsUpstreamStatusCodeKey))
					require.Empty(t, usage.created)
				})
			}
		}
	}
}

func TestCodexForeignModelEligibilityAtHTTPEntry(t *testing.T) {
	const model = "claude-opus-5.5"
	for _, route := range []string{"responses", "passthrough", "chat", "messages"} {
		for _, compatibleKey := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/compatible_key=%t", route, compatibleKey), func(t *testing.T) {
				upstream := &oauthReliabilityModelHandlerUpstream{succeedSecond: true}
				h, usage, repo := oauthReliabilityModelHandlerWithAccounts(t, upstream, route == "passthrough", false)
				if !compatibleKey {
					repo.accounts[1].Type = service.AccountTypeSetupToken
				}
				c, recorder := oauthReliabilityModelRequestForModel(t, route, model, false, context.Background())
				key, _ := middleware2.GetAPIKeyFromContext(c)
				// Messages normally maps the Opus family to GPT. A configured
				// literal foreign target must receive the same Codex validation.
				key.Group.MessagesDispatchModelConfig.ExactModelMappings = map[string]string{model: model}
				oauthReliabilityRunModelHandler(h, c, route)
				ids, models := upstream.calls()
				repo.requireHealthy(t)
				require.Empty(t, models)
				require.Empty(t, ids)
				require.Empty(t, usage.created)
				require.Equal(t, http.StatusBadRequest, recorder.Code, recorder.Body.String())
				require.Equal(t, "model_not_found", gjson.GetBytes(recorder.Body.Bytes(), "error.code").String())
				require.Equal(t, "model", gjson.GetBytes(recorder.Body.Bytes(), "error.param").String())
				require.Contains(t, gjson.GetBytes(recorder.Body.Bytes(), "error.message").String(), model)
				require.Zero(t, c.GetInt(service.OpsUpstreamStatusCodeKey))
			})
		}
	}
}

func TestCodexForeignModelChannelMapping(t *testing.T) {
	const foreign = "claude-opus-5.5"
	for _, route := range []string{"responses", "passthrough", "chat"} {
		t.Run(route, func(t *testing.T) {
			denied := oauthReliabilityRunLiteChannelMappedHandler(t, route, "team-alias", foreign, false, false, false)
			require.Equal(t, http.StatusBadRequest, denied.recorder.Code, denied.diagnostic())
			require.Empty(t, denied.upstream.bodies)
			require.Contains(t, denied.recorder.Body.String(), foreign)
			allowed := oauthReliabilityRunLiteChannelMappedHandler(t, route, foreign, "gpt-5.6-sol", false, false, false)
			require.Equal(t, http.StatusBadRequest, allowed.recorder.Code, allowed.diagnostic())
			require.Empty(t, allowed.upstream.bodies)
			require.Contains(t, allowed.recorder.Body.String(), foreign)
			gpt := oauthReliabilityRunLiteChannelMappedHandler(t, route, "team-alias", "gpt-5.6-sol", false, false, false)
			require.Equal(t, http.StatusOK, gpt.recorder.Code, gpt.diagnostic())
			require.Len(t, gpt.upstream.bodies, 1)
		})
	}
}

func TestCompositeGroupAcceptsClaudeOnCompatibleUpstream(t *testing.T) {
	const model = "claude-opus-5.5"
	upstream := &oauthReliabilityModelHandlerUpstream{succeedSecond: true}
	h, _, repo := oauthReliabilityModelHandlerWithAccounts(t, upstream, false, false)
	ctx := service.WithResolvedTargetPlatform(context.Background(), service.PlatformOpenAI)
	c, recorder := oauthReliabilityModelRequestForModel(t, "responses", model, false, ctx)
	key, _ := middleware2.GetAPIKeyFromContext(c)
	key.Group.Platform = service.PlatformComposite
	h.Responses(c)
	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
	ids, models := upstream.calls()
	require.Equal(t, []int64{2}, ids)
	require.Equal(t, []string{model}, models)
	repo.requireHealthy(t)
}

func TestOpenAIGroupRejectsClaudeBeforeMessagesDispatch(t *testing.T) {
	upstream := &oauthReliabilityModelHandlerUpstream{status: http.StatusOK, body: "data: " + oauthReliabilityHandlerModelSuccess + "\n\n"}
	h, _, repo := oauthReliabilityModelHandlerWithAccounts(t, upstream, false, false)
	c, recorder := oauthReliabilityModelRequestForModel(t, "messages", "claude-opus-5.5", false, context.Background())
	key, _ := middleware2.GetAPIKeyFromContext(c)
	key.Group.MessagesDispatchModelConfig.OpusMappedModel = "gpt-5.6-sol"
	h.Messages(c)
	require.Equal(t, http.StatusBadRequest, recorder.Code, recorder.Body.String())
	ids, _ := upstream.calls()
	require.Empty(t, ids)
	repo.requireHealthy(t)
}

func TestOAuthReliabilityModelUnavailableHandlerUnknownAndCanceledControls(t *testing.T) {
	for _, route := range []string{"responses", "passthrough", "chat", "messages"} {
		for _, cancelRequest := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/cancel=%t", route, cancelRequest), func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				upstream := &oauthReliabilityModelHandlerUpstream{status: 400, body: `{"error":{"type":"invalid_request_error","code":"invalid_value","param":"input","message":"Bad Request"},"request":{"text":"The 'gpt-5.6-sol' model is not supported when using Codex with a ChatGPT account."}}`}
				if cancelRequest {
					upstream.body = oauthReliabilityHandlerModelError
					upstream.onFirst = cancel
				}
				h, usage, repo := oauthReliabilityModelHandlerWithAccounts(t, upstream, route == "passthrough", false)
				c, recorder := oauthReliabilityModelRequest(t, route, false, ctx)
				oauthReliabilityRunModelHandler(h, c, route)
				ids, _ := upstream.calls()
				require.Equal(t, []int64{1}, ids)
				require.Empty(t, usage.created)
				if !cancelRequest {
					repo.requireHealthy(t)
					require.Equal(t, http.StatusBadRequest, recorder.Code)
					require.NotContains(t, recorder.Body.String(), `"code":"model_not_found"`)
				}
			})
		}
	}
}

func TestOpenAIModelUnavailableNextRequestSkipsOnlyRejectedModel(t *testing.T) {
	upstream := &oauthReliabilityModelHandlerUpstream{status: http.StatusBadRequest, body: oauthReliabilityHandlerModelError, succeedSecond: true}
	h, _, repo := oauthReliabilityModelHandlerWithAccounts(t, upstream, false, false)
	c, first := oauthReliabilityModelRequest(t, "responses", false, context.Background())
	h.Responses(c)
	require.Equal(t, http.StatusBadRequest, first.Code)
	repo.requireOnlyFirstModelCooled(t)
	c, second := oauthReliabilityModelRequest(t, "responses", false, context.Background())
	h.Responses(c)
	require.Equal(t, http.StatusOK, second.Code, second.Body.String())
	ids, _ := upstream.calls()
	require.Equal(t, []int64{1, 2}, ids)
	repo.requireOnlyFirstModelCooled(t)

	// A different model must still be able to use the original credential.
	upstream.status = http.StatusOK
	upstream.body = "data: " + strings.ReplaceAll(oauthReliabilityHandlerModelSuccess, "gpt-5.6-sol", "gpt-5.2") + "\n\n"
	repo.accounts = repo.accounts[:1]
	c, other := oauthReliabilityModelRequestForModel(t, "responses", "gpt-5.2", false, context.Background())
	h.Responses(c)
	require.Equal(t, http.StatusOK, other.Code, other.Body.String())
	ids, models := upstream.calls()
	require.Equal(t, []int64{1, 2, 1}, ids)
	require.Equal(t, []string{"gpt-5.6-sol", "gpt-5.6-sol", "gpt-5.2"}, models)
	require.Empty(t, repo.disableCalls)
	require.Equal(t, []int64{1}, repo.cooldownCalls)
}

func TestOpenAIModelUnavailableOnAPIKeyChatUpstream(t *testing.T) {
	for _, route := range []string{"responses", "chat"} {
		t.Run(route, func(t *testing.T) {
			upstream := &oauthReliabilityModelHandlerUpstream{status: http.StatusForbidden, body: oauthReliabilityHandlerModelError}
			h, usage, repo := oauthReliabilityModelHandlerWithAccounts(t, upstream, false, false)
			account := &repo.accounts[0]
			account.Type = service.AccountTypeAPIKey
			account.Credentials = map[string]any{"api_key": "synthetic-chat-key", "base_url": "https://upstream.example"}
			account.Extra[openai_compat.ExtraKeyResponsesMode] = string(openai_compat.ResponsesSupportModeForceChatCompletions)
			c, recorder := oauthReliabilityModelRequest(t, route, false, context.Background())
			oauthReliabilityRunModelHandler(h, c, route)
			ids, _ := upstream.calls()
			require.Equal(t, []int64{1}, ids)
			require.Equal(t, http.StatusBadRequest, recorder.Code)
			require.Equal(t, service.OpenAIModelUnavailableClientMessage, gjson.GetBytes(recorder.Body.Bytes(), "error.message").String())
			repo.requireOnlyFirstModelCooled(t)
			require.Empty(t, usage.created)
		})
	}
}

func TestOpenAIModelUnavailableWithoutSelectedAccount(t *testing.T) {
	upstream := &oauthReliabilityModelHandlerUpstream{}
	h, _, repo := oauthReliabilityModelHandlerWithAccounts(t, upstream, false, false)
	repo.accounts = nil
	c, recorder := oauthReliabilityModelRequest(t, "responses", false, context.Background())
	h.Responses(c)
	require.GreaterOrEqual(t, recorder.Code, 400)
	ids, _ := upstream.calls()
	require.Empty(t, ids)
	repo.requireHealthy(t)
}

func TestOpenAIModelUnavailableInsideHTTP200JSON(t *testing.T) {
	for _, passthrough := range []bool{false, true} {
		t.Run(fmt.Sprintf("passthrough=%t", passthrough), func(t *testing.T) {
			upstream := &oauthReliabilityModelHandlerUpstream{status: http.StatusOK, body: oauthReliabilityHandlerModelError}
			h, _, repo := oauthReliabilityModelHandlerWithAccounts(t, upstream, passthrough, false)
			c, recorder := oauthReliabilityModelRequest(t, "responses", false, context.Background())
			h.Responses(c)
			require.Equal(t, http.StatusBadRequest, recorder.Code)
			require.Equal(t, service.OpenAIModelUnavailableClientMessage, gjson.GetBytes(recorder.Body.Bytes(), "error.message").String())
			repo.requireOnlyFirstModelCooled(t)
		})
	}
}

func TestOpenAIModelUnavailablePreservesReplacementAndUnattributedAccounts(t *testing.T) {
	for _, change := range []string{"credentials", "nested credential", "proxy", "passthrough setting", "redirect", "foreign bearer", "missing final request"} {
		t.Run(change, func(t *testing.T) {
			upstream := &oauthReliabilityModelHandlerUpstream{status: http.StatusBadRequest, body: oauthReliabilityHandlerModelError}
			h, _, repo := oauthReliabilityModelHandlerWithAccounts(t, upstream, false, false)
			h.maxAccountSwitches = 0
			switch change {
			case "credentials":
				upstream.onFirst = func() { repo.accounts[0].Credentials = map[string]any{"access_token": "replacement-token"} }
			case "nested credential":
				auth := map[string]any{"revision": "initial"}
				repo.accounts[0].Credentials["auth_options"] = auth
				upstream.onFirst = func() { auth["revision"] = "replacement" }
			case "proxy":
				proxyID := int64(74)
				upstream.onFirst = func() { repo.accounts[0].ProxyID = &proxyID }
			case "passthrough setting":
				upstream.onFirst = func() { repo.accounts[0].Extra["openai_passthrough"] = true }
			case "missing final request":
				upstream.responseRequest = func(*http.Request) *http.Request { return nil }
			default:
				upstream.responseRequest = func(sent *http.Request) *http.Request {
					final := sent.Clone(sent.Context())
					if change == "redirect" {
						final.URL.Host = "another-upstream.example"
					} else {
						final.Header.Set("Authorization", "Bearer unrelated-token")
					}
					return final
				}
			}
			c, recorder := oauthReliabilityModelRequest(t, "responses", false, context.Background())
			h.Responses(c)
			require.Equal(t, http.StatusBadRequest, recorder.Code)
			require.Equal(t, service.OpenAIModelUnavailableClientMessage, gjson.GetBytes(recorder.Body.Bytes(), "error.message").String())
			repo.requireHealthy(t)
		})
	}
}

func oauthReliabilityModelFailover(status int) *service.UpstreamFailoverError {
	return &service.UpstreamFailoverError{StatusCode: status, ResponseBody: []byte(`{"error":{"message":"PRIVATE_TOKEN"}}`), Reason: service.OpenAIModelUnavailableReason,
		ClientStatusCode: http.StatusBadRequest, ClientMessage: "PRIVATE_MODEL", Scope: service.GatewayFailureScopeAccount, NextAccountAction: service.NextAccountRetry}
}

func TestOAuthReliabilityModelUnavailableCommittedHTTPKeepsParameterAndOneTerminal(t *testing.T) {
	for _, route := range []string{"responses", "chat", "messages"} {
		for _, status := range []int{400, 502} {
			for _, prior := range []string{"heartbeat", "semantic_output", "terminal"} {
				t.Run(fmt.Sprintf("%s/%d/%s", route, status, prior), func(t *testing.T) {
					c, recorder := oauthReliabilityModelRequest(t, route, true, context.Background())
					prefix := ": keepalive\n\n"
					if prior == "semantic_output" {
						prefix = "data: {\"type\":\"response.output_text.delta\",\"delta\":\"existing output\"}\n\n"
					} else if prior == "terminal" {
						prefix = "event: error\ndata: {\"error\":{\"code\":\"existing_failure\"}}\n\n"
					}
					c.Header("Content-Type", "text/event-stream")
					_, err := c.Writer.WriteString(prefix)
					require.NoError(t, err)
					c.Writer.Flush()
					if prior == "terminal" {
						service.MarkResponseCommitted(c)
						service.MarkOpsStreamFailure(c, "server_error", "existing_failure", "existing terminal", 503)
					}
					h := &OpenAIGatewayHandler{}
					for range 2 {
						if route == "messages" {
							h.handleAnthropicFailoverExhausted(c, oauthReliabilityModelFailover(status), false)
						} else {
							h.handleFailoverExhausted(c, oauthReliabilityModelFailover(status), false)
						}
					}
					require.Equal(t, http.StatusOK, recorder.Code, "committed wire status cannot become 400")
					if prior == "terminal" {
						require.Equal(t, prefix, recorder.Body.String())
						return
					}
					require.Equal(t, 1, strings.Count(recorder.Body.String(), `"param":"model"`))
					require.Equal(t, 1, strings.Count(recorder.Body.String(), `"code":"model_not_found"`))
					require.NotContains(t, recorder.Body.String(), "PRIVATE")
					if route == "responses" {
						require.Equal(t, 1, strings.Count(recorder.Body.String(), "event: response.failed"))
					} else {
						require.Equal(t, 1, strings.Count(recorder.Body.String(), "event: error"))
					}
					streamErr, ok := service.GetOpsStreamError(c)
					require.True(t, ok)
					require.Equal(t, 400, streamErr.IntendedStatus)
					require.Equal(t, status, streamErr.UpstreamStatus)
					require.Equal(t, "model_not_found", streamErr.Code)
				})
			}
		}
	}
}

func TestOAuthReliabilityModelUnavailableFullHandlerAfterHeadersDoesNotReplay(t *testing.T) {
	for _, route := range []string{"responses", "passthrough", "chat", "messages"} {
		for _, status := range []int{400, 502} {
			t.Run(fmt.Sprintf("%s/%d", route, status), func(t *testing.T) {
				c, recorder := oauthReliabilityModelRequest(t, route, true, context.Background())
				upstream := &oauthReliabilityModelHandlerUpstream{status: status, body: oauthReliabilityHandlerModelError, succeedSecond: true}
				upstream.onFirst = func() {
					c.Header("Content-Type", "text/event-stream")
					_, err := c.Writer.WriteString(": keepalive\n\n")
					require.NoError(t, err)
					c.Writer.Flush()
				}
				h, usage, repo := oauthReliabilityModelHandlerWithAccounts(t, upstream, route == "passthrough", false)
				oauthReliabilityRunModelHandler(h, c, route)
				ids, _ := upstream.calls()
				require.Equal(t, []int64{1}, ids, "a committed downstream response cannot switch credentials")
				repo.requireOnlyFirstModelCooled(t)
				require.Equal(t, http.StatusOK, recorder.Code)
				require.Equal(t, 1, strings.Count(recorder.Body.String(), `"param":"model"`))
				require.Equal(t, 1, strings.Count(recorder.Body.String(), `"code":"model_not_found"`))
				streamErr, ok := service.GetOpsStreamError(c)
				require.True(t, ok)
				require.Equal(t, 400, streamErr.IntendedStatus)
				require.Equal(t, status, streamErr.UpstreamStatus)
				require.Empty(t, usage.created)
			})
		}
	}
}

func TestOAuthReliabilityModelUnavailableHTTPHandlerNeverReplaysMeteredFailure(t *testing.T) {
	for _, route := range []string{"responses", "passthrough", "chat", "messages"} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%t", route, stream), func(t *testing.T) {
				upstream := &oauthReliabilityModelHandlerUpstream{status: 200, body: "data: " + `{"type":"response.failed","response":{"id":"resp_model_metered","model":"gpt-5.6-sol","status":"failed","output":[],"error":{"type":"invalid_request_error","code":"model_not_found","param":"model","message":"model unavailable"},"usage":{"input_tokens":11,"output_tokens":3}}}` + "\n\n"}
				h, usage, repo := oauthReliabilityModelHandlerWithAccounts(t, upstream, route == "passthrough", false)
				c, recorder := oauthReliabilityModelRequest(t, route, stream, context.Background())
				oauthReliabilityRunModelHandler(h, c, route)
				ids, _ := upstream.calls()
				require.Equal(t, []int64{1}, ids)
				repo.requireOnlyFirstModelCooled(t)
				require.Equal(t, 1, strings.Count(recorder.Body.String(), "model_not_found"), "one authoritative terminal")
				require.Len(t, usage.created, 1, "metered failure settles once")
				log := <-usage.created
				require.Equal(t, int64(1), log.AccountID)
				require.Equal(t, 11, log.InputTokens+log.CacheReadTokens)
				require.Equal(t, 3, log.OutputTokens)
			})
		}
	}
}

func dialOAuthReliabilityModelWS(t *testing.T, h *OpenAIGatewayHandler) (*websocket.Conn, <-chan *gin.Context) {
	t.Helper()
	seed, _ := oauthReliabilityModelRequest(t, "responses", true, context.Background())
	key, _ := middleware2.GetAPIKeyFromContext(seed)
	done := make(chan *gin.Context, 1)
	router := gin.New()
	router.GET("/v1/responses", func(c *gin.Context) {
		c.Set(string(middleware2.ContextKeyAPIKey), key)
		c.Set(string(middleware2.ContextKeyUser), middleware2.AuthSubject{UserID: key.User.ID, Concurrency: 0})
		h.ResponsesWebSocket(c)
		done <- c
	})
	server := httptest.NewServer(router)
	t.Cleanup(server.Close)
	client, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+"/v1/responses", nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })
	require.NoError(t, client.SetReadDeadline(time.Now().Add(8*time.Second)))
	return client, done
}

func TestOpenAIGroupRejectsClaudeWSSessionUpdateBeforeUpstream(t *testing.T) {
	const model = "anthropic/claude-opus-5.5"
	for _, payload := range []string{
		`{"type":"session.update","model":"gpt-5.4","session":{"model":"anthropic/claude-opus-5.5"}}`,
		`{"type":"session.update","session":{"model":"gpt-5.4","Model":"anthropic/claude-opus-5.5"}}`,
	} {
		t.Run(payload, func(t *testing.T) {
			runOpenAIResponsesWebSocketUsageLogCase(t, openAIResponsesWSUsageLogCase{
				firstPayload: `{"type":"response.create","model":"gpt-5.4","stream":false}`,
				midPayload:   payload, group: wsAllowlistGroup(false),
				ingressMode: service.OpenAIWSIngressModePassthrough, midFrameCloseExpected: true,
				midRejectedModel: model, closeReason: "requested model unavailable",
			})
		})
	}
}

func TestOpenAIGroupRejectsSubsequentClaudeWSTurnBeforeUpstream(t *testing.T) {
	const claude = "eu.anthropic.claude-sonnet-5-5"
	for _, payload := range []string{
		`{"type":"response.create","model":"eu.anthropic.claude-sonnet-5-5","input":"two"}`,
		`{"type":"response.create","model":"gpt-5.6-sol","Model":"eu.anthropic.claude-sonnet-5-5","input":"two"}`,
	} {
		t.Run(payload, func(t *testing.T) {
			upstream := &oauthReliabilityModelHandlerUpstream{status: http.StatusOK, body: "data: " + oauthReliabilityHandlerModelSuccess + "\n\n"}
			h, usage, repo := oauthReliabilityModelHandlerWithAccounts(t, upstream, false, true)
			client, done := dialOAuthReliabilityModelWS(t, h)
			require.NoError(t, client.WriteJSON(map[string]any{"type": "response.create", "model": "gpt-5.6-sol", "input": "one"}))
			for {
				_, frame, err := client.ReadMessage()
				require.NoError(t, err)
				if gjson.GetBytes(frame, "type").String() == "response.completed" {
					break
				}
			}
			require.NoError(t, client.WriteMessage(websocket.TextMessage, []byte(payload)))
			_, frame, err := client.ReadMessage()
			require.NoError(t, err)
			require.Equal(t, http.StatusBadRequest, int(gjson.GetBytes(frame, "status").Int()), string(frame))
			require.Equal(t, "model", gjson.GetBytes(frame, "error.param").String())
			require.Contains(t, gjson.GetBytes(frame, "error.message").String(), claude)
			_, _, err = client.ReadMessage()
			require.True(t, websocket.IsCloseError(err, websocket.ClosePolicyViolation), "%v", err)
			select {
			case <-done:
			case <-time.After(3 * time.Second):
				t.Fatal("WebSocket handler did not finish")
			}
			ids, _ := upstream.calls()
			require.Equal(t, []int64{1}, ids)
			require.Len(t, usage.created, 1, "the first successful turn is settled once")
			repo.requireHealthy(t)
		})
	}
}

func TestOAuthReliabilityModelUnavailableNativeWSHandlerStops(t *testing.T) {
	for _, status := range []int{400, 502} {
		for _, local := range []bool{false, true} {
			t.Run(fmt.Sprintf("status=%d/local=%t", status, local), func(t *testing.T) {
				upstream := &oauthReliabilityModelHandlerUpstream{status: status, body: oauthReliabilityHandlerModelError, succeedSecond: true}
				h, usage, repo := oauthReliabilityModelHandlerWithAccounts(t, upstream, false, true)
				model := "gpt-5.6-sol"
				if local {
					model = "claude-opus-5.5"
					repo.accounts[1].Type = service.AccountTypeSetupToken
				}
				client, done := dialOAuthReliabilityModelWS(t, h)
				require.NoError(t, client.WriteJSON(map[string]any{"type": "response.create", "model": model, "input": "synthetic request"}))
				var frames [][]byte
				var terminalErr error
				for {
					_, frame, readErr := client.ReadMessage()
					if readErr != nil {
						terminalErr = readErr
						break
					}
					frames = append(frames, bytes.Clone(frame))
					if gjson.GetBytes(frame, "type").String() == "response.completed" {
						_ = client.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, "done"))
						_ = client.Close()
						break
					}
				}
				var c *gin.Context
				select {
				case c = <-done:
				case <-time.After(3 * time.Second):
					t.Fatal("native WS handler did not stop")
				}
				ids, models := upstream.calls()
				require.Len(t, frames, 1)
				require.True(t, websocket.IsCloseError(terminalErr, websocket.ClosePolicyViolation), "error=%v", terminalErr)
				require.Equal(t, 400, int(gjson.GetBytes(frames[0], "status").Int()))
				require.Equal(t, "model_not_found", gjson.GetBytes(frames[0], "error.code").String())
				require.Equal(t, "model", gjson.GetBytes(frames[0], "error.param").String())
				streamErr, ok := service.GetOpsStreamError(c)
				require.True(t, ok)
				require.Equal(t, 400, streamErr.IntendedStatus)
				require.Empty(t, usage.created)
				if local {
					repo.requireHealthy(t)
					require.Empty(t, ids)
					require.Contains(t, gjson.GetBytes(frames[0], "error.message").String(), model)
					require.Zero(t, streamErr.UpstreamStatus)
					require.True(t, streamErr.RequestScoped)
					require.False(t, streamErr.CountTowardsSLA)
				} else {
					repo.requireOnlyFirstModelCooled(t)
					require.Equal(t, []int64{1}, ids)
					require.Equal(t, []string{model}, models)
					require.Equal(t, status, streamErr.UpstreamStatus)
				}
			})
		}
	}
}

func TestOAuthReliabilityModelUnavailableWSDeduplicatesCurrentTurnOnly(t *testing.T) {
	for _, priorTurn := range []int{1, 2} {
		t.Run(fmt.Sprintf("prior_turn=%d", priorTurn), func(t *testing.T) {
			c, _ := oauthReliabilityModelRequest(t, "responses", true, context.Background())
			setOpenAIClientTransportWS(c)
			service.BeginOpsStreamTurn(c, priorTurn)
			service.MarkOpsStreamFailure(c, "server_error", "prior_failure", "prior turn", 503)
			service.BeginOpsStreamTurn(c, 2)
			closeOpenAIWSFailoverExhausted(c, nil, oauthReliabilityModelFailover(502))
			err, ok := service.GetOpsStreamError(c)
			require.True(t, ok)
			if priorTurn == 2 {
				require.Equal(t, "prior_failure", err.Code)
			} else {
				require.Equal(t, "model_not_found", err.Code)
				require.Equal(t, 400, err.IntendedStatus)
				require.Equal(t, 502, err.UpstreamStatus)
			}
		})
	}
	// The typed hint does not alter an unrelated close classification.
	c, _ := oauthReliabilityModelRequest(t, "responses", true, context.Background())
	closeOpenAIWSFailoverExhausted(c, nil, &service.UpstreamFailoverError{StatusCode: 502})
	err, ok := service.GetOpsStreamError(c)
	require.True(t, ok)
	require.Equal(t, 502, err.IntendedStatus)
	require.NotEqual(t, "model_not_found", err.Code)
}

func TestOAuthReliabilityModelUnavailableHTTPStatusUsageSettlesOnce(t *testing.T) {
	for _, route := range []string{"responses", "passthrough", "chat", "messages"} {
		for _, status := range []int{400, 502} {
			for _, stream := range []bool{false, true} {
				for _, nested := range []bool{false, true} {
					t.Run(fmt.Sprintf("%s/status=%d/stream=%t/nested=%t", route, status, stream, nested), func(t *testing.T) {
						body := strings.TrimSuffix(oauthReliabilityHandlerModelError, "}") + `,"usage":{"input_tokens":11,"input_tokens_details":{"cached_tokens":4},"output_tokens":3}}`
						if nested {
							body = `{"type":"response.failed","response":` + body + `}`
						}
						upstream := &oauthReliabilityModelHandlerUpstream{status: status, body: body, succeedSecond: true}
						h, usage, repo := oauthReliabilityModelHandlerWithAccounts(t, upstream, route == "passthrough", false)
						c, recorder := oauthReliabilityModelRequest(t, route, stream, context.Background())
						oauthReliabilityRunModelHandler(h, c, route)
						ids, _ := upstream.calls()
						require.Equal(t, []int64{1}, ids, "provider-metered model rejection cannot authorize a second execution")
						repo.requireOnlyFirstModelCooled(t)
						require.Equal(t, http.StatusBadRequest, recorder.Code)
						require.Equal(t, "model_not_found", gjson.Get(recorder.Body.String(), "error.code").String())
						require.Equal(t, "model", gjson.Get(recorder.Body.String(), "error.param").String())
						require.Equal(t, status, c.GetInt(service.OpsUpstreamStatusCodeKey))
						require.Len(t, usage.created, 1, "actual upstream usage settles exactly once despite client400")
						log := <-usage.created
						require.Equal(t, int64(1), log.AccountID)
						require.Equal(t, 11, log.InputTokens+log.CacheReadTokens)
						require.Equal(t, 4, log.CacheReadTokens)
						require.Equal(t, 3, log.OutputTokens)
					})
				}
			}
		}
	}
}
