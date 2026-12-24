package service

import (
	"context"
	"net/http"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
)

type codexAuxiliaryAccountKey struct{}
type codexRefreshImportKey struct{}

// WithCodexRefreshImport is set only by the authenticated import endpoint after
// validation. A missing account ID alone never authorizes an unbound refresh.
func WithCodexRefreshImport(ctx context.Context, clientID string) context.Context {
	return context.WithValue(ctx, codexRefreshImportKey{}, clientID == openai.ClientID)
}

func CodexRefreshImportFromContext(ctx context.Context) bool {
	return ctx.Value(codexRefreshImportKey{}) == true &&
		ctx.Value(codexAuxiliaryAccountKey{}) == nil && openai.CodexAuthAccountFromContext(ctx) == 0
}

// WithCodexAuxiliaryAccount binds a positive transport decision to its credential
// owner. Never infer eligibility from an OAuth account ID or a shared req client.
func WithCodexAuxiliaryAccount(ctx context.Context, account *Account) context.Context {
	var id int64
	if account != nil && account.ID > 0 && RustCodexEligible(account) {
		id = account.ID
		ctx = openai.WithCodexAuthAccount(ctx, id)
	}
	return context.WithValue(ctx, codexAuxiliaryAccountKey{}, id)
}

func CodexAuxiliaryAccountFromContext(ctx context.Context) int64 {
	id, _ := ctx.Value(codexAuxiliaryAccountKey{}).(int64)
	if id != openai.CodexAuthAccountFromContext(ctx) {
		return 0
	}
	return id
}

// CodexLoginOwner distinguishes a new authorization (no owner, full rollout
// only) from an account-bound callback. A rejected binding must never become
// an unbound login simply because its account ID is unavailable.
func CodexLoginOwner(ctx context.Context) (int64, bool) {
	if ctx.Value(codexAuxiliaryAccountKey{}) == nil {
		return 0, openai.CodexAuthAccountFromContext(ctx) == 0
	}
	id := CodexAuxiliaryAccountFromContext(ctx)
	return id, id > 0
}

// Never include the underlying URL, credentials or response in this error.
var ErrCodexOAuthDeliveryUnknown = infraerrors.New(http.StatusBadGateway, "CODEX_OAUTH_DELIVERY_UNKNOWN",
	"Codex OAuth delivery could not be confirmed. Verify authorization before retrying.")
