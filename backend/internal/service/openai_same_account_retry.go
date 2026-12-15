package service

import (
	"context"
	"encoding/hex"
)

// OpenAISameAccountRetry constrains one HTTP retry without retaining the
// selected credential or bypassing a new scheduling and admission pass.
type OpenAISameAccountRetry struct {
	accountID int64
	owner     string
	failure   *UpstreamFailoverError
}

type openAISameAccountRetryKey struct{}

func openAISameAccountRetryOwner(account *Account) string {
	// Setup tokens have no refreshable OAuth identity and cannot be
	// distinguished by the native previous-response owner helper.
	if account.Platform == PlatformOpenAI && account.Type == AccountTypeSetupToken {
		digest := openAICredentialAttemptDigest(account)
		if digest != [32]byte{} {
			return "setup:" + hex.EncodeToString(digest[:])
		}
		return ""
	}
	return openAIResponseAuthOwnerFingerprint(account)
}

func NewOpenAISameAccountRetry(account *Account, failure *UpstreamFailoverError) *OpenAISameAccountRetry {
	if account == nil || account.Platform != PlatformOpenAI || failure == nil {
		return nil
	}
	return &OpenAISameAccountRetry{account.ID, openAISameAccountRetryOwner(account), failure}
}

// SelectionContext is only for the scheduler. A queue wake-up must still
// select this owner, but a later authorized cross-account attempt must not.
func (r *OpenAISameAccountRetry) SelectionContext(ctx context.Context) context.Context {
	if r == nil {
		return ctx
	}
	return context.WithValue(ctx, openAISameAccountRetryKey{}, r.accountID)
}

// RejectSelection also covers previous-response and custom selectors that
// can return a credential directly. Preserve the original upstream failure
// if the owner became ineligible, disappeared or was reauthorized.
func (r *OpenAISameAccountRetry) RejectSelection(selection *AccountSelectionResult, err error) *UpstreamFailoverError {
	if r == nil {
		return nil
	}
	if err == nil && selection != nil && selection.Account != nil && r.accountID == selection.Account.ID &&
		r.owner != "" && r.owner == openAISameAccountRetryOwner(selection.Account) {
		// A slot wait cannot acquire an alternative under the same retry permit.
		selection.TryAcquireAlternative = nil
		return nil
	}
	if selection != nil && selection.Acquired && selection.ReleaseFunc != nil {
		selection.ReleaseFunc()
	}
	return r.failure
}
