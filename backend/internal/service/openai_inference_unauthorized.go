package service

import (
	"context"
	"encoding/json"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"
)

// OpenAIInferenceAuthErrorRepository stops a credential only if the account
// still has the identity used for the rejected inference attempt.
type OpenAIInferenceAuthErrorRepository interface {
	GetByID(ctx context.Context, id int64) (*Account, error)
	SetOpenAIInferenceAuthErrorIfUnchanged(ctx context.Context, attempted *Account, message string) (bool, error)
}

func isOpenAIUnauthorizedError(status int, body []byte) bool {
	return status == http.StatusUnauthorized && !isOpenAIRequestScopedModelError(status, body)
}

type openAIInferenceAttemptKey struct{}

type openAIInferenceAttempt struct {
	account *Account
}

// Associate account-state evidence with the credential actually sent, after
// any recovery. A successful HTTP stream can carry a later account-level error.
func markOpenAIInferenceAuthAttempt(response *http.Response, attempt *http.Request, account *Account) {
	if response == nil || response.Request == nil {
		return
	}
	switch response.StatusCode {
	case http.StatusOK, http.StatusUnauthorized, http.StatusTooManyRequests:
	default:
		return
	}
	// A redirect cannot establish which credential was rejected.
	if account != nil && (attempt == nil || !sameOpenAIResponsesAuthAttempt(attempt, response.Request, attempt.Header.Get("Authorization"))) {
		account = nil
	}
	response.Request = response.Request.WithContext(context.WithValue(response.Request.Context(),
		openAIInferenceAttemptKey{}, openAIInferenceAttempt{account: account}))
}

func openAIInferenceHTTPAttempt(response *http.Response) (openAIInferenceAttempt, bool) {
	if response == nil || response.Request == nil {
		return openAIInferenceAttempt{}, false
	}
	attempt, tracked := response.Request.Context().Value(openAIInferenceAttemptKey{}).(openAIInferenceAttempt)
	return attempt, tracked
}

func openAIInferenceUnauthorizedHTTPAttempt(response *http.Response) (openAIInferenceAttempt, bool) {
	if response == nil || response.StatusCode != http.StatusUnauthorized {
		return openAIInferenceAttempt{}, false
	}
	return openAIInferenceHTTPAttempt(response)
}

// The result says whether this was an inference 401, not whether its account
// could be changed. The request can still fail over after a concurrent reauth.
func (s *OpenAIGatewayService) recordOpenAIInferenceHTTPUnauthorized(ctx context.Context, response *http.Response, body []byte) bool {
	attempt, tracked := openAIInferenceUnauthorizedHTTPAttempt(response)
	if tracked && isOpenAIRequestScopedModelError(http.StatusUnauthorized, body) {
		return false
	}
	if tracked {
		s.recordOpenAIInferenceUnauthorized(ctx, attempt.account, body)
	}
	return tracked
}

// Call from conversation forwarding, after any request-level recovery. Tools,
// quota, catalog and diagnostics keep their existing error policies.
func (s *OpenAIGatewayService) handleOpenAIInferenceHTTPError(ctx context.Context, account *Account, response *http.Response, body []byte, canonicalModel ...string) bool {
	if s.recordOpenAIInferenceHTTPUnauthorized(ctx, response, body) {
		return true
	}
	return s.handleOpenAIHTTPAccountUpstreamError(ctx, account, response, body, canonicalModel...)
}

func (s *OpenAIGatewayService) openAIInferenceAccountRepository() OpenAIInferenceAuthErrorRepository {
	if s == nil {
		return nil
	}
	repo := s.accountRepo
	if repo == nil && s.rateLimitService != nil {
		repo = s.rateLimitService.accountRepo
	}
	store, _ := repo.(OpenAIInferenceAuthErrorRepository)
	return store
}

func openAIInferenceBearerMatches(account *Account, headers http.Header) bool {
	authorization := headers.Get("Authorization")
	switch {
	case account.IsOpenAIAgentIdentity():
		// This bearer is minted from the stored task and key instead of
		// being persisted directly in the credential document.
		return authorization != ""
	case account.IsOpenAIOAuthLike():
		if workspace := account.GetChatGPTAccountID(); workspace != "" &&
			headers.Get("chatgpt-account-id") != "" && headers.Get("chatgpt-account-id") != workspace {
			return false
		}
		return sentOpenAIAccessTokenMatches(account, authorization)
	case account.IsOpenAIApiKey():
		key := strings.TrimSpace(account.GetOpenAIProtocolAPIKey())
		return key != "" && authorization == "Bearer "+key
	default:
		return false
	}
}

