//go:build integration

package repository

import (
	"context"
	"errors"
	"testing"
	"time"

	dbent "github.com/Wei-Shaw/sub2api/ent"
	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

func TestGroupDeleteReviewFollowsSubscriptionsAfterTypeChange(t *testing.T) {
	ctx := t.Context()
	tx := testEntTx(t)
	client := tx.Client()
	groups := newGroupRepositoryWithSQL(client, tx)
	subs := NewUserSubscriptionRepository(client)
	user := mustCreateUser(t, client, &service.User{})
	group := mustCreateGroup(t, client, &service.Group{Name: "converted-subscription", SubscriptionType: service.SubscriptionTypeSubscription, RateMultiplier: 1})
	sub := &service.UserSubscription{UserID: user.ID, GroupID: group.ID, ExpiresAt: time.Now().Add(time.Hour), Status: service.SubscriptionStatusActive}
	require.NoError(t, subs.Create(ctx, sub))
	require.NoError(t, client.Group.UpdateOneID(group.ID).SetSubscriptionType(service.SubscriptionTypeStandard).Exec(ctx))

	cfg := &config.Config{}
	cache := NewBillingCache(testRedis(t))
	billing := service.NewBillingCacheService(cache, nil, subs, nil, nil, nil, cfg, nil)
	t.Cleanup(billing.Stop)
	admin := service.NewAdminService(cfg, nil, groups, nil, nil, nil, nil, nil, nil, billing, nil, nil, nil, client, nil, nil, subs, nil, nil, nil, nil, nil, nil, nil, nil, nil)
	require.NoError(t, cache.SetSubscriptionCache(ctx, user.ID, group.ID, &service.SubscriptionCacheData{Status: sub.Status, ExpiresAt: sub.ExpiresAt}))

	impact, err := admin.DeleteGroupReviewed(ctx, group.ID, false, nil)
	require.ErrorIs(t, err, service.ErrGroupDeleteConfirmationRequired)
	require.Equal(t, 1, impact.ActiveSubscriptionCount)
	require.Equal(t, 1, impact.UserCount)
	require.Zero(t, impact.KeyCount)
	_, err = cache.GetSubscriptionCache(ctx, user.ID, group.ID)
	require.NoError(t, err)
	_, err = subs.GetByID(ctx, sub.ID)
	require.NoError(t, err)

	_, err = admin.DeleteGroupReviewed(ctx, group.ID, false, &service.GroupDeleteConfirmation{Confirm: true, GroupID: group.ID, ImpactToken: impact.ImpactToken})
	require.NoError(t, err)
	_, err = subs.GetByID(ctx, sub.ID)
	require.ErrorIs(t, err, service.ErrSubscriptionNotFound)
	active, err := subs.ListActiveByUserID(ctx, user.ID)
	require.NoError(t, err)
	require.Empty(t, active)
	require.Eventually(t, func() bool {
		_, err := cache.GetSubscriptionCache(ctx, user.ID, group.ID)
		return errors.Is(err, redis.Nil)
	}, 3*time.Second, 10*time.Millisecond)
}

func TestKeyRebindRechecksPermissionsAndOwnerAfterConcurrentWrites(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	user := mustCreateUser(t, integrationEntClient, &service.User{})
	source := mustCreateGroup(t, integrationEntClient, &service.Group{Name: "move-source", SubscriptionType: service.SubscriptionTypeSubscription, RateMultiplier: 1})
	target := mustCreateGroup(t, integrationEntClient, &service.Group{Name: "move-target", IsExclusive: true, RateMultiplier: 1})
	other := mustCreateGroup(t, integrationEntClient, &service.Group{Name: "move-other", RateMultiplier: 1})
	t.Cleanup(func() {
		for _, stmt := range []string{"DELETE FROM api_keys WHERE user_id=$1", "DELETE FROM user_subscriptions WHERE user_id=$1", "DELETE FROM user_allowed_groups WHERE user_id=$1", "DELETE FROM users WHERE id=$1"} {
			_, err := integrationDB.ExecContext(context.Background(), stmt, user.ID)
			require.NoError(t, err)
		}
		_, err := integrationDB.ExecContext(context.Background(), "DELETE FROM groups WHERE id IN ($1,$2,$3)", source.ID, target.ID, other.ID)
		require.NoError(t, err)
	})
	users := newUserRepositoryWithSQL(integrationEntClient, integrationDB)
	groups := newGroupRepositoryWithSQL(integrationEntClient, integrationDB)
	keys := newAPIKeyRepositoryWithSQL(integrationEntClient, integrationDB)
	subs := NewUserSubscriptionRepository(integrationEntClient)
	svc := service.NewAPIKeyService(keys, users, groups, subs, nil, NewAPIKeyCache(testRedis(t)), &config.Config{})
	sub := &service.UserSubscription{UserID: user.ID, GroupID: source.ID, Status: service.SubscriptionStatusActive, ExpiresAt: time.Now().Add(time.Hour)}
	require.NoError(t, subs.Create(ctx, sub))
	require.NoError(t, users.AddGroupToAllowedGroups(ctx, user.ID, target.ID))
	key := &service.APIKey{UserID: user.ID, Key: "synthetic-race-rebind", Name: "original", GroupID: &source.ID, Status: service.StatusActive, QuotaUsed: 3, Quota: 10}
	require.NoError(t, keys.Create(ctx, key))

	// The precheck sees the old, committed row. Wait for the write transaction
	// to block on the exact writer before committing its concurrent change.
	race := func(change func(*dbent.Tx), req service.UpdateAPIKeyRequest, want error, wantGroup int64) {
		t.Helper()
		writer, err := integrationEntClient.Tx(ctx)
		require.NoError(t, err)
		defer func() { _ = writer.Rollback() }()
		change(writer)
		var pid int
		require.NoError(t, scanSingleRow(ctx, writer.Client(), "SELECT pg_backend_pid()", nil, &pid))
		done := make(chan error, 1)
		go func() {
			_, err := svc.Update(ctx, key.ID, user.ID, req)
			done <- err
		}()
		require.Eventually(t, func() bool {
			var blocked bool
			err := scanSingleRow(ctx, integrationDB, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity
				WHERE wait_event_type='Lock' AND $1::integer=ANY(pg_blocking_pids(pid)))`, []any{pid}, &blocked)
			return err == nil && blocked
		}, 4*time.Second, 10*time.Millisecond)
		require.NoError(t, writer.Commit())
		require.ErrorIs(t, <-done, want)
		saved, err := keys.GetByID(ctx, key.ID)
		require.NoError(t, err)
		require.Equal(t, wantGroup, *saved.GroupID)
		require.Equal(t, key.Name, saved.Name)
		require.Equal(t, key.QuotaUsed, saved.QuotaUsed)
	}

	stale := "stale edit"
	race(func(writer *dbent.Tx) {
		require.NoError(t, writer.Client().UserSubscription.UpdateOneID(sub.ID).SetExpiresAt(time.Now().Add(-time.Hour)).Exec(ctx))
	}, service.UpdateAPIKeyRequest{Name: &stale, GroupID: &target.ID}, service.ErrKeyRebindRequired, source.ID)

	confirmed := service.UpdateAPIKeyRequest{ConfirmRebind: true, FromGroupID: &source.ID, GroupID: &target.ID}
	race(func(writer *dbent.Tx) {
		_, err := writer.Client().ExecContext(ctx, "DELETE FROM user_allowed_groups WHERE user_id=$1 AND group_id=$2", user.ID, target.ID)
		require.NoError(t, err)
	}, confirmed, service.ErrGroupNotAllowed, source.ID)

	require.NoError(t, users.AddGroupToAllowedGroups(ctx, user.ID, target.ID))
	race(func(writer *dbent.Tx) {
		require.NoError(t, writer.Client().APIKey.UpdateOneID(key.ID).SetGroupID(other.ID).Exec(ctx))
	}, confirmed, service.ErrKeyBindingChanged, other.ID)
}
