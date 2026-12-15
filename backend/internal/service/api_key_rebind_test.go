//go:build unit

package service

import (
	"context"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
)

type rebindGroups struct {
	GroupRepository
	group *Group
}

func (r rebindGroups) GetByID(context.Context, int64) (*Group, error)     { return r.group, nil }
func (r rebindGroups) GetByIDLite(context.Context, int64) (*Group, error) { return r.group, nil }

type rebindSubscriptions struct{ UserSubscriptionRepository }

func (rebindSubscriptions) GetActiveByUserIDAndGroupID(context.Context, int64, int64) (*UserSubscription, error) {
	return nil, ErrSubscriptionNotFound
}

func TestAPIKeyGroupRecoveryOnlyConfirmedOwnerAndEligibleTarget(t *testing.T) {
	ctx := t.Context()
	source, dest, stale := int64(10), int64(12), int64(8)
	repo := &apiKeyRepoStub{apiKey: &APIKey{ID: 7, UserID: 55, Key: "synthetic", GroupID: &source, Status: StatusAPIKeyQuotaExhausted, Quota: 20, QuotaUsed: 20, Concurrency: 1, Usage1d: 5, IPWhitelist: []string{"127.0.0.1"}}}
	target := &Group{ID: dest, Status: StatusActive}
	user := &User{ID: 55, Status: StatusActive}
	svc := NewAPIKeyService(repo, &visibilityUserRepo{user: user}, rebindGroups{group: target}, rebindSubscriptions{}, nil, nil, &config.Config{})
	valid := UpdateAPIKeyRequest{ConfirmRebind: true, FromGroupID: &source, GroupID: &dest}
	_, err := svc.KeyRebindTarget(ctx, 7, 99, dest)
	require.ErrorIs(t, err, ErrAPIKeyNotFound)
	_, err = svc.Update(ctx, 7, 99, valid)
	require.ErrorIs(t, err, ErrInsufficientPerms)
	_, err = svc.Update(ctx, 7, 55, UpdateAPIKeyRequest{GroupID: &dest})
	require.ErrorIs(t, err, ErrKeyRebindRequired)
	bad := valid
	bad.FromGroupID = &stale
	_, err = svc.Update(ctx, 7, 55, bad)
	require.ErrorIs(t, err, ErrKeyBindingChanged)
	bad = valid
	reset := true
	bad.ResetQuota = &reset
	_, err = svc.Update(ctx, 7, 55, bad)
	require.Error(t, err)
	denied := func() {
		t.Helper()
		_, err := svc.KeyRebindTarget(ctx, 7, 55, dest)
		require.ErrorIs(t, err, ErrGroupNotAllowed)
		_, err = svc.Update(ctx, 7, 55, valid)
		require.ErrorIs(t, err, ErrGroupNotAllowed)
	}
	target.Status = StatusDisabled
	denied()
	target.Status = StatusActive
	target.IsExclusive = true
	denied()
	target.IsExclusive = false
	user.RestrictPublicGroups = true
	denied()
	user.AllowedGroups = []int64{dest}
	target.SubscriptionType = SubscriptionTypeSubscription
	denied()
	target.SubscriptionType = SubscriptionTypeStandard
	require.Empty(t, repo.updatedKeys)
	preview, err := svc.KeyRebindTarget(ctx, 7, 55, dest)
	require.NoError(t, err)
	require.Equal(t, &source, preview.FromGroupID)
	got, err := svc.Update(ctx, 7, 55, valid)
	require.NoError(t, err)
	require.Equal(t, &dest, got.GroupID)
	require.Same(t, target, got.Group)
	require.Equal(t, repo.apiKey.Status, got.Status)
	require.Equal(t, repo.apiKey.QuotaUsed, got.QuotaUsed)
	require.Equal(t, repo.apiKey.Concurrency, got.Concurrency)
	require.Equal(t, repo.apiKey.Usage1d, got.Usage1d)
	require.Equal(t, repo.apiKey.Key, got.Key)
	require.Equal(t, repo.apiKey.IPWhitelist, got.IPWhitelist)
	require.Len(t, repo.updatedKeys, 1)
}