// Capture the attempted credential document before sending. Reload only if the
// transmitted bearer has already changed (e.g. a proactive OAuth refresh).
func (s *OpenAIGatewayService) openAIInferenceAuthAttemptAccount(ctx context.Context, account *Account, sentHeaders http.Header) *Account {
	if account == nil || !account.IsOpenAI() {
		return nil
	}
	repo := s.openAIInferenceAccountRepository()
	if repo == nil {
		return nil
	}
	if openAIInferenceBearerMatches(account, sentHeaders) {
		return snapshotOpenAIInferenceAttemptAccount(account)
	}
	if !account.IsOpenAIOAuthLike() {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, openAIAccountStateUpdateTimeout)
	defer cancel()
	latest, err := repo.GetByID(ctx, account.ID)
	if err != nil || latest == nil || latest.ID != account.ID || latest.Platform != account.Platform || latest.Type != account.Type ||
		valueOrZero(latest.ProxyID) != valueOrZero(account.ProxyID) || !openAIInferenceBearerMatches(latest, sentHeaders) {
		return nil
	}
	return snapshotOpenAIInferenceAttemptAccount(latest)
}

func snapshotOpenAIInferenceAttemptAccount(account *Account) *Account {
	snapshot := snapshotOAuthRefreshAccount(account)
	for key, value := range snapshot.Credentials {
		snapshot.Credentials[key] = cloneOpenAIInferenceCredentialValue(value)
	}
	return snapshot
}

// Keep the numeric types of the credential document for the JSONB comparison.
func cloneOpenAIInferenceCredentialValue(value any) any {
	switch value := value.(type) {
	case map[string]any:
		result := maps.Clone(value)
		for key, field := range result {
			result[key] = cloneOpenAIInferenceCredentialValue(field)
		}
		return result
	case []any:
		result := slices.Clone(value)
		for i, field := range result {
			result[i] = cloneOpenAIInferenceCredentialValue(field)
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

func (s *OpenAIGatewayService) recordOpenAIInferenceUnauthorized(ctx context.Context, attempted *Account, body []byte) bool {
	if attempted == nil || !attempted.IsOpenAI() || isOpenAIRequestScopedModelError(http.StatusUnauthorized, body) {
		return false
	}
	writer := s.openAIInferenceAccountRepository()
	if writer == nil {
		return false
	}
	stateCtx, cancel := openAIAccountStateContext(ctx)
	defer cancel()

	// Do not store a provider's arbitrary error body or a message that may
	// echo an Authorization header. Known machine codes remain useful in UI.
	message := "OpenAI upstream authentication failed (401)"
	if code := strings.ToLower(strings.TrimSpace(extractUpstreamErrorCode(body))); code == "token_revoked" ||
		code == "token_invalidated" || code == "invalid_api_key" || code == "invalid_token" || code == "token_expired" {
		message += ": " + code
	}
	applied, err := writer.SetOpenAIInferenceAuthErrorIfUnchanged(stateCtx, attempted, message)
	if err != nil {
		slog.Error("openai_inference_401_set_error_failed", "account_id", attempted.ID, "error", err)
		return false
	}
	if !applied {
		return false
	}
	s.BlockAccountScheduling(attempted, time.Time{}, "openai_inference_401")
	if s.rateLimitService != nil && s.rateLimitService.tokenCacheInvalidator != nil && attempted.IsOpenAIOAuthLike() {
		if err := s.rateLimitService.tokenCacheInvalidator.InvalidateToken(stateCtx, attempted); err != nil {
			slog.Warn("oauth_401_invalidate_cache_failed", "account_id", attempted.ID, "error", err)
		}
	}
	return true
}

func (s *OpenAIGatewayService) recordOpenAIInferenceUnauthorizedAfterRefresh(ctx context.Context, owner *Account, bearer string, attempted *Account) {
	if s.openAIInferenceAccountRepository() == nil {
		// With no durable inference tracker, keep the existing OAuth
		// recovery behavior. Production supplies the guarded tracker.
		s.openAITokenProvider.RecordUnauthorizedAfterRefresh(ctx, owner, bearer)
		return
	}
	s.openAITokenProvider.RecordUnauthorizedAfterRefresh(ctx, owner, bearer, attempted)
}
