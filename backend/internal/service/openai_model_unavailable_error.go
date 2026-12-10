package service

import (
	"bytes"
	"net/http"
	"strconv"
	"strings"

	"github.com/tidwall/gjson"
)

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
	return openAIModelRejection(status, body, true)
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
