//go:build integration

package repository

import (
	"context"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

// Start billing first and pause between the subscription and key updates.
// The concurrent operation must wait without holding either downstream row.
func TestGroupMembershipUsesBillingLockOrder(t *testing.T) {
	for _, op := range []string{"delete", "rebind"} {
		t.Run(op, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
			defer cancel()
			user := mustCreateUser(t, integrationEntClient, &service.User{})
			source := mustCreateGroup(t, integrationEntClient, &service.Group{Name: "lock-order-source-" + op, SubscriptionType: service.SubscriptionTypeSubscription, RateMultiplier: 1})
			target := mustCreateGroup(t, integrationEntClient, &service.Group{Name: "lock-order-target-" + op, RateMultiplier: 1})
			t.Cleanup(func() {
				for _, stmt := range []string{"DELETE FROM api_keys WHERE user_id=$1", "DELETE FROM user_subscriptions WHERE user_id=$1", "DELETE FROM users WHERE id=$1"} {
					_, err := integrationDB.ExecContext(context.Background(), stmt, user.ID)
					require.NoError(t, err)
				}
				_, err := integrationDB.ExecContext(context.Background(), "DELETE FROM groups WHERE id IN ($1,$2)", source.ID, target.ID)
				require.NoError(t, err)
			})
			users := newUserRepositoryWithSQL(integrationEntClient, integrationDB)
			groups := newGroupRepositoryWithSQL(integrationEntClient, integrationDB)
			keys := newAPIKeyRepositoryWithSQL(integrationEntClient, integrationDB)
			subs := NewUserSubscriptionRepository(integrationEntClient)
			svc := service.NewAPIKeyService(keys, users, groups, subs, nil, NewAPIKeyCache(testRedis(t)), &config.Config{})
			sub := &service.UserSubscription{UserID: user.ID, GroupID: source.ID, Status: service.SubscriptionStatusActive, ExpiresAt: time.Now().Add(time.Hour)}
			require.NoError(t, subs.Create(ctx, sub))
			key := &service.APIKey{UserID: user.ID, GroupID: &source.ID, Key: "synthetic-lock-order-" + op, Name: "original", Status: service.StatusActive, QuotaUsed: 3, Quota: 10}
			require.NoError(t, keys.Create(ctx, key))
			impact, err := groups.GroupDeleteImpact(ctx, source.ID)
			require.NoError(t, err)
			billing, err := integrationDB.BeginTx(ctx, nil)
			require.NoError(t, err)
			defer func() { _ = billing.Rollback() }()
			require.NoError(t, incrementUsageBillingSubscription(ctx, billing, sub.ID, 1.0))
			var pid int
			require.NoError(t, billing.QueryRowContext(ctx, "SELECT pg_backend_pid()").Scan(&pid))

			done := make(chan error, 1)
			go func() {
				if op == "delete" {
					_, err := groups.DeleteCascadeReviewed(ctx, source.ID, false, &service.GroupDeleteConfirmation{Confirm: true, GroupID: source.ID, ImpactToken: impact.ImpactToken})
					done <- err
					return
				}
				_, err := svc.Update(ctx, key.ID, user.ID, service.UpdateAPIKeyRequest{GroupID: &target.ID})
				done <- err
			}()
			require.Eventually(t, func() bool {
				var blocked bool
				err := scanSingleRow(ctx, integrationDB, `SELECT EXISTS(SELECT 1 FROM pg_stat_activity
					WHERE wait_event_type='Lock' AND query LIKE '%user_subscriptions%' AND $1::integer=ANY(pg_blocking_pids(pid)))`, []any{pid}, &blocked)
				return err == nil && blocked
			}, 5*time.Second, 10*time.Millisecond)
			var id int64
			require.NoError(t, billing.QueryRowContext(ctx, "SELECT id FROM users WHERE id=$1 FOR UPDATE NOWAIT", user.ID).Scan(&id))
			require.NoError(t, billing.QueryRowContext(ctx, "SELECT id FROM api_keys WHERE id=$1 FOR UPDATE NOWAIT", key.ID).Scan(&id))
			_, err = incrementUsageBillingAPIKeyQuota(ctx, billing, key.ID, 1)
			require.NoError(t, err)
			require.NoError(t, billing.Commit())
			require.NoError(t, <-done)

			saved, err := keys.GetByID(ctx, key.ID)
			require.NoError(t, err)
			require.Equal(t, 4.0, saved.QuotaUsed)
			var usage float64
			var deleted bool
			require.NoError(t, scanSingleRow(ctx, integrationDB, "SELECT daily_usage_usd, deleted_at IS NOT NULL FROM user_subscriptions WHERE id=$1", []any{sub.ID}, &usage, &deleted))
			require.Equal(t, 1.0, usage)
			require.Equal(t, op == "delete", deleted)
			if op == "delete" {
				require.Equal(t, source.ID, *saved.GroupID)
				require.Nil(t, saved.Group)
			} else {
				require.Equal(t, target.ID, *saved.GroupID)
			}
		})
	}
}
