package service

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/tidwall/gjson"
)

// The model decision applies to the credential and route used for this attempt.
type OpenAIModelCooldownRepository interface {
	GetByID(context.Context, int64) (*Account, error)
	SetOpenAIModelCooldownIfUnchanged(context.Context, *Account, string, time.Time, string) (bool, error)
}

// OpenAIModelUnavailableRoute contains the account routing settings that live
// outside the credential document. Its order also matches the repository CAS.
func OpenAIModelUnavailableRoute(account *Account) [3]any {
	if account == nil {
		return [3]any{}
	}
	return [3]any{
		account.Extra["openai_passthrough"],
		account.Extra["openai_oauth_passthrough"],
		account.Extra["openai_passthrough_model_filter"],
	}
}

// Token refresh may change the bearer between scheduling and dispatch.
// The selected endpoint, protocol and model mapping still describe the
// original request. A new configuration must not inherit its rejection.
func sameOpenAIModelAttemptRoute(selected, actual *Account) bool {
	if selected == nil || actual == nil || selected.ID != actual.ID || selected.Platform != actual.Platform || selected.Type != actual.Type ||
		valueOrZero(selected.ProxyID) != valueOrZero(actual.ProxyID) || !reflect.DeepEqual(OpenAIModelUnavailableRoute(selected), OpenAIModelUnavailableRoute(actual)) {
		return false
	}
	for _, key := range [...]string{"base_url", "api_base_urls", "api_protocol", "account_mode", "model_mapping", "compact_model_mapping"} {
		if !reflect.DeepEqual(selected.Credentials[key], actual.Credentials[key]) {
			return false
		}
	}
	return true
}

func (s *OpenAIGatewayService) modelUnavailableAccountRepository() OpenAIModelCooldownRepository {
	if s == nil {
		return nil
	}
	repo := s.accountRepo
	if repo == nil && s.openAITokenProvider != nil {
		repo = s.openAITokenProvider.accountRepo
	}
	if repo == nil && s.rateLimitService != nil {
		repo = s.rateLimitService.accountRepo
	}
	writer, _ := repo.(OpenAIModelCooldownRepository)
	return writer
}

// ValidOpenAIModelCooldownKey keeps provider model names separate from the
// shared image and wallet scopes. Never persist unbounded request content.
func ValidOpenAIModelCooldownKey(model string) bool {
	switch model {
	case "", "AICredits", openAIImageGenerationRateLimitKey, clinePassRateLimitKey, clineCreditsRateLimitKey:
		return false
	}
	return len(model) <= 256 && utf8.ValidString(model) && strings.TrimSpace(model) == model &&
		strings.IndexFunc(model, unicode.IsControl) < 0
}

// canonicalModel is the target of this particular attempt, after mapping.
// Never infer a model from a provider's diagnostic or map the target twice.
func (s *OpenAIGatewayService) cooldownOpenAIModelUnavailable(ctx context.Context, attempted *Account, canonicalModel string) bool {
	model := strings.TrimSpace(canonicalModel)
	if !attempted.IsOpenAICompatible() || !ValidOpenAIModelCooldownKey(model) {
		return false
	}
	// A text endpoint rejecting an image model says nothing about whether
	// the same credential can serve it on the dedicated images endpoint.
	if attempted.IsOpenAIOAuthLike() && IsGPTImageGenerationModel(model) && !OpenAIImagesEndpointFromContext(ctx) {
		return false
	}
	writer := s.modelUnavailableAccountRepository()
	if writer == nil {
		return false
	}
	stateCtx, cancel := openAIAccountStateContext(ctx)
	defer cancel()
	until := time.Now().Add(upstreamModelNotFoundCooldown)
	applied, err := writer.SetOpenAIModelCooldownIfUnchanged(stateCtx, attempted, model, until, string(OpenAIModelUnavailableReason))
	if err != nil {
		slog.Error("openai_model_unavailable_cooldown_failed", "account_id", attempted.ID, "model", model, "error", err)
		return false
	}
	if applied {
		slog.Info("openai_model_unavailable_cooldown", "account_id", attempted.ID, "model", model, "until", until)
	}
	return applied
}

