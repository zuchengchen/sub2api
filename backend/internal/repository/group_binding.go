package repository

import (
	"context"
	"database/sql"
	"errors"

	"entgo.io/ent/dialect"
	dbent "github.com/Wei-Shaw/sub2api/ent"
	"github.com/Wei-Shaw/sub2api/ent/group"
	"github.com/Wei-Shaw/sub2api/internal/service"
)

// A normal FK does not reject references to soft-deleted groups. Hold the
// live-group lock until the binding write commits, including in outer signup,
// redemption and administrator transactions.
func withLiveGroup(ctx context.Context, client *dbent.Client, groupID int64, write func(*dbent.Client) error) error {
	tx, err := client.Tx(ctx)
	if err == nil {
		defer func() { _ = tx.Rollback() }()
		client = tx.Client()
	} else if !errors.Is(err, dbent.ErrTxStarted) {
		return err
	}
	if client.Driver().Dialect() == dialect.SQLite {
		// SQLite has no row-level FOR SHARE. Keep the live check and write
		// in one transaction so a stale snapshot cannot be promoted to a writer.
		live, err := client.Group.Query().Where(group.IDEQ(groupID), group.DeletedAtIsNil()).Exist(ctx)
		if err != nil {
			return err
		}
		if !live {
			return service.ErrGroupNotFound
		}
	} else if err := lockLiveGroups(ctx, client, []int64{groupID}); err != nil {
		return err
	}
	if err := write(client); err != nil {
		return err
	}
	if tx != nil {
		return tx.Commit()
	}
	return nil
}

// Recheck the user's eligibility under the same locks as the final key write.
// The target group is already locked. Admin grant operations have a separate
// authorization path and intentionally never use this user-only check.
func lockUserKeyBinding(ctx context.Context, client *dbent.Client, key *service.APIKey, binding *service.UserKeyBinding) error {
	var restricted, exclusive bool
	var subscriptionType string
	err := scanSingleRow(ctx, client, `SELECT u.restrict_public_groups,g.is_exclusive,g.subscription_type
        FROM users u CROSS JOIN groups g
        WHERE u.id=$1 AND u.deleted_at IS NULL AND u.status='active'
        AND g.id=$2 AND g.deleted_at IS NULL AND g.status='active'
        FOR SHARE OF u`, []any{key.UserID, *key.GroupID}, &restricted, &exclusive, &subscriptionType)
	if errors.Is(err, sql.ErrNoRows) {
		return service.ErrGroupNotAllowed
	}
	if err != nil {
		return err
	}
	var id int64
	err = scanSingleRow(ctx, client, `SELECT id FROM api_keys WHERE id=$1 AND user_id=$2
        AND group_id IS NOT DISTINCT FROM $3::bigint AND deleted_at IS NULL FOR UPDATE`,
		[]any{key.ID, key.UserID, binding.PreviousGroupID}, &id)
	if errors.Is(err, sql.ErrNoRows) {
		return service.ErrKeyBindingChanged
	}
	if err != nil {
		return err
	}
	if !binding.Confirmed && binding.PreviousGroupID != nil {
		// A deletion that won the key lock after the UI loaded must not turn
		// a regular edit into an unconfirmed recovery.
		err = scanSingleRow(ctx, client, `SELECT id FROM groups WHERE id=$1 AND deleted_at IS NULL AND status='active'`, []any{*binding.PreviousGroupID}, &id)
		if errors.Is(err, sql.ErrNoRows) {
			return service.ErrKeyBindingChanged
		}
		if err != nil {
			return err
		}
	}
	args := []any{key.UserID, *key.GroupID}
	switch {
	case subscriptionType == service.SubscriptionTypeSubscription:
		err = scanSingleRow(ctx, client, `SELECT id FROM user_subscriptions WHERE user_id=$1 AND group_id=$2
            AND deleted_at IS NULL AND status='active' AND expires_at>clock_timestamp() FOR SHARE`, args, &id)
	case restricted || exclusive:
		err = scanSingleRow(ctx, client, `SELECT user_id FROM user_allowed_groups WHERE user_id=$1 AND group_id=$2 FOR SHARE`, args, &id)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return service.ErrGroupNotAllowed
	}
	return err
}
