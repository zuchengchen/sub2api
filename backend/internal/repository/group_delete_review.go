package repository

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"

	"github.com/Wei-Shaw/sub2api/internal/service"
)

func (r *groupRepository) GroupDeleteImpact(ctx context.Context, id int64) (*service.GroupDeleteImpact, error) {
	deletion, err := groupDeleteSnapshot(ctx, clientFromContext(ctx, r.client), id, false)
	if err != nil {
		return nil, err
	}
	return &deletion.Impact, nil
}

// The preview reads a single statement snapshot, without fetching key secrets.
// On commit the caller already holds the group FOR UPDATE. Writers adding
// members take lockLiveGroups first. Lock existing rows too, including expired
// subscriptions which could be renewed, to serialize moves out and revocations.
func groupDeleteSnapshot(ctx context.Context, exec sqlExecutor, id int64, lock bool) (*service.GroupDeletion, error) {
	keyColumn, lockClause := "''::text", ""
	if lock {
		keyColumn, lockClause = "key", " FOR UPDATE"
	}
	query := `WITH bound_keys AS (
        SELECT id, user_id, ` + keyColumn + ` AS cache_key FROM api_keys
        WHERE group_id=$1 AND deleted_at IS NULL ORDER BY id` + lockClause + `
    ), subscriptions AS (
        SELECT id,user_id,status,expires_at FROM user_subscriptions
        WHERE group_id=$1 AND deleted_at IS NULL ORDER BY id` + lockClause + `
    )
    SELECT 0 AS kind,id,0 AS user_id,name AS label,0::bigint AS expiry
        FROM groups WHERE id=$1 AND deleted_at IS NULL
    UNION ALL SELECT 1,id,user_id,cache_key,0 FROM bound_keys
    UNION ALL SELECT 2,id,user_id,'',(EXTRACT(EPOCH FROM expires_at)*1000000)::bigint FROM subscriptions
        WHERE status='active' AND expires_at>statement_timestamp()
    ORDER BY kind,id`
	rows, err := exec.QueryContext(ctx, query, id)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	result := &service.GroupDeletion{}
	impact := &result.Impact
	digest := sha256.New()
	users := make(map[int64]struct{})
	for rows.Next() {
		var kind int
		var memberID, userID, expiry int64
		var label string
		if err := rows.Scan(&kind, &memberID, &userID, &label, &expiry); err != nil {
			return nil, err
		}
		switch kind {
		case 0:
			impact.GroupID = memberID
			impact.GroupName = label
			fmt.Fprintf(digest, "group:%d:%q\n", memberID, label)
			continue
		case 1:
			impact.KeyCount++
			if lock {
				result.Keys = append(result.Keys, label)
			}
		case 2:
			impact.ActiveSubscriptionCount++
		}
		users[userID] = struct{}{}
		fmt.Fprintf(digest, "%d:%d:%d:%d\n", kind, memberID, userID, expiry)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if impact.GroupID == 0 {
		return nil, service.ErrGroupNotFound
	}
	impact.UserCount = len(users)
	impact.ImpactToken = hex.EncodeToString(digest.Sum(nil))
	return result, nil
}
