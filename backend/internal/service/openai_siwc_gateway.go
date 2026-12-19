package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// OpenAISIWCEnabledKey selects the SIWC inference protocol for an OAuth account.
const OpenAISIWCEnabledKey = "openai_siwc"
const openaiSIWCEndpoint = "https://api.openai.com/v1/responses"

var errOpenAISIWCGrantUnavailable = errors.New("SIWC authorization is unavailable")

// OpenAISIWCGatewayCredentials chooses egress before using the credential, so
// refresh and inference share the same lease. Wire this provider before serving.
type OpenAISIWCGatewayCredentials interface {
	AcquireOpenAISIWCGatewayGrant(context.Context, *Account) (OpenAISIWCGatewayGrant, error)
}

// OpenAISIWCGatewayGrant belongs to one forwarding attempt. The provider validates
// the account, authorization, and proxy before releasing sensitive state to it.
type OpenAISIWCGatewayGrant struct {
	AccessToken        string
	ProxyURL           string
	ValidateBeforeSend func(context.Context) error
	Rejected           func(context.Context)
	Release            func()
}

func (s *OpenAIGatewayService) SetOpenAISIWCGatewayCredentials(provider OpenAISIWCGatewayCredentials) {
	s.siwcGatewayCredentials = provider
}

func (a *Account) IsSIWCEnabled() bool {
	return a != nil && a.Platform == PlatformOpenAI && a.Type == AccountTypeOAuth &&
		!a.IsShadow() && !a.IsOpenAIPersonalAccessToken() && !a.IsOpenAIAgentIdentity() &&
		a.Extra[OpenAISIWCEnabledKey] == true
}

type openaiSIWCRequestKey struct{}

type openaiSIWCRequest struct {
	accountID int64
	grant     OpenAISIWCGatewayGrant
}

func openaiSIWCFromContext(ctx context.Context) *openaiSIWCRequest {
	if ctx == nil {
		return nil
	}
	request, _ := ctx.Value(openaiSIWCRequestKey{}).(*openaiSIWCRequest)
	return request
}

func (s *OpenAIGatewayService) beginOpenAISIWCGatewayRequest(ctx context.Context, c *gin.Context, account *Account, body []byte) (context.Context, func(), error) {
	noop := func() {}
	if !account.IsSIWCEnabled() {
		return ctx, noop, nil
	}
	if request := openaiSIWCFromContext(ctx); request != nil {
		if request.accountID != account.ID {
			return ctx, noop, errOpenAISIWCGrantUnavailable
		}
		return ctx, noop, nil
	}
	// Keep malformed tool declarations from triggering credential refresh.
	if _, err := normalizeSIWCBody(body); err != nil {
		return ctx, noop, err
	}
	if s.siwcGatewayCredentials == nil {
		return ctx, noop, errOpenAISIWCGrantUnavailable
	}
	ctx, releaseProxy, err := s.beginOpenAIRequestProxy(ctx, c, account)
	if err != nil {
		return ctx, noop, err
	}
	grant, err := s.siwcGatewayCredentials.AcquireOpenAISIWCGatewayGrant(ctx, account)
	if err != nil {
		releaseProxy()
		return ctx, noop, err
	}
	release := func() {
		defer releaseProxy()
		if grant.Release != nil {
			grant.Release()
		}
	}
	if grant.AccessToken == "" {
		release()
		return ctx, noop, errOpenAISIWCGrantUnavailable
	}
	request := &openaiSIWCRequest{accountID: account.ID, grant: grant}
	return context.WithValue(ctx, openaiSIWCRequestKey{}, request), release, nil
}

