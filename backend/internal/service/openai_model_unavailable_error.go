package service

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/tidwall/gjson"
)

type OpenAIModelUnavailableDisableRepository interface {
	GetByID(context.Context, int64) (*Account, error)
	DisableOpenAIModelUnavailableIfUnchanged(context.Context, *Account) (bool, error)
}

func snapshotOpenAIModelAttemptAccount(account *Account) *Account {
	snapshot := snapshotOAuthRefreshAccount(account)
	for key, value := range snapshot.Credentials {
		snapshot.Credentials[key] = cloneOpenAIModelCredentialValue(value)
	}
	snapshot.Extra = maps.Clone(account.Extra)
	return snapshot
}

// Keep the numeric types of the credential document for the JSONB comparison.
func cloneOpenAIModelCredentialValue(value any) any {
	switch value := value.(type) {
	case map[string]any:
		result := maps.Clone(value)
		for key, field := range result {
			result[key] = cloneOpenAIModelCredentialValue(field)
		}
		return result
	case []any:
		result := slices.Clone(value)
		for i, field := range result {
			result[i] = cloneOpenAIModelCredentialValue(field)
		}
		return result
	case map[string]string:
		return maps.Clone(value)
	case []string:
		return slices.Clone(value)
	case json.RawMessage:
		return slices.Clone(value)
	default:
		return value
	}
}
func (s *OpenAIGatewayService) modelUnavailableAccountRepository() OpenAIModelUnavailableDisableRepository {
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
	writer, _ := repo.(OpenAIModelUnavailableDisableRepository)
	return writer
}

func (s *OpenAIGatewayService) disableOpenAIModelUnavailableAccount(ctx context.Context, attempted *Account) bool {
	if !attempted.IsOpenAICompatible() {
		return false
	}
	writer := s.modelUnavailableAccountRepository()
	if writer == nil {
		return false
	}
	stateCtx, cancel := openAIAccountStateContext(ctx)
	defer cancel()
	applied, err := writer.DisableOpenAIModelUnavailableIfUnchanged(stateCtx, attempted)
	if err != nil {
		slog.Error("openai_model_unavailable_disable_failed", "account_id", attempted.ID, "error", err)
		return false
	}
	if applied {
		s.BlockAccountScheduling(attempted, time.Time{}, string(OpenAIModelUnavailableReason))
		slog.Info("openai_model_unavailable_account_disabled", "account_id", attempted.ID)
	}
	return applied
}

// Pooled sockets can outlive a credential rotation. Keep a digest of the
// authenticated handshake so a later terminal cannot disable its replacement.
func openAIModelUnavailableAccountDigest(a *Account) [sha256.Size]byte {
	if !a.IsOpenAICompatible() {
		return [sha256.Size]byte{}
	}
	route := make(map[string]any, 3)
	for _, key := range []string{"openai_passthrough", "openai_oauth_passthrough", "openai_passthrough_model_filter"} {
		if value, present := a.Extra[key]; present {
			route[key] = value
		}
	}
	data, err := json.Marshal([]any{a.ID, a.Platform, a.Type, a.Credentials, a.ProxyID, route})
	if err != nil {
		return [sha256.Size]byte{}
	}
	return sha256.Sum256(data)
}

func (s *OpenAIGatewayService) observeOpenAIHTTPModelUnavailable(resp *http.Response, status int, payload []byte) bool {
	attempt, ok := openAIInferenceHTTPAttempt(resp)
	if !ok || attempt.account == nil || resp.Request.Context().Value(openAIModelUnverifiedResponseKey{}) != nil ||
		!isOpenAIModelUnavailableError(status, payload) {
		return false
	}
	attempt.modelUnavailableOnce.Do(func() {
		attempt.modelDisabled = s.disableOpenAIModelUnavailableAccount(resp.Request.Context(), attempt.account)
	})
	return attempt.modelDisabled
}

type openAIModelUnverifiedResponseKey struct{}