// Call at the point where the upstream error is presented as the fixed model
// rejection. A stream can report the same failure in more than one frame.
func (s *OpenAIGatewayService) cooldownOpenAIHTTPModelUnavailable(resp *http.Response) bool {
	attempt, ok := openAIUpstreamHTTPAttempt(resp)
	if !ok || attempt.account == nil || resp.Request.Context().Value(openAIModelUnverifiedResponseKey{}) != nil {
		return false
	}
	attempt.modelUnavailableOnce.Do(func() {
		attempt.modelCooled = s.cooldownOpenAIModelUnavailable(resp.Request.Context(), attempt.account, attempt.canonicalModel)
	})
	return attempt.modelCooled
}

type openAIModelUnverifiedResponseKey struct{}

func markOpenAIModelUnverifiedResponse(resp *http.Response) {
	if resp != nil && resp.Request != nil {
		req := resp.Request
		resp.Request = req.WithContext(context.WithValue(req.Context(), openAIModelUnverifiedResponseKey{}, true))
	}
}

func (s *OpenAIGatewayService) observeOpenAIHTTPModelUnavailable(resp *http.Response, status int, payload []byte) bool {
	return (isOpenAIModelUnavailableError(status, payload) || openAIErrorHasFixedModelMessage(status, payload)) && s.cooldownOpenAIHTTPModelUnavailable(resp)
}

func (s *OpenAIGatewayService) observeLiteralOpenAIHTTPModelMessage(resp *http.Response, body []byte) {
	attempt, ok := openAIUpstreamHTTPAttempt(resp)
	if !ok || attempt.account == nil {
		return
	}
	if openAIErrorHasFixedModelMessage(resp.StatusCode, body) || (attempt.account.IsGrok() && grokErrorHasFixedModelMessage(body)) {
		s.cooldownOpenAIHTTPModelUnavailable(resp)
	}
}

// A provider-specific code may accompany the fixed model error, but explicit
// credential and quota evidence must still reach the corresponding policy.
func openAIModelMessageConflictingCode(code string) bool {
	switch strings.ToLower(strings.TrimSpace(code)) {
	case "token_revoked", "token_invalidated", "invalid_api_key", "invalid_token", "token_expired",
		"insufficient_quota", "usage_limit_reached", "rate_limit_exceeded", "billing_hard_limit_reached":
		return true
	}
	return isOpenAIUpstreamAccessStateCode(code)
}

// A protocol that forwards an upstream error verbatim can deliver the same
// message without using the gateway's model-error writer.
func openAIErrorHasFixedModelMessage(status int, body []byte) bool {
	if status < http.StatusBadRequest || len(body) == 0 || len(body) > maxOpenAIErrorNormalizationBytes {
		return false
	}
	body = bytes.TrimSpace(body)
	if bytes.Equal(body, []byte(OpenAIModelUnavailableClientMessage)) {
		return true
	}
	if normalized, ok := normalizeOpenAIUpstreamError(body); ok {
		root := parseRawJSONView(body)
		if response := root.Get("response"); response.Exists() && !response.Get("error").IsObject() {
			return false
		}
		detail := root.Get("detail")
		return normalized.Message == OpenAIModelUnavailableClientMessage && !openAIModelMessageConflictingCode(normalized.Code) &&
			(normalized.Param == "" || normalized.Param == "model") &&
			(!detail.Exists() || detail.Type == gjson.Null || (detail.Type == gjson.String && detail.Str == normalized.Message))
	}
	// ChatGPT uses {"detail":"…"}. Some providers use just {"message":"…"}.
	// Accept a standalone error envelope, never a field from normal output.
	root := parseRawJSONView(body)
	message, detail := root.Get("message"), root.Get("detail")
	if (message.Type != gjson.String || message.Str != OpenAIModelUnavailableClientMessage) &&
		(detail.Type != gjson.String || detail.Str != OpenAIModelUnavailableClientMessage) {
		return false
	}
	if !openAIUnambiguousJSONObject(body) {
		return false
	}
	valid := true
	embeddedStatus := 0
	root.ForEach(func(key, value gjson.Result) bool {
		switch key.Str {
		case "message", "detail":
			valid = value.Type == gjson.String && value.Str == OpenAIModelUnavailableClientMessage
		case "status", "status_code":
			n, err := strconv.Atoi(value.String())
			valid = (value.Type == gjson.Number || value.Type == gjson.String) && err == nil && n >= 400 && n <= 599 && (embeddedStatus == 0 || embeddedStatus == n)
			embeddedStatus = n
		case "code":
			valid = value.Type == gjson.Null || (value.Type == gjson.String && !openAIModelMessageConflictingCode(value.Str))
		case "param":
			valid = value.Type == gjson.Null || (value.Type == gjson.String && value.Str == "model")
		default:
			valid = false
		}
		return valid
	})
	return valid
}

