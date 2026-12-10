package service

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/gin-gonic/gin"
)

const (
	OpenAICredentialReasonReauthRequired     GatewayFailureReason = "openai_oauth_reauth_required"
	OpenAICredentialUnavailableClientMessage                      = "No healthy OpenAI OAuth account is currently available"
)

// OpenAICredentialDisableRepository closes scheduling for the credential that
// failed. A concurrent reauthorization takes precedence over the old failure.
type OpenAICredentialDisableRepository interface {
	DisableOpenAICredentialIfUnchanged(context.Context, *Account) (bool, error)
}

type openAICredentialFailureAccountError struct {
	cause   error
	account *Account
}

func (e *openAICredentialFailureAccountError) Error() string { return e.cause.Error() }
func (e *openAICredentialFailureAccountError) Unwrap() error { return e.cause }

func withOpenAICredentialFailureAccount(err error, account *Account) error {
	if err == nil || !account.IsOpenAIOAuthLike() {
		return err
	}
	return &openAICredentialFailureAccountError{cause: err, account: snapshotOAuthRefreshAccount(account)}
}

// Credential acquisition precedes inference. A rejected refresh token must
// enter the same bounded account failover loop as an upstream auth failure,
// without attributing the token endpoint's status or proxy to inference.
func (s *OpenAIGatewayService) openAICredentialFailoverError(ctx context.Context, c *gin.Context, account *Account, err error) error {
	if err == nil || !account.IsOpenAIOAuthLike() {
		return err
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	reason := OpenAIUpstreamAccessStateReason
	message := errOpenAIInferenceAccountDisabled.Error()
	if !errors.Is(err, errOpenAIInferenceAccountDisabled) {
		var rejection *openai.RefreshTokenError
		if !account.IsOpenAIOAuth() || !errors.As(err, &rejection) || !rejection.Permanent {
			return err
		}
		reason = OpenAICredentialReasonReauthRequired
		message = rejection.Error()
	}

	var failure *openAICredentialFailureAccountError
	if !errors.As(err, &failure) || failure.account.ID != account.ID || failure.account.Type != account.Type {
		return err
	}
	s.disableUnavailableOpenAICredential(ctx, failure.account)
	appendOpsUpstreamError(c, OpsUpstreamErrorEvent{
		ProxyID:   nil,
		ProxyName: opsProxyNameUnknown,
		Platform:  PlatformOpenAI,
		AccountID: account.ID,
		Stage:     string(GatewayFailureStageAccountAuth),
		Scope:     string(GatewayFailureScopeAccount),
		Reason:    string(reason),
		Kind:      "credential_failover",
		Message:   message,
	})
	return &UpstreamFailoverError{
		Stage:             GatewayFailureStageAccountAuth,
		Scope:             GatewayFailureScopeAccount,
		Reason:            reason,
		NextAccountAction: NextAccountRetry,
		ClientStatusCode:  http.StatusServiceUnavailable,
		ClientMessage:     OpenAICredentialUnavailableClientMessage,
	}
}

func (s *OpenAIGatewayService) disableUnavailableOpenAICredential(ctx context.Context, account *Account) {
	repo := s.accountRepo
	if repo == nil && s.openAITokenProvider != nil {
		repo = s.openAITokenProvider.accountRepo
	}
	writer, ok := repo.(OpenAICredentialDisableRepository)
	if !ok {
		slog.Error("openai_credential_disable_repository_unavailable", "account_id", account.ID)
		return
	}
	stateCtx, cancel := openAIAccountStateContext(ctx)
	defer cancel()
	applied, err := writer.DisableOpenAICredentialIfUnchanged(stateCtx, account)
	if err != nil {
		slog.Error("openai_credential_disable_failed", "account_id", account.ID, "error", err)
		return
	}
	if applied {
		s.BlockAccountScheduling(account, time.Time{}, string(OpenAIUpstreamAccessStateReason))
		slog.Info("openai_credential_account_disabled", "account_id", account.ID)
	}
}
