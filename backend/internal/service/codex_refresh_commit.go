package service

import (
	"context"
	"crypto/sha256"
	"strings"
	"sync/atomic"
)

type codexRefreshCommitKey struct{}

// One coordinated refresh, not a history of consumed grants. Only digests
// and the original owner's cleanup survive beyond the provider call.
type codexRefreshCommit struct {
	account  int64
	old      [sha256.Size]byte
	rotation atomic.Pointer[codexRefreshRotation]
}

type codexRefreshRotation struct {
	next    [sha256.Size]byte
	resolve func()
}

func withCodexRefreshCommit(ctx context.Context, account *Account) context.Context {
	if !RustCodexEligible(account) || account.ID <= 0 || account.GetOpenAIRefreshToken() == "" {
		return ctx
	}
	return context.WithValue(ctx, codexRefreshCommitKey{}, &codexRefreshCommit{
		account: account.ID, old: sha256.Sum256([]byte(account.GetOpenAIRefreshToken())),
	})
}

// An access-only update can legitimately retain the old refresh token.
// Decide from the provider response before merging stored credentials.
func holdCodexRefreshRotation(ctx context.Context, old [sha256.Size]byte, refresh string, resolve func()) bool {
	c, _ := ctx.Value(codexRefreshCommitKey{}).(*codexRefreshCommit)
	if c == nil || c.account != CodexAuxiliaryAccountFromContext(ctx) || c.old != old || strings.TrimSpace(refresh) == "" {
		return false
	}
	next := sha256.Sum256([]byte(refresh))
	if old == next {
		return false
	}
	c.rotation.CompareAndSwap(nil, &codexRefreshRotation{next: next, resolve: resolve})
	return true
}

// Only a successful credential CAS for this rotation can authorize cleanup.
// A failed CAS, rollback, or lost commit result leaves the original claim in
// place. A replacement credential has a different key and remains usable.
func confirmCodexRefreshOnCommit(ctx context.Context, attempted *Account, credentials map[string]any) {
	c, _ := ctx.Value(codexRefreshCommitKey{}).(*codexRefreshCommit)
	if c == nil || c.account != attempted.ID || c.old != sha256.Sum256([]byte(attempted.GetOpenAIRefreshToken())) {
		return
	}
	r := c.rotation.Load()
	refresh, _ := credentials["refresh_token"].(string)
	if r != nil && r.next == sha256.Sum256([]byte(refresh)) && c.rotation.CompareAndSwap(r, nil) {
		AfterAccountCommit(ctx, func(context.Context) { r.resolve() })
	}
}