func buildOpenAISIWCGatewayRequest(ctx context.Context, c *gin.Context, account *Account, body []byte, token string) (*http.Request, error) {
	if suffix := openAIResponsesRequestPathSuffix(c); suffix != "" {
		return nil, infraerrors.BadRequest("OPENAI_SIWC_UNSUPPORTED_ENDPOINT", "SIWC supports /v1/responses; compact and other endpoints are unavailable")
	}
	attempt := openaiSIWCFromContext(ctx)
	if attempt == nil || attempt.accountID != account.ID || token != attempt.grant.AccessToken {
		return nil, errOpenAISIWCGrantUnavailable
	}
	normalized, err := normalizeSIWCBody(body)
	if err != nil {
		return nil, err
	}
	ctx = WithHTTPUpstreamRedirectsDisabled(WithHTTPUpstreamProfile(ctx, HTTPUpstreamProfileOpenAI))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, openaiSIWCEndpoint, bytes.NewReader(normalized))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req = withSIWCRequestIdentity(req, c, account)
	applySIWCRequestHeaders(req)
	return req, nil
}

func (s *OpenAIGatewayService) forwardOpenAISIWCGatewayRequest(ctx context.Context, c *gin.Context, account *Account, body []byte, startTime time.Time) (*OpenAIForwardResult, error) {
	if suffix := openAIResponsesRequestPathSuffix(c); suffix != "" {
		err := infraerrors.BadRequest("OPENAI_SIWC_UNSUPPORTED_ENDPOINT", "SIWC supports /v1/responses only")
		writeOpenAIResponsesErrorJSON(c, http.StatusBadRequest, gin.H{"error": gin.H{
			"type": "invalid_request_error", "code": "OPENAI_SIWC_UNSUPPORTED_ENDPOINT", "message": err.Error(),
		}})
		return nil, err
	}
	reqModel := gjson.GetBytes(body, "model").String()
	upstreamBody := body
	if cacheKey := gjson.GetBytes(body, "prompt_cache_key").String(); cacheKey != "" {
		var err error
		upstreamBody, err = sjson.SetBytes(body, "prompt_cache_key", isolateOpenAIUpstreamSessionID(getAPIKeyIDFromContext(c), account, cacheKey))
		if err != nil {
			return nil, err
		}
	}
	SetActualOpenAIUpstreamEndpoint(c, openAIResponsesUpstreamEndpoint)
	return s.forwardOpenAIPassthrough(ctx, c, account, upstreamBody, body, reqModel, false, extractOpenAIReasoningEffortFromBody(body, reqModel), gjson.GetBytes(body, "stream").Bool(), startTime)
}

func (s *OpenAIGatewayService) sendOpenAISIWCGatewayRequest(req *http.Request, account *Account, inference bool, canonicalModel string) (*http.Response, error) {
	attempt := openaiSIWCFromContext(req.Context())
	if !account.IsSIWCEnabled() || attempt == nil || attempt.accountID != account.ID ||
		req.URL == nil || req.URL.String() != openaiSIWCEndpoint || req.Method != http.MethodPost ||
		req.Header.Get("Authorization") != "Bearer "+attempt.grant.AccessToken {
		return nil, errOpenAISIWCGrantUnavailable
	}
	if account.RequireInitialProxy() && (account.Proxy == nil || attempt.grant.ProxyURL != account.Proxy.URL()) {
		return nil, ErrOAuthInitialProxyUnavailable
	}
	// Conversion adapters may attach Codex headers after request construction.
	applySIWCRequestHeaders(req)
	req.Host = ""
	if err := checkNativeReasoningRequestCredential(req); err != nil {
		return nil, err
	}
	if inference || canonicalModel != "" {
		if err := checkOpenAIModelRetry(req.Context(), canonicalModel, true); err != nil {
			return nil, err
		}
		if err := beginOpenAIRecoverySend(req.Context()); err != nil {
			return nil, err
		}
	}
	if check := attempt.grant.ValidateBeforeSend; check != nil {
		if err := check(req.Context()); err != nil {
			return nil, err
		}
	}
	if err := s.fenceAuthConnectionEgress(req.Context(), req, account); err != nil {
		return nil, err
	}
	route, hasRoute := openAIRequestProxyFromContext(req.Context(), account.ID)
	if hasRoute {
		if _, err := ValidateOpenAIRequestProxyEgress(req.Context(), account.ID, attempt.grant.ProxyURL); err != nil {
			return nil, err
		}
		bound, err := route.bind(req)
		if err != nil {
			return nil, err
		}
		req = bound
	}
	sent := req.Clone(req.Context())
	resp, err := s.httpUpstream.Do(req, attempt.grant.ProxyURL, account.ID, account.Concurrency)
	if hasRoute {
		route.complete(sent.Context(), resp, err, nil)
	}
	if err == nil && resp != nil && attempt.grant.Rejected != nil &&
		sameOpenAIResponsesAuthAttempt(sent, resp.Request, sent.Header.Get("Authorization")) &&
		isOpenAIHTTPAuthRejectionForRequest(sent, resp) {
		attempt.grant.Rejected(sent.Context())
	}
	return resp, err
}

