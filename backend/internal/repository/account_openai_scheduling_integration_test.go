//go:build integration

package repository

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	dbent "github.com/Wei-Shaw/sub2api/ent"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/lib/pq"
	"github.com/stretchr/testify/require"
)

// Preserve pq's Driver identity. Count reads on the same dedicated pool for
// both Ent and raw SQL, so a fallback to the old four reads fails the test.
type schedulingReadConnector struct {
	driver.Connector
	reads, prepares atomic.Int64
}

func (c *schedulingReadConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.Connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return &schedulingReadConn{Conn: conn, reads: &c.reads, prepares: &c.prepares}, nil
}

type schedulingReadConn struct {
	driver.Conn
	reads, prepares *atomic.Int64
}

func (c *schedulingReadConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	c.prepares.Add(1)
	stmt, err := c.Conn.(driver.ConnPrepareContext).PrepareContext(ctx, query)
	if err != nil {
		return nil, err
	}
	return &schedulingReadStmt{Stmt: stmt, reads: c.reads}, nil
}

type schedulingReadStmt struct {
	driver.Stmt
	reads *atomic.Int64
}

func (s *schedulingReadStmt) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	s.reads.Add(1)
	return s.Stmt.(driver.StmtQueryContext).QueryContext(ctx, args)
}

func (c *schedulingReadConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	c.reads.Add(1)
	return c.Conn.(driver.QueryerContext).QueryContext(ctx, query, args)
}