func (s *OpenAIGatewayService) observeForwardedOpenAIModelMessage(resp *http.Response, status int, body []byte, clientMessage string) {
	if clientMessage == OpenAIModelUnavailableClientMessage && (openAIErrorHasFixedModelMessage(status, body) || isOpenAIModelUnavailableError(status, body)) {
		s.cooldownOpenAIHTTPModelUnavailable(resp)
	}
}

// Some protocols retry a buffered error even when the Responses classifier
// describes it as a terminal model failure. A provider hint alone becomes
// actionable only if the handler ultimately sends the fixed message.
func (s *OpenAIGatewayService) trackOpenAIModelFailover(resp *http.Response, failure *UpstreamFailoverError, status int, payload []byte) *UpstreamFailoverError {
	if !IsOpenAIModelUnavailableFailover(failure) {
		return failure
	}
	if openAIErrorHasFixedModelMessage(status, payload) || isOpenAIModelUnavailableError(status, payload) {
		s.cooldownOpenAIHTTPModelUnavailable(resp)
	} else if isOpenAIRequestScopedModelError(status, payload) {
		failure.modelUnavailableDelivery = func() { s.cooldownOpenAIHTTPModelUnavailable(resp) }
	}
	return failure
}

func (e *UpstreamFailoverError) RecordOpenAIModelUnavailableDelivery() {
	if IsOpenAIModelUnavailableFailover(e) && e.modelUnavailableDelivery != nil {
		e.modelUnavailableDelivery()
	}
}

// On an HTTP 200 data stream, only a provider error field can supply the
// literal message. Text generated by a model can contain the same sentence.
func (s *OpenAIGatewayService) observeForwardedOpenAIErrorEnvelope(resp *http.Response, body []byte) {
	if len(body) < len(OpenAIModelUnavailableClientMessage) || len(body) > maxOpenAIErrorNormalizationBytes {
		return
	}
	message := gjson.GetBytes(body, "error.message")
	if message.Type != gjson.String {
		switch gjson.GetBytes(body, "type").String() {
		case "response.failed":
			message = gjson.GetBytes(body, "response.error.message")
		case "error":
			message = gjson.GetBytes(body, "message")
		}
	}
	if message.Type == gjson.String {
		s.observeForwardedOpenAIModelMessage(resp, http.StatusBadRequest, body, message.Str)
	}
}

const (
	// OpenAIModelUnavailableReason identifies a rejection of this request's model.
	// It supplies the client error for transports that return a typed failure.
	OpenAIModelUnavailableReason        = GatewayFailureReason("openai_model_unavailable")
	OpenAIModelUnavailableClientMessage = "The requested model is unavailable for this request. Check the model name and account access."
)

// IsOpenAIModelUnavailableFailover identifies the semantic hint assigned by
// the upstream classifier. StatusCode remains the actual transport status;
// handlers should use ClientStatusCode for the final client error only.
func IsOpenAIModelUnavailableFailover(err *UpstreamFailoverError) bool {
	return err != nil && err.Reason == OpenAIModelUnavailableReason && err.ClientStatusCode == http.StatusBadRequest
}

