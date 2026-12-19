package service

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/tidwall/gjson"
)

const AccountStatusInactive = "inactive"

var errOpenAIInferenceAccountDisabled = errors.New("OpenAI inference account is disabled")

func isOpenAIFreePlanType(planType string) bool {
	return NormalizeAccountPlanType(planType) == "free"
}

func (a *Account) IsOpenAIFreePlan() bool {
	if !a.IsOpenAIOAuthLike() {
		return false
	}
	planType, _ := a.Credentials["plan_type"].(string)
	return isOpenAIFreePlanType(planType)
}

func openAIInferenceAccountDisabled(a *Account) bool {
	return a.IsOpenAIOAuthLike() && (a.Status == AccountStatusInactive || a.IsOpenAIFreePlan())
}

// OpenAIFreePlanRepository applies an upstream plan observation only to the
// credential and proxy used to obtain it.
type OpenAIFreePlanRepository interface {
	ApplyOpenAIFreePlanIfUnchanged(ctx context.Context, attempted *Account) (bool, error)
}

func applyOpenAIFreePlanObservation(ctx context.Context, repo AccountRepository, attempted *Account) (bool, error) {
	writer, ok := repo.(OpenAIFreePlanRepository)
	if !ok || !attempted.IsOpenAIOAuthLike() {
		return false, nil
	}
	return writer.ApplyOpenAIFreePlanIfUnchanged(ctx, attempted)
}

func openAIReportsFreePlan(status int, body []byte) bool {
	if status != http.StatusTooManyRequests {
		return false
	}
	e, ok := normalizeOpenAIUpstreamError(body)
	if !ok || (e.StatusCode != 0 && e.StatusCode != status) {
		return false
	}
	if e.Type != string(OpenAIQuotaExhaustedReason) && e.Code != string(OpenAIQuotaExhaustedReason) &&
		e.Type != "rate_limit_exceeded" && e.Code != "rate_limit_exceeded" {
		return false
	}
	plan := gjson.GetBytes(e.ErrorBody, "error.plan_type")
	return plan.Type == gjson.String && isOpenAIFreePlanType(plan.String())
}

func recordOpenAIFreePlan(ctx context.Context, repo AccountRepository, attempted *Account) bool {
	if !attempted.IsOpenAIOAuthLike() {
		return false
	}
	stateCtx, cancel := openAIAccountStateContext(ctx)
	defer cancel()
	applied, err := applyOpenAIFreePlanObservation(stateCtx, repo, attempted)
	if err != nil {
		slog.Error("openai_free_plan_disable_failed", "account_id", attempted.ID, "error", err)
		return false
	}
	if applied {
		slog.Info("openai_free_plan_account_disabled", "account_id", attempted.ID)
	}
	return applied
}

func (s *OpenAIGatewayService) recordOpenAIFreePlan(ctx context.Context, attempted *Account) {
	if s == nil {
		return
	}
	repo := s.accountRepo
	if repo == nil && s.rateLimitService != nil {
		repo = s.rateLimitService.accountRepo
	}
	if recordOpenAIFreePlan(ctx, repo, attempted) {
		s.BlockAccountScheduling(attempted, time.Time{}, "openai_free_plan")
	}
}

func (s *OpenAIGatewayService) handleOpenAIHTTPAccountUpstreamError(ctx context.Context, account *Account, response *http.Response, body []byte, model ...string) bool {
	// SIWC authentication rejection was handled against the exact grant at send.
	// The legacy SIWC grant owns no account-wide Codex quota or policy state.
	if account.IsSIWCEnabled() {
		if response.StatusCode == http.StatusUnauthorized {
			return true
		}
		if account.AuthConnectionID == "" {
			return false
		}
	}
	if account.IsOpenAIOAuthLike() && openAIReportsFreePlan(response.StatusCode, body) {
		if attempt, tracked := openAIInferenceHTTPAttempt(response); tracked {
			account = attempt.account
		}
		s.recordOpenAIFreePlan(ctx, account)
		return true
	}
	if account.IsOpenAICompatible() && s.modelUnavailableAccountRepository() != nil && isOpenAIRequestScopedModelError(response.StatusCode, body) {
		// Share the verified attempt and sync.Once with the terminal writer.
		s.observeOpenAIHTTPModelUnavailable(response, response.StatusCode, body)
		return false
	}
	return s.handleOpenAIAccountUpstreamError(ctx, account, response.StatusCode, response.Header, body, model...)
}
