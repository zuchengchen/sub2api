package repository

import (
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/ent/userallowedgroup"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func TestAPIKeyRepositorySQLiteRechecksBothGroupPermissions(t *testing.T) {
	ctx := t.Context()
	repo, client := newAPIKeyRepoSQLite(t)
	owner := mustCreateAPIKeyRepoUser(t, ctx, client, "membership-change@example.test")
	source, err := client.Group.Create().SetName("source").SetStatus(service.StatusActive).SetIsExclusive(true).Save(ctx)
	require.NoError(t, err)
	target, err := client.Group.Create().SetName("target").SetStatus(service.StatusActive).SetSubscriptionType(service.SubscriptionTypeSubscription).Save(ctx)
	require.NoError(t, err)
	grant := func() {
		t.Helper()
		_, err := client.UserAllowedGroup.Create().SetUserID(owner.ID).SetGroupID(source.ID).Save(ctx)
		require.NoError(t, err)
	}
	grant()
	subs := NewUserSubscriptionRepository(client)
	sub := &service.UserSubscription{UserID: owner.ID, GroupID: target.ID, ExpiresAt: time.Now().Add(time.Hour), Status: service.SubscriptionStatusActive}
	require.NoError(t, subs.Create(ctx, sub))
	key := &service.APIKey{UserID: owner.ID, Key: "synthetic-rebind-ownership", Name: "original", Status: service.StatusActive, GroupID: &source.ID, Quota: 12, QuotaUsed: 7}
	require.NoError(t, repo.Create(ctx, key))

	// A stale regular editor cannot carry another field through a recovery.
	key.GroupID = &target.ID
	key.Name = "stale edit"
	fields := service.APIKeyUpdateFields{GroupID: true, Name: true, UserBinding: &service.UserKeyBinding{PreviousGroupID: &source.ID}}
	_, err = client.UserAllowedGroup.Delete().Where(userallowedgroup.UserIDEQ(owner.ID), userallowedgroup.GroupIDEQ(source.ID)).Exec(ctx)
	require.NoError(t, err)
	require.ErrorIs(t, repo.Update(ctx, key, fields), service.ErrKeyRebindRequired)
	saved, err := client.APIKey.Get(ctx, key.ID)
	require.NoError(t, err)
	require.Equal(t, source.ID, *saved.GroupID)
	require.Equal(t, "original", saved.Name)

	fields.Name = false
	fields.UserBinding.Confirmed = true
	require.NoError(t, subs.ExtendExpiry(ctx, sub.ID, time.Now().Add(-time.Hour)))
	require.ErrorIs(t, repo.Update(ctx, key, fields), service.ErrGroupNotAllowed)
	require.NoError(t, subs.ExtendExpiry(ctx, sub.ID, time.Now().Add(time.Hour)))
	require.NoError(t, repo.Update(ctx, key, fields))
	require.ErrorIs(t, repo.Update(ctx, key, fields), service.ErrKeyBindingChanged)
	saved, err = client.APIKey.Get(ctx, key.ID)
	require.NoError(t, err)
	require.Equal(t, target.ID, *saved.GroupID)
	require.Equal(t, "original", saved.Name)
	require.Equal(t, 7.0, saved.QuotaUsed)

	// A regular change still works with fresh grants on both sides.
	grant()
	key.GroupID = &source.ID
	fields.UserBinding = &service.UserKeyBinding{PreviousGroupID: &target.ID}
	require.NoError(t, repo.Update(ctx, key, fields))
}