// OpenAIModelUnavailableClientErrorBody supplies a fixed model-parameter error
// for HTTP and stream exhaustion writers. No upstream text, model identifier,
// request content, or credential is copied into this payload.
func OpenAIModelUnavailableClientErrorBody() []byte {
	return []byte(`{"error":{"type":"invalid_request_error","code":"model_not_found","param":"model","message":"` + OpenAIModelUnavailableClientMessage + `"}}`)
}

// Client normalization requires an unambiguous structured rejection.
func isOpenAIModelUnavailableError(status int, body []byte) bool {
	return openAIModelRejection(status, body, false)
}

// Providers can describe an unknown model without a standardized error code.
// Those hints suffice to stop account rotation or credential penalties.
func isOpenAIRequestScopedModelError(status int, body []byte) bool {
	if openAIModelRejection(status, body, true) {
		return true
	}
	// A bare {"message": "..."} with the exact gateway text has no type
	// or standardized code. In particular, a 401 here cannot revoke a token.
	return len(body) <= maxOpenAIErrorNormalizationBytes && bytes.Contains(body, []byte(OpenAIModelUnavailableClientMessage)) &&
		openAIErrorHasFixedModelMessage(status, body)
}

func openAIModelRejection(status int, body []byte, includeProviderHints bool) bool {
	if !openAIModelErrorStatus(status) || len(body) > maxOpenAIErrorNormalizationBytes {
		return false
	}
	body = bytes.TrimSpace(body)
	if len(body) == 0 {
		return false
	}
	if body[0] != '{' {
		message := string(body)
		return includeProviderHints && (isOpenAICodexUnsupportedModelSentence(message) || isOpenAIUnroutableModelMessage(message))
	}
	root := parseRawJSONView(body)
	if response := root.Get("response"); response.Exists() {
		if !response.IsObject() || !response.Get("error").IsObject() {
			return false
		}
		if status := response.Get("status"); status.Exists() && (status.Type != gjson.String || status.String() != "failed") {
			return false
		}
	}
	if normalized, ok := normalizeOpenAIUpstreamError(body); ok {
		if normalized.StatusCode != 0 && (!openAIModelErrorStatus(normalized.StatusCode) || normalized.StatusCode == http.StatusBadGateway) {
			return false
		}
		typ := strings.TrimSpace(normalized.Type)
		param := strings.TrimSpace(normalized.Param)
		if param != "" && param != "model" {
			return false
		}
		if !openAIModelErrorType(typ) && !includeProviderHints {
			return false
		}
		// A second provider error field may not contradict the selected error.
		if detail := root.Get("detail"); detail.Exists() && detail.Type != gjson.Null &&
			(detail.Type != gjson.String || detail.String() != normalized.Message) {
			return false
		}
		switch strings.TrimSpace(normalized.Code) {
		case "model_not_found", "unknown_model", "model_access_denied", "model_permission_denied", "model_not_allowed":
			return true
		case "model_not_available", "unsupported_model", "model_not_supported":
			return param == "model" || includeProviderHints
		case "invalid_model":
			return param == "model"
		case "permission_denied", "insufficient_permissions", "forbidden", "access_denied":
			return param == "model" || isOpenAIModelAccessMessage(normalized.Message)
		case "", "invalid_value":
			return isOpenAICodexUnsupportedModelSentence(normalized.Message) || isOpenAIModelAccessMessage(normalized.Message) ||
				(param == "model" && (typ == "permission_error" || typ == "permission_denied")) ||
				(includeProviderHints && isOpenAIUnroutableModelMessage(normalized.Message))
		case "invalid_request_error":
			return includeProviderHints && isOpenAIUnroutableModelMessage(normalized.Message)
		default:
			return false
		}
	}
	// ChatGPT's HTTP API also emits {"detail":"..."}. Accept this observed
	// schema only, not a detail field embedded in response data or another error.
	detail := root.Get("detail")
	if detail.Type != gjson.String || !openAIUnambiguousJSONObject(body) ||
		(!isOpenAICodexUnsupportedModelSentence(detail.String()) && !isOpenAIModelAccessMessage(detail.String()) &&
			!(includeProviderHints && isOpenAIUnroutableModelMessage(detail.String()))) {
		return false
	}
	valid := true
	detailStatus := 0
	root.ForEach(func(key, value gjson.Result) bool {
		switch key.Str {
		case "detail":
		case "status", "status_code":
			if value.Type != gjson.Null {
				status, err := strconv.Atoi(value.String())
				valid = (value.Type == gjson.Number || value.Type == gjson.String) && err == nil && openAIModelErrorStatus(status) && status != http.StatusBadGateway &&
					(detailStatus == 0 || detailStatus == status)
				detailStatus = status
			}
		default:
			valid = false
		}
		return valid
	})
	return valid
}

