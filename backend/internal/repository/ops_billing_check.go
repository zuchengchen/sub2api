package repository

import (
	"context"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/lib/pq"
)

// A single bounded read using the existing exact request/key indexes.
// No time-window matches or hashing every row in a user's ledger.
func (r *opsRepository) LookupBillingEvidence(ctx context.Context, key int64, ids []string) (map[string]service.OpsBillingCheck, error) {
	rows, err := r.db.QueryContext(ctx, `
 SELECT r.id,u.n,coalesce(u.account_id,0),coalesce(u.cost,''),
    (SELECT count(*) FROM usage_billing_dedup WHERE api_key_id=$1 AND request_id=r.id)
    +(SELECT count(*) FROM usage_billing_dedup_archive WHERE api_key_id=$1 AND request_id=r.id),
    coalesce(o.status,'')
 FROM unnest($2::text[]) r(id)
 CROSS JOIN LATERAL (
   SELECT count(*) AS n,min(account_id) AS account_id,min(actual_cost)::text AS cost
   FROM usage_logs WHERE api_key_id=$1 AND request_id=r.id
 ) u
 LEFT JOIN billing_attempt_outbox o
   ON o.api_key_id=$1 AND o.attempt_id=regexp_replace(r.id,'^attempt:','') AND o.command->>'request_id'=r.id`, key, pq.Array(ids))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make(map[string]service.OpsBillingCheck, len(ids))
	for rows.Next() {
		var id string
		var v service.OpsBillingCheck
		if err := rows.Scan(&id, &v.UsageRows, &v.AccountID, &v.Cost, &v.DedupRows, &v.Outbox); err != nil {
			return nil, err
		}
		result[id] = v
	}
	return result, rows.Err()
}

// FindUsageByDigest bounds the candidate set with the per-key creation index.
// Time is never a join key. No raw WS response IDs need to enter an error log.
// Older turns, busy keys or delayed commits can miss this best-effort lookup,
// in which case the UI retains the original unresolved diagnosis.
func (r *opsRepository) FindUsageByDigest(ctx context.Context, key int64, at time.Time, digests []string) ([]string, error) {
	rows, err := r.db.QueryContext(ctx, `
        WITH recent AS MATERIALIZED (
            SELECT request_id FROM usage_logs
            WHERE api_key_id=$1 AND created_at BETWEEN $2 AND $3
            ORDER BY created_at DESC,id DESC LIMIT 4096
        )
        SELECT request_id FROM recent
        WHERE encode(sha256(convert_to(request_id,'UTF8')),'hex')=ANY($4::text[])`,
		key, at.Add(-24*time.Hour), at.Add(30*time.Minute), pq.Array(digests))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}
