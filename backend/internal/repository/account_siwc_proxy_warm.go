package repository

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"

	"github.com/Wei-Shaw/sub2api/internal/service"
)

var _ service.OpenAISIWCProxyWarmAccountRepository = (*accountRepository)(nil)

// Load only the routing flags needed by the proxy warm loop.
const siwcProxyWarmAccountsSQL = `
SELECT id, platform, type, status, schedulable, concurrency, parent_account_id,
       jsonb_build_object(
           'auth_mode', credentials->'auth_mode',
           'openai_auth_mode', credentials->'openai_auth_mode'
       ),
       jsonb_build_object(
           'openai_siwc', extra->'openai_siwc',
           'oauth_initial_proxy_required', extra->'oauth_initial_proxy_required'
       ) || CASE WHEN extra ? 'openai_proxy_mode'
                 THEN jsonb_build_object('openai_proxy_mode', extra->'openai_proxy_mode', 'openai_proxy_ids', extra->'openai_proxy_ids')
                 ELSE '{}'::jsonb END
FROM accounts
WHERE deleted_at IS NULL AND platform = $1 AND status = $2 AND type = $3
  AND extra->'openai_siwc' = 'true'::jsonb
ORDER BY priority, id`

func (r *accountRepository) ListOpenAISIWCProxyWarmAccounts(ctx context.Context) ([]service.Account, error) {
	rows, err := r.sql.QueryContext(ctx, siwcProxyWarmAccountsSQL, service.PlatformOpenAI, service.StatusActive, service.AccountTypeOAuth)
	if err != nil {
		return nil, fmt.Errorf("list SIWC proxy warm account hints: %w", err)
	}
	defer func() { _ = rows.Close() }()

	accounts := make([]service.Account, 0)
	for rows.Next() {
		var account service.Account
		var parent sql.NullInt64
		var credentials, extra []byte
		if err := rows.Scan(&account.ID, &account.Platform, &account.Type, &account.Status,
			&account.Schedulable, &account.Concurrency, &parent, &credentials, &extra); err != nil {
			return nil, fmt.Errorf("scan SIWC proxy warm account hints: %w", err)
		}
		if parent.Valid {
			account.ParentAccountID = &parent.Int64
		}
		if err := json.Unmarshal(credentials, &account.Credentials); err != nil {
			return nil, fmt.Errorf("decode SIWC proxy warm eligibility: %w", err)
		}
		if err := json.Unmarshal(extra, &account.Extra); err != nil {
			return nil, fmt.Errorf("decode SIWC proxy warm flags: %w", err)
		}
		accounts = append(accounts, account)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read SIWC proxy warm account hints: %w", err)
	}
	return accounts, nil
}
