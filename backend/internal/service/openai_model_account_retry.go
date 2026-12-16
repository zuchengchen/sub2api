package service

import (
	"context"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

// Only a complete, pre-execution, account-specific capability rejection
// qualifies. "model_not_found", permission errors and account-plan-wide
// rejections do not distinguish a bad request from a single bad route.
func accountOnlyModelRejection(body []byte, model string) bool {
	if len(body) > 4096 || model == "" || !openAIUnambiguousJSONObject(body) {
		return false
	}
	root := gjson.ParseBytes(body)
	if len(root.Map()) != 1 {
		return false
	}
	e := root.Get("error")
	if !e.IsObject() || e.Get("param").Str != "model" || e.Get("type").Str != "invalid_request_error" {
		return false
	}
	switch e.Get("code").Str {
	case "unsupported_model", "model_not_supported", "model_not_available":
	default:
		return false
	}
	for k, v := range e.Map() {
		if v.Type != gjson.String {
			return false
		}
		switch k {
		case "param", "type", "code", "message":
		case "scope":
			if v.Str != "account" {
				return false
			}
		case "model":
			if v.Str != model {
				return false
			}
		default:
			return false
		}
	}
	switch e.Get("message").Str {
	case "This account does not support model '" + model + "'.", "The model '" + model + "' is not supported on this account.":
		return true
	case "Model not supported on this account.", "The requested model is not supported on this account.":
		return e.Get("scope").Str == "account" && e.Get("model").Str == model
	}
	return false
}

// Called before a terminal writer, after the response has been bounded.
// The handler must still prove the selected replacement route's support.
func (s *OpenAIGatewayService) accountModelRejection(c *gin.Context, account *Account, resp *http.Response, body []byte) *UpstreamFailoverError {
	if resp == nil || resp.StatusCode != http.StatusBadRequest || resp.Request == nil || c == nil || c.Request == nil || c.Writer == nil ||
		account == nil || !account.IsOpenAI() || account.IsOpenAIAgentIdentity() || c.Writer.Written() || IsResponseCommitted(c) || c.Request.Context().Err() != nil {
		return nil
	}
	ctx := resp.Request.Context()
	b, _ := ctx.Value(openAIRecoveryKey{}).(*OpenAIRecoveryBudget)
	if b == nil || ctx.Value(openAIModelUnverifiedResponseKey{}) != nil {
		return nil
	}
	b.mu.Lock()
	model := b.retryModel
	eligible := model != "" && b.sends == 1 && b.failure == nil
	b.mu.Unlock()
	if !eligible || !accountOnlyModelRejection(body, model) {
		return nil
	}
	attempt, tracked := openAIInferenceHTTPAttempt(resp)
	if !tracked || attempt.canonicalModel != model || !sameOpenAIModelAttemptRoute(account, attempt.account) || !openAIInferenceBearerMatches(account, resp.Request.Header) ||
		resp.Request.URL == nil || !strings.HasSuffix(resp.Request.URL.Path, "/responses") {
		return nil
	}
	if _, ok := parseUpstreamRetryAfterDelay(resp.Header, body); ok {
		return nil
	}
	f := newOpenAIUpstreamFailoverError(resp.StatusCode, resp.Header, body, "", false)
	if !IsOpenAIModelUnavailableFailover(f) {
		return nil
	}
	s.cooldownOpenAIHTTPModelUnavailable(resp)
	appendOpsUpstreamError(c, OpsUpstreamErrorEvent{AccountID: account.ID, Platform: account.Platform, UpstreamStatusCode: resp.StatusCode,
		UpstreamRequestID: resp.Header.Get("x-request-id"), Kind: "model_unsupported", Message: OpenAIModelUnavailableClientMessage})
	f.ModelAccountRetry = true
	f.NextAccountAction = NextAccountRetry
	return f
}

// Enable a single same-model HTTP retry only for an admitted, reproducible
// request. No successful attempt can be replayed by invoking this method.
func (b *OpenAIRecoveryBudget) EnableModelRetry(model string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.failure == nil && b.sends == 0 {
		b.retryModel = model
	}
}

func checkOpenAIModelRetry(ctx context.Context, model string, httpResponses bool) error {
	b, _ := ctx.Value(openAIRecoveryKey{}).(*OpenAIRecoveryBudget)
	if b == nil {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.failure != nil && b.failure.ModelAccountRetry && (!httpResponses || model != b.retryModel || b.sends != 1) {
		stopped := *b.failure
		stopped.RecoveryDenied = true
		stopped.NextAccountAction = NextAccountStop
		return &stopped
	}
	return nil
}

// OpenAIModelRetryInputUnambiguous rejects duplicate or malformed fields
// before the handler examines the client's replayable text history.
func OpenAIModelRetryInputUnambiguous(body []byte) bool {
	return openAIUnambiguousJSONObject(body)
}