func (s *OpenAIGatewayService) disableOpenAIWSModelUnavailable(ctx context.Context, account *Account, version [sha256.Size]byte) {
	if version == [sha256.Size]byte{} || account == nil {
		return
	}
	// A refreshed dial may already have used a newer bearer, whereas a reused
	// connection may still belong to a superseded credential.
	if openAIModelUnavailableAccountDigest(account) != version {
		repo := s.modelUnavailableAccountRepository()
		if repo == nil {
			return
		}
		stateCtx, cancel := openAIAccountStateContext(ctx)
		defer cancel()
		current, err := repo.GetByID(stateCtx, account.ID)
		if err != nil || openAIModelUnavailableAccountDigest(current) != version {
			return
		}
		account = current
	}
	s.disableOpenAIModelUnavailableAccount(ctx, account)
}

func openAIWSModelAttemptVersion(selected, owner *Account, headers http.Header, conn openAIWSClientConn) [sha256.Size]byte {
	if selected == nil {
		return [sha256.Size]byte{}
	}
	if owner == nil {
		owner = selected
	}
	if native, ok := conn.(*coderOpenAIWSClientConn); ok && native.authAttemptChanged {
		return [sha256.Size]byte{}
	}
	if !owner.IsOpenAICompatible() || selected.ID != owner.ID || selected.Type != owner.Type || selected.Platform != owner.Platform ||
		valueOrZero(selected.ProxyID) != valueOrZero(owner.ProxyID) || !openAIInferenceBearerMatches(owner, headers) {
		return [sha256.Size]byte{}
	}
	return openAIModelUnavailableAccountDigest(owner)
}

const (
	// OpenAIModelUnavailableReason preserves account-specific model availability
	// after the existing account-selection budget is exhausted. It does not grant
	// another attempt, change the model, or establish an account's capabilities.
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

// isOpenAIModelUnavailableError intentionally differs from the older routing
// heuristic: final client semantics require unambiguous structured evidence.
// Only a transport 400 or an intermediary's 502 wrapping the same model error
// qualifies. HTTP 200, auth failures, rate limits and arbitrary 5xx do not.
func isOpenAIModelUnavailableError(statusCode int, body []byte) bool {
	if statusCode != http.StatusBadRequest && statusCode != http.StatusBadGateway {
		return false
	}
	if len(body) == 0 || len(body) > maxOpenAIErrorNormalizationBytes || !openAIUnambiguousJSONObject(body) {
		return false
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
		if normalized.StatusCode != 0 && normalized.StatusCode != http.StatusBadRequest {
			return false
		}
		typ := strings.TrimSpace(normalized.Type)
		param := strings.TrimSpace(normalized.Param)
		if (typ != "" && typ != "invalid_request_error") || (param != "" && param != "model") {
			return false
		}
		// A second provider error field may not contradict the selected error.
		if detail := root.Get("detail"); detail.Exists() && detail.Type != gjson.Null &&
			(detail.Type != gjson.String || detail.String() != normalized.Message) {
			return false
		}
		switch strings.TrimSpace(normalized.Code) {
		case "model_not_found":
			return true
		case "model_not_available", "unsupported_model", "invalid_model":
			return param == "model"
		case "", "invalid_value":
			return isOpenAICodexUnsupportedModelSentence(normalized.Message)
		default:
			return false
		}
	}
	// ChatGPT's HTTP API also emits {"detail":"..."}. Accept this observed
	// schema only, not a detail field embedded in response data or another error.
	detail := root.Get("detail")
	if detail.Type != gjson.String || !isOpenAICodexUnsupportedModelSentence(detail.String()) {
		return false
	}
	valid := true
	root.ForEach(func(key, value gjson.Result) bool {
		switch key.Str {
		case "detail":
		case "status", "status_code":
			if value.Type != gjson.Null {
				status, err := strconv.Atoi(value.String())
				valid = (value.Type == gjson.Number || value.Type == gjson.String) && err == nil && status == http.StatusBadRequest
			}
		default:
			valid = false
		}
		return valid
	})
	return valid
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
