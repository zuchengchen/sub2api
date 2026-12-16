package repository

import (
	"context"
	"errors"
	"time"

	"entgo.io/ent/dialect"
	dbent "github.com/Wei-Shaw/sub2api/ent"
	"github.com/Wei-Shaw/sub2api/ent/apikey"
	"github.com/Wei-Shaw/sub2api/ent/group"
	"github.com/Wei-Shaw/sub2api/ent/user"
	"github.com/Wei-Shaw/sub2api/ent/userallowedgroup"
	"github.com/Wei-Shaw/sub2api/ent/usersubscription"
	"github.com/Wei-Shaw/sub2api/internal/service"
)

// A normal FK does not reject references to soft-deleted groups. Hold the
// live-group lock until the binding write commits, including in outer signup,
// redemption and administrator transactions.
func withLiveGroup(ctx context.Context, client *dbent.Client, groupID int64, write func(*dbent.Client) error) error {
	return withLiveGroups(ctx, client, []int64{groupID}, write)
}

func withLiveGroups(ctx context.Context, client *dbent.Client, groupIDs []int64, write func(*dbent.Client) error) error {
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
		live, err := client.Group.Query().Where(group.IDIn(groupIDs...), group.DeletedAtIsNil()).Count(ctx)
		if err != nil {
			return err
		}
		if live != len(groupIDs) {
			return service.ErrGroupNotFound
		}
	} else if err := lockLiveGroups(ctx, client, groupIDs); err != nil {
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

// Group rows are already locked. Recheck the key owner, previous binding,
// and access to both groups in the same transaction as the write. Explicit
// recovery can leave a deleted or inaccessible group, but never enter one.
func lockUserKeyBinding(ctx context.Context, client *dbent.Client, key *service.APIKey, binding *service.UserKeyBinding, groupIDs []int64) error {
	rowLocks := client.Driver().Dialect() != dialect.SQLite

	// Match billing's lock order: subscriptions by ID, then user, then key.
	// Reuse this snapshot below. A late subscription must not require taking
	// a new subscription lock after acquiring the user or key.
	eligible := client.UserSubscription.Query().Where(usersubscription.UserIDEQ(key.UserID), usersubscription.GroupIDIn(groupIDs...),
		usersubscription.DeletedAtIsNil(), usersubscription.StatusEQ(service.SubscriptionStatusActive)).
		Order(dbent.Asc(usersubscription.FieldID))
	if rowLocks {
		eligible.ForShare()
	}
	subs, err := eligible.Select(usersubscription.FieldGroupID, usersubscription.FieldExpiresAt).All(ctx)
	if err != nil {
		return err
	}
	users := client.User.Query().Where(user.IDEQ(key.UserID), user.StatusEQ(service.StatusActive), user.DeletedAtIsNil())
	if rowLocks {
		users.ForShare()
	}
	owner, err := users.Select(user.FieldRestrictPublicGroups).Only(ctx)
	if dbent.IsNotFound(err) {
		return service.ErrGroupNotAllowed
	}
	if err != nil {
		return err
	}
	keys := client.APIKey.Query().Where(apikey.IDEQ(key.ID), apikey.UserIDEQ(key.UserID), apikey.DeletedAtIsNil())
	if binding.PreviousGroupID == nil {
		keys.Where(apikey.GroupIDIsNil())
	} else {
		keys.Where(apikey.GroupIDEQ(*binding.PreviousGroupID))
	}
	if rowLocks {
		keys.ForUpdate()
	}
	if _, err := keys.OnlyID(ctx); dbent.IsNotFound(err) {
		return service.ErrKeyBindingChanged
	} else if err != nil {
		return err
	}

	targetExpiry, err := lockKeyGroupAccess(ctx, client, key.UserID, *key.GroupID, owner.RestrictPublicGroups, subs)
	if err != nil {
		return err
	}
	var sourceExpiry *time.Time
	if !binding.Confirmed && binding.PreviousGroupID != nil && *binding.PreviousGroupID != *key.GroupID {
		sourceExpiry, err = lockKeyGroupAccess(ctx, client, key.UserID, *binding.PreviousGroupID, owner.RestrictPublicGroups, subs)
		if errors.Is(err, service.ErrGroupNotAllowed) {
			return service.ErrKeyRebindRequired
		}
		if err != nil {
			return err
		}
	}
	// Either subscription may expire while waiting for the other lock.
	if sourceExpiry != nil || targetExpiry != nil {
		now := time.Now()
		if client.Driver().Dialect() == dialect.Postgres {
			if err := scanSingleRow(ctx, client, "SELECT clock_timestamp()", nil, &now); err != nil {
				return err
			}
		}
		if targetExpiry != nil && !targetExpiry.After(now) {
			return service.ErrGroupNotAllowed
		}
		if sourceExpiry != nil && !sourceExpiry.After(now) {
			return service.ErrKeyRebindRequired
		}
	}
	return nil
}

func lockKeyGroupAccess(ctx context.Context, client *dbent.Client, userID, groupID int64, restricted bool, subs []*dbent.UserSubscription) (*time.Time, error) {
	g, err := client.Group.Query().Where(group.IDEQ(groupID), group.StatusEQ(service.StatusActive), group.DeletedAtIsNil()).
		Select(group.FieldIsExclusive, group.FieldSubscriptionType).Only(ctx)
	if dbent.IsNotFound(err) {
		return nil, service.ErrGroupNotAllowed
	}
	if err != nil {
		return nil, err
	}
	if g.SubscriptionType == service.SubscriptionTypeSubscription {
		for _, sub := range subs {
			if sub.GroupID == groupID {
				return &sub.ExpiresAt, nil
			}
		}
		return nil, service.ErrGroupNotAllowed
	}
	if restricted || g.IsExclusive {
		allowed := client.UserAllowedGroup.Query().Where(userallowedgroup.UserIDEQ(userID), userallowedgroup.GroupIDEQ(groupID))
		if client.Driver().Dialect() != dialect.SQLite {
			allowed.ForShare()
		}
		if _, err := allowed.Only(ctx); dbent.IsNotFound(err) {
			return nil, service.ErrGroupNotAllowed
		} else if err != nil {
			return nil, err
		}
	}
	return nil, nil
}
