package repository

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/lib/pq"
)

func (r *contentModerationRepository) DisableAPIKeyForCyberPolicy(ctx context.Context, userID, apiKeyID int64, until time.Time) (string, bool, error) {
	var credential string
	err := r.db.QueryRowContext(ctx, `
UPDATE api_keys
SET status = 'disabled', cyber_policy_unban_at = $3, updated_at = NOW()
WHERE id = $1 AND user_id = $2 AND status = 'active' AND deleted_at IS NULL
RETURNING key`, apiKeyID, userID, until).Scan(&credential)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("disable cyber policy API key: %w", err)
	}
	return credential, true, nil
}

func (r *usagePolicyRepository) UnbanDueCyberPolicyAPIKeys(ctx context.Context, limit int) ([]string, error) {
	if r == nil || r.db == nil {
		return nil, errors.New("usage policy repository is unavailable")
	}
	if limit <= 0 {
		limit = 100
	}
	var credentials []string
	err := r.db.QueryRowContext(ctx, `
WITH due AS (
    SELECT id
    FROM api_keys
    WHERE deleted_at IS NULL AND cyber_policy_unban_at <= NOW()
    ORDER BY cyber_policy_unban_at, id
    LIMIT $1
    FOR UPDATE SKIP LOCKED
), restored AS (
    UPDATE api_keys AS k
    SET status = CASE WHEN k.status = 'disabled' THEN `+restoredAPIKeyStatusSQL+` ELSE k.status END,
        cyber_policy_unban_at = NULL,
        updated_at = NOW()
    FROM due
    WHERE k.id = due.id
    RETURNING k.key
)
SELECT ARRAY(SELECT key FROM restored)`, limit).Scan(pq.Array(&credentials))
	if err != nil {
		return nil, fmt.Errorf("unban due cyber policy API keys: %w", err)
	}
	return credentials, nil
}
