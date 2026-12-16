//go:build integration

package repository

import (
	"context"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func TestGroupDeleteLocksFallbacksBeforeKeys(t *testing.T) {
	for _, tc := range []struct {
		name      string
		confirmed bool
		late      bool
	}{
		{name: "confirmed_move", confirmed: true},
		{name: "ordinary_move_to_lower_id"},
		{name: "new_referrer_while_waiting", late: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			user := mustCreateUser(t, integrationEntClient, &service.User{})
			source := mustCreateGroup(t, integrationEntClient, &service.Group{Name: "delete-first-" + tc.name, RateMultiplier: 1})
			dest := mustCreateGroup(t, integrationEntClient, &service.Group{Name: "delete-second-" + tc.name, RateMultiplier: 1})
			if !tc.confirmed && !tc.late {
				source, dest = dest, source
				require.Less(t, dest.ID, source.ID)
			}
			t.Cleanup(func() {
				for _, stmt := range []string{"DELETE FROM api_keys WHERE user_id=$1", "DELETE FROM users WHERE id=$1"} {
					_, err := integrationDB.ExecContext(context.Background(), stmt, user.ID)
					require.NoError(t, err)
				}
				_, err := integrationDB.ExecContext(context.Background(), "DELETE FROM groups WHERE id IN ($1,$2)", source.ID, dest.ID)
				require.NoError(t, err)
			})
			groups := newGroupRepositoryWithSQL(integrationEntClient, integrationDB)
			keys := newAPIKeyRepositoryWithSQL(integrationEntClient, integrationDB)
			key := &service.APIKey{UserID: user.ID, GroupID: &source.ID, Key: "synthetic-fallback-" + tc.name, Name: "test", Status: service.StatusActive, Quota: 9, QuotaUsed: 3}
			require.NoError(t, keys.Create(ctx, key))
			if tc.confirmed {
				require.NoError(t, integrationEntClient.Group.UpdateOneID(dest.ID).SetFallbackGroupID(source.ID).Exec(ctx))
			} else if !tc.late {
				require.NoError(t, integrationEntClient.Group.UpdateOneID(dest.ID).SetFallbackGroupIDOnInvalidRequest(source.ID).Exec(ctx))
			}
			before, err := groups.GroupDeleteImpact(ctx, source.ID)
			require.NoError(t, err)
			require.Equal(t, 1, before.KeyCount)
			confirmation := &service.GroupDeleteConfirmation{Confirm: true, GroupID: source.ID, ImpactToken: before.ImpactToken}
			writer, err := integrationEntClient.Tx(ctx)
			require.NoError(t, err)
			defer func() { _ = writer.Rollback() }()
			client := writer.Client()
			if tc.late {
				// The new reference is invisible in the initial lock snapshot.
				require.NoError(t, lockLiveGroups(ctx, client, []int64{source.ID}))
				require.NoError(t, client.Group.UpdateOneID(dest.ID).SetFallbackGroupID(source.ID).Exec(ctx))
			} else {
				// Pause a move after the first group lock. Previously deletion
				// held the key (and source group) while waiting for dest.
				require.NoError(t, lockLiveGroups(ctx, client, []int64{dest.ID}))
			}
			var pid int
			require.NoError(t, scanSingleRow(ctx, client, "SELECT pg_backend_pid()", nil, &pid))
			done := make(chan error, 1)
			go func() {
				_, err := groups.DeleteCascadeReviewed(ctx, source.ID, false, confirmation)
				done <- err
			}()
			require.Eventually(t, func() bool {
				var waiting bool
				err := scanSingleRow(ctx, integrationDB, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity
					WHERE wait_event_type='Lock' AND $1::integer=ANY(pg_blocking_pids(pid)))`, []any{pid}, &waiting)
				return err == nil && waiting
			}, 5*time.Second, 10*time.Millisecond)

			if !tc.late {
				var id int64
				if !tc.confirmed {
					require.NoError(t, scanSingleRow(ctx, client, "SELECT id FROM groups WHERE id=$1 FOR SHARE NOWAIT", []any{source.ID}, &id))
				}
				require.NoError(t, scanSingleRow(ctx, client, "SELECT id FROM api_keys WHERE id=$1 FOR UPDATE NOWAIT", []any{key.ID}, &id))
				key.GroupID = &dest.ID
				require.NoError(t, newAPIKeyRepositoryWithSQL(client, writer).Update(ctx, key, service.APIKeyUpdateFields{
					GroupID: true, UserBinding: &service.UserKeyBinding{PreviousGroupID: &source.ID, Confirmed: tc.confirmed},
				}))
			}
			require.NoError(t, writer.Commit())
			require.ErrorIs(t, <-done, service.ErrGroupDeleteImpactChanged)
			require.Equal(t, before.ImpactToken, confirmation.ImpactToken)
			after, err := groups.GroupDeleteImpact(ctx, source.ID)
			require.NoError(t, err)
			if tc.late {
				require.Equal(t, before.ImpactToken, after.ImpactToken)
			} else {
				require.Zero(t, after.KeyCount)
				require.NotEqual(t, before.ImpactToken, after.ImpactToken)
				_, err = groups.DeleteCascadeReviewed(ctx, source.ID, false, confirmation)
				require.ErrorIs(t, err, service.ErrGroupDeleteImpactChanged)
			}
			check := func() *service.Group {
				t.Helper()
				got, err := groups.GetByIDLite(ctx, dest.ID)
				require.NoError(t, err)
				return got
			}
			got := check()
			if tc.confirmed || tc.late {
				require.Equal(t, &source.ID, got.FallbackGroupID)
			} else {
				require.Equal(t, &source.ID, got.FallbackGroupIDOnInvalidRequest)
			}
			// A new, explicit review succeeds and clears the appropriate link.
			_, err = groups.DeleteCascadeReviewed(ctx, source.ID, false, &service.GroupDeleteConfirmation{Confirm: true, GroupID: source.ID, ImpactToken: after.ImpactToken})
			require.NoError(t, err)
			got = check()
			require.Nil(t, got.FallbackGroupID)
			require.Nil(t, got.FallbackGroupIDOnInvalidRequest)
			saved, err := keys.GetByID(ctx, key.ID)
			require.NoError(t, err)
			require.Equal(t, key.GroupID, saved.GroupID)
			require.Equal(t, key.QuotaUsed, saved.QuotaUsed)
		})
	}
}
