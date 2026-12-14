package repository

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sync/atomic"

	dbent "github.com/Wei-Shaw/sub2api/ent"
	"github.com/Wei-Shaw/sub2api/internal/service"
)

// The repository and the two prepared statements have the lifetime of the DB.
// Cache plans only. Each request still reads the latest committed row, including
// credential changes between slot acquisition and forwarding.
type openAIAccountReads struct {
	db                    *sql.DB
	scheduling, inference atomic.Pointer[sql.Stmt]
}

func (r *accountRepository) committedOpenAIReads(ctx context.Context) *openAIAccountReads {
	db, ok := r.sql.(*sql.DB)
	if !ok || r.openAIReads == nil || db != r.openAIReads.db || dbent.TxFromContext(ctx) != nil {
		return nil
	}
	return r.openAIReads
}

// HasCommittedOpenAISchedulingRead reports whether the scheduling read
// supplies the complete committed account. The transaction and non-Postgres
// paths preserve their original snapshot hydration semantics.
func (r *accountRepository) HasCommittedOpenAISchedulingRead(ctx context.Context) bool {
	return r.committedOpenAIReads(ctx) != nil
}

func (reader *openAIAccountReads) scan(ctx context.Context, slot *atomic.Pointer[sql.Stmt], query string, id int64, dest ...any) error {
	stmt := slot.Load()
	if stmt == nil {
		// A failed or canceled first preparation must not poison later reads.
		prepared, err := reader.db.PrepareContext(ctx, query)
		if err != nil {
			return err
		}
		if !slot.CompareAndSwap(nil, prepared) {
			_ = prepared.Close()
		}
		stmt = slot.Load()
	}
	return stmt.QueryRowContext(ctx, id).Scan(dest...)
}

// GetOpenAIAccountForScheduling reads a single committed snapshot of the
// candidate and its routing dependencies. In particular, a change to group
// membership need not advance the account's updated_at. Keep the full account
// and bindings even when a linked proxy or group has been soft-deleted.
func (r *accountRepository) GetOpenAIAccountForScheduling(ctx context.Context, id int64) (*service.Account, error) {
	reader := r.committedOpenAIReads(ctx)
	if reader == nil {
		return r.GetByID(ctx, id)
	}
	const query = `
 SELECT row_to_json(a), row_to_json(p), fallback.name,
        (SELECT COALESCE(json_agg(json_build_object('link', ag, 'group', g)
                                 ORDER BY ag.priority), '[]'::json)
           FROM account_groups ag
           LEFT JOIN groups g ON g.id = ag.group_id AND g.deleted_at IS NULL
          WHERE ag.account_id = a.id)
 FROM accounts a
 LEFT JOIN proxies p ON p.id = a.proxy_id AND p.deleted_at IS NULL
 LEFT JOIN proxies fallback ON fallback.id = a.proxy_fallback_origin_id AND fallback.deleted_at IS NULL
 WHERE a.id = $1 AND a.deleted_at IS NULL`
	var accountJSON, proxyJSON, linksJSON []byte
	var fallback *string
	err := reader.scan(ctx, &reader.scheduling, query, id, &accountJSON, &proxyJSON, &fallback, &linksJSON)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, service.ErrAccountNotFound
	}
	if err != nil {
		return nil, err
	}
	var row dbent.Account
	if err := json.Unmarshal(accountJSON, &row); err != nil {
		return nil, fmt.Errorf("decode scheduled account: %w", err)
	}
	a := accountEntityToService(&row)
	a.ProxyFallbackOriginName = fallback
	if len(proxyJSON) > 0 {
		var proxy dbent.Proxy
		if err := json.Unmarshal(proxyJSON, &proxy); err != nil {
			return nil, fmt.Errorf("decode scheduled proxy: %w", err)
		}
		a.Proxy = proxyEntityToService(&proxy)
	}
	var links []struct {
		Link  dbent.AccountGroup `json:"link"`
		Group *dbent.Group       `json:"group"`
	}
	if err := json.Unmarshal(linksJSON, &links); err != nil {
		return nil, fmt.Errorf("decode scheduling group bindings: %w", err)
	}
	for _, link := range links {
		ag := link.Link
		var group *service.Group
		if link.Group != nil {
			group = groupEntityToService(link.Group)
			a.Groups = append(a.Groups, group)
		}
		a.GroupIDs = append(a.GroupIDs, ag.GroupID)
		a.AccountGroups = append(a.AccountGroups, service.AccountGroup{AccountID: ag.AccountID, GroupID: ag.GroupID, Priority: ag.Priority, CreatedAt: ag.CreatedAt, Group: group})
	}
	return a, nil
}