func normalizeSIWCBody(body []byte) ([]byte, error) {
	var payload map[string]any
	if json.Unmarshal(body, &payload) != nil || payload == nil {
		return nil, infraerrors.BadRequest("OPENAI_SIWC_INVALID_REQUEST", "Invalid Responses request")
	}
	// This route has no server-side conversation storage or hosted tool_search.
	for _, key := range []string{"background", "conversation", "previous_response_id", "max_output_tokens", "max_completion_tokens", "max_tool_calls", "metadata", "moderation", "multi_agent", "prompt", "prompt_cache_retention", "prompt_cache_options", "safety_identifier", "temperature", "top_logprobs", "top_p", "truncation", "user", "client_metadata"} {
		delete(payload, key)
	}
	payload["store"] = false
	payload["stream"] = true
	if text, ok := payload["input"].(string); ok {
		payload["input"] = []any{map[string]any{"type": "message", "role": "user", "content": text}}
	}
	if payload["input"] == nil {
		payload["input"] = []any{}
	}
	if items, ok := payload["input"].([]any); ok {
		kept := make([]any, 0, len(items))
		for _, raw := range items {
			if item, ok := raw.(map[string]any); ok {
				if item["type"] == "configuration_update" {
					if update, ok := item["reasoning"].(map[string]any); ok {
						if effort, ok := update["effort"].(string); ok && effort != "" {
							reasoning, _ := payload["reasoning"].(map[string]any)
							if reasoning == nil {
								reasoning = map[string]any{}
							}
							reasoning["effort"] = effort
							payload["reasoning"] = reasoning
						}
					}
					continue
				}
				if item["role"] == "system" {
					item["role"] = "developer"
				}
			}
			kept = append(kept, raw)
		}
		payload["input"] = kept
	}
	if tools, ok := payload["tools"].([]any); ok {
		var local []any
		grouped := make([]any, 0, len(tools))
		for _, raw := range tools {
			tool, ok := raw.(map[string]any)
			if !ok {
				return nil, errors.New("invalid SIWC tool declaration")
			}
			switch tool["type"] {
			case "function", "custom":
				local = append(local, tool)
			case "namespace":
				children, _ := tool["tools"].([]any)
				for _, child := range children {
					entry, ok := child.(map[string]any)
					if !ok || (entry["type"] != "function" && entry["type"] != "custom") {
						return nil, infraerrors.BadRequest("OPENAI_SIWC_UNSUPPORTED_TOOL", "SIWC namespaces support function/custom tools")
					}
				}
				grouped = append(grouped, tool)
			case "web_search", "web_search_preview":
				grouped = append(grouped, tool)
			default:
				return nil, infraerrors.BadRequest("OPENAI_SIWC_UNSUPPORTED_TOOL", "SIWC does not support this hosted tool; select Codex or use function/custom tools")
			}
		}
		if len(local) > 0 {
			merged := false
			for _, raw := range grouped {
				if namespace, ok := raw.(map[string]any); ok && namespace["type"] == "namespace" && namespace["name"] == "functions" {
					children, _ := namespace["tools"].([]any)
					namespace["tools"] = append(children, local...)
					merged = true
					break
				}
			}
			if !merged {
				grouped = append(grouped, map[string]any{"type": "namespace", "name": "functions", "tools": local})
			}
		}
		payload["tools"] = grouped
	}
	return json.Marshal(payload)
}