func openAIModelErrorStatus(status int) bool {
	switch status {
	case http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound, http.StatusBadGateway:
		return true
	default:
		return false
	}
}

func openAIModelErrorType(typ string) bool {
	switch typ {
	case "", "invalid_request_error", "permission_error", "permission_denied", "forbidden", "not_found_error", "model_not_found":
		return true
	default:
		return false
	}
}

func isOpenAIModelAccessMessage(message string) bool {
	msg := strings.ToLower(strings.TrimSpace(message))
	if !strings.HasPrefix(msg, "you ") && !strings.HasPrefix(msg, "your ") &&
		!strings.HasPrefix(msg, "project ") && !strings.HasPrefix(msg, "this account ") &&
		!strings.HasPrefix(msg, "the account ") && !strings.HasPrefix(msg, "the model ") {
		return false
	}
	if strings.HasPrefix(msg, "the model ") && strings.Contains(msg, " does not exist or you do not have access to it") {
		return true
	}
	for _, phrase := range []string{"do not have access to", "don't have access to", "does not have access to", "doesn't have access to", "not authorized to use"} {
		if _, object, ok := strings.Cut(msg, phrase+" "); ok {
			return strings.HasPrefix(object, "this model") || strings.HasPrefix(object, "the requested model") ||
				strings.HasPrefix(object, "the model") || strings.HasPrefix(object, "model ")
		}
	}
	return false
}

func isOpenAIUnroutableModelMessage(message string) bool {
	msg := strings.ToLower(strings.TrimSpace(message))
	return strings.TrimSpace(message) == OpenAIModelUnavailableClientMessage || msg == "unknown model" || msg == "model not found" ||
		strings.HasPrefix(msg, "unknown model: ") || strings.HasPrefix(msg, "unknown model ") ||
		strings.HasPrefix(msg, "model not found: ") || strings.HasPrefix(msg, "unknown provider for model ") ||
		strings.HasPrefix(msg, "unsupported model: ") || strings.HasPrefix(msg, "the requested model is not supported") ||
		isOpenAIModelAccessMessage(msg)
}

// The full provider sentence is the evidence; the token is bounded syntax,
// never a model denylist. Quotes, whitespace, markup and JSON cannot be model
// identifiers here, so quoted examples cannot masquerade as this error.
func isOpenAICodexUnsupportedModelSentence(message string) bool {
	const prefix = "The '"
	const suffix = "' model is not supported when using Codex with a ChatGPT account."
	if !strings.HasPrefix(message, prefix) || !strings.HasSuffix(message, suffix) {
		return false
	}
	model := strings.TrimSuffix(strings.TrimPrefix(message, prefix), suffix)
	if len(model) == 0 || len(model) > 128 {
		return false
	}
	for _, char := range model {
		if !((char >= 'a' && char <= 'z') || (char >= 'A' && char <= 'Z') ||
			(char >= '0' && char <= '9') || char == '-' || char == '_' || char == '.' || char == ':' || char == '/') {
			return false
		}
	}
	return true
}
