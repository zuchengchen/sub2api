package repository

import (
	"context"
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