func TestGetOpenAIAccountForSchedulingPostgres(t *testing.T) {
	ctx := context.Background()
	base, err := pq.NewConnector(integrationDSN)
	require.NoError(t, err)
	counter := &schedulingReadConnector{Connector: base}
	db := sql.OpenDB(counter)
	db.SetMaxOpenConns(1)
	client := dbent.NewClient(dbent.Driver(entsql.OpenDB(dialect.Postgres, db)))
	t.Cleanup(func() { require.NoError(t, client.Close()) })
	require.True(t, isPostgresDriver(db))
	repo := newAccountRepositoryWithSQL(client, db, nil)
	writer := testEntClient(t)
	seed := fmt.Sprintf("schedule-read-%d", time.Now().UnixNano())
	cleanup := func(query string, id int64) {
		t.Cleanup(func() {
			_, err := integrationDB.ExecContext(ctx, query, id)
			require.NoError(t, err)
		})
	}
	fallback := mustCreateProxy(t, writer, &service.Proxy{Name: seed + "-original", Port: 5010})
	cleanup("DELETE FROM proxies WHERE id=$1", fallback.ID)
	proxy := mustCreateProxy(t, writer, &service.Proxy{Name: seed + "-active", Port: 5011, Username: "synthetic", Password: "test-only"})
	cleanup("DELETE FROM proxies WHERE id=$1", proxy.ID)
	group := mustCreateGroup(t, writer, &service.Group{Name: seed + "-default", Platform: service.PlatformOpenAI, RateMultiplier: 1.25, RequirePrivacySet: true})
	cleanup("DELETE FROM groups WHERE id=$1", group.ID)
	priorityGroup := mustCreateGroup(t, writer, &service.Group{Name: seed + "-priority", Platform: service.PlatformOpenAI, RateMultiplier: 1.5, ForceOpenAIUltrafast: true})
	cleanup("DELETE FROM groups WHERE id=$1", priorityGroup.ID)
	now := time.Now().UTC().Truncate(time.Microsecond)
	later := now.Add(4 * time.Hour)
	account := mustCreateAccount(t, writer, &service.Account{
		Name: seed, Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth, Priority: 7, Concurrency: 3,
		Credentials: map[string]any{"access_token": "synthetic-first", "model_mapping": map[string]any{"alias": "gpt-5.4"}},
		Extra:       map[string]any{"codex_5h_used_percent": 95, "synthetic": []any{true, "unchanged", 42}},
		LastUsedAt:  &now, RateLimitedAt: &now, RateLimitResetAt: &later, OverloadUntil: &later,
		SessionWindowStart: &now, SessionWindowEnd: &later, SessionWindowStatus: "limited",
	})
	cleanup("DELETE FROM accounts WHERE id=$1", account.ID)
	cleanup("DELETE FROM account_groups WHERE account_id=$1", account.ID)

	check := func() *service.Account {
		t.Helper()
		want, err := repo.GetByID(ctx, account.ID)
		require.NoError(t, err)
		before := counter.reads.Load()
		got, err := repo.GetOpenAIAccountForScheduling(ctx, account.ID)
		require.NoError(t, err)
		require.Equal(t, int64(1), counter.reads.Load()-before)
		require.Equal(t, want, got)
		return got
	}
	require.True(t, repo.HasCommittedOpenAISchedulingRead(ctx))
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	_, err = repo.GetOpenAIAccountForScheduling(canceled, account.ID)
	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, repo.openAIReads.scheduling.Load())
	initial := check()
	require.EqualValues(t, 1, counter.prepares.Load())
	checkInference := func(want *service.Account) {
		t.Helper()
		before := counter.reads.Load()
		current, err := repo.GetOpenAICachedInferenceAccount(ctx, account.ID)
		require.NoError(t, err)
		require.EqualValues(t, 1, counter.reads.Load()-before)
		require.Equal(t, want.ID, current.ID)
		require.Equal(t, want.Credentials, current.Credentials)
		require.Equal(t, want.ProxyID, current.ProxyID)
		require.Equal(t, want.Schedulable, current.Schedulable)
		require.Equal(t, want.Status, current.Status)
	}
	checkInference(initial)
	require.EqualValues(t, 2, counter.prepares.Load())
	require.Nil(t, initial.Proxy)
	require.Nil(t, initial.ProxyFallbackOriginName)
	require.Nil(t, initial.GroupIDs)
	require.Nil(t, initial.Groups)
	require.Nil(t, initial.AccountGroups)

	require.NoError(t, writer.Proxy.UpdateOneID(proxy.ID).SetExpiresAt(later).SetExpiryWarnDays(3).
		SetFallbackMode(service.FallbackModeProxy).SetBackupProxyID(fallback.ID).Exec(ctx))
	require.NoError(t, writer.Account.UpdateOneID(account.ID).SetNotes("synthetic note").SetProxyID(proxy.ID).
		SetProxyFallbackOriginID(fallback.ID).SetRateMultiplier(0.75).SetLoadFactor(4).
		SetExpiresAt(later).SetAutoPauseOnExpired(true).SetTempUnschedulableUntil(later).
		SetTempUnschedulableReason("synthetic cooldown").Exec(ctx))
	require.NoError(t, writer.Group.UpdateOneID(group.ID).SetRequireOauthOnly(true).
		SetModelRoutingEnabled(true).SetModelRouting(map[string][]int64{"gpt-5.4": {account.ID}}).Exec(ctx))
	mustBindAccountToGroup(t, writer, account.ID, group.ID, 50)
	mustBindAccountToGroup(t, writer, account.ID, priorityGroup.ID, 2)
	full := check()
	require.NotNil(t, full.Proxy)
	require.Equal(t, proxy.ID, full.Proxy.ID)
	require.Equal(t, &fallback.Name, full.ProxyFallbackOriginName)
	require.Equal(t, []int64{priorityGroup.ID, group.ID}, full.GroupIDs)
	require.Len(t, full.Groups, 2)
	require.Len(t, full.AccountGroups, 2)
	require.Same(t, full.Groups[0], full.AccountGroups[0].Group)
	require.Same(t, full.Groups[1], full.AccountGroups[1].Group)
	require.True(t, full.Groups[1].RequirePrivacySet)

	// Membership can change independently of the account's update timestamp.
	_, err = integrationDB.ExecContext(ctx, "DELETE FROM account_groups WHERE account_id=$1 AND group_id=$2", account.ID, priorityGroup.ID)
	require.NoError(t, err)
	rebound := check()
	require.Equal(t, []int64{group.ID}, rebound.GroupIDs)
	require.True(t, full.UpdatedAt.Equal(rebound.UpdatedAt))
	mustBindAccountToGroup(t, writer, account.ID, priorityGroup.ID, 1)
	require.NoError(t, writer.Account.UpdateOneID(account.ID).SetSchedulable(false).
		SetCredentials(map[string]any{"access_token": "synthetic-rotated"}).
		SetExtra(map[string]any{"codex_5h_used_percent": 99.75}).Exec(ctx))
	rotated := check()
	checkInference(rotated)
	require.EqualValues(t, 2, counter.prepares.Load(), "both statements reused, credentials re-read")
	require.False(t, rotated.Schedulable)
	require.Equal(t, "synthetic-rotated", rotated.GetOpenAIAccessToken())

	// A transaction in context must observe its own uncommitted updates.
	tx := testEntTx(t)
	txCtx := dbent.NewTxContext(ctx, tx)
	require.False(t, repo.HasCommittedOpenAISchedulingRead(txCtx))
	require.NoError(t, tx.Client().Account.UpdateOneID(account.ID).SetSchedulable(true).
		SetCredentials(map[string]any{"access_token": "synthetic-transaction"}).Exec(txCtx))
	_, err = tx.ExecContext(txCtx, "DELETE FROM account_groups WHERE account_id=$1", account.ID)
	require.NoError(t, err)
	before := counter.reads.Load()
	pending, err := repo.GetOpenAIAccountForScheduling(txCtx, account.ID)
	require.NoError(t, err)
	require.Equal(t, before, counter.reads.Load(), "transaction read escaped to the committed pool")
	owner, err := repo.GetOpenAICachedInferenceAccount(txCtx, account.ID)
	require.NoError(t, err)
	require.Equal(t, pending.Credentials, owner.Credentials)
	require.True(t, pending.Schedulable)
	require.Equal(t, "synthetic-transaction", pending.GetOpenAIAccessToken())
	require.Empty(t, pending.GroupIDs)
	require.Equal(t, rotated, check())
	require.NoError(t, tx.Rollback())
	require.Equal(t, rotated, check())

	require.NoError(t, writer.Group.UpdateOneID(priorityGroup.ID).SetDeletedAt(now).Exec(ctx))
	require.NoError(t, writer.Proxy.UpdateOneID(proxy.ID).SetDeletedAt(now).Exec(ctx))
	require.NoError(t, writer.Proxy.UpdateOneID(fallback.ID).SetDeletedAt(now).Exec(ctx))
	hidden := check()
	require.Nil(t, hidden.Proxy)
	require.Nil(t, hidden.ProxyFallbackOriginName)
	require.Equal(t, []int64{priorityGroup.ID, group.ID}, hidden.GroupIDs)
	require.Len(t, hidden.AccountGroups, 2)
	require.Nil(t, hidden.AccountGroups[0].Group)
	require.Len(t, hidden.Groups, 1)
	require.Same(t, hidden.Groups[0], hidden.AccountGroups[1].Group)

	require.NoError(t, writer.Account.UpdateOneID(account.ID).SetDeletedAt(now).Exec(ctx))
	_, err = repo.GetOpenAICachedInferenceAccount(ctx, account.ID)
	require.ErrorIs(t, err, service.ErrAccountNotFound)
	for _, id := range []int64{account.ID, -1} {
		before := counter.reads.Load()
		got, err := repo.GetOpenAIAccountForScheduling(ctx, id)
		require.ErrorIs(t, err, service.ErrAccountNotFound)
		require.Nil(t, got)
		require.Equal(t, int64(1), counter.reads.Load()-before)
	}
}
