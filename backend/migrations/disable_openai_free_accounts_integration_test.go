//go:build integration

package migrations

import (
	"context"
	"database/sql"
	"testing"
	"time"

	_ "github.com/lib/pq"
	"github.com/stretchr/testify/require"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
)

func TestMigration276DisablesFreeOpenAIAccounts(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	container, err := tcpostgres.Run(ctx, "postgres:18.1-alpine3.23",
		tcpostgres.WithDatabase("sub2api_test"),
		tcpostgres.WithUsername("postgres"),
		tcpostgres.WithPassword("postgres"),
		tcpostgres.BasicWaitStrategies(),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = container.Terminate(context.Background()) })
	dsn, err := container.ConnectionString(ctx, "sslmode=disable", "TimeZone=UTC")
	require.NoError(t, err)
	db, err := sql.Open("postgres", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	apply := func(name string) {
		t.Helper()
		body, err := FS.ReadFile(name)
		require.NoError(t, err)
		tx, err := db.BeginTx(ctx, nil)
		require.NoError(t, err)
		defer func() { _ = tx.Rollback() }()
		_, err = tx.ExecContext(ctx, string(body))
		require.NoError(t, err, name)
		require.NoError(t, tx.Commit(), name)
	}
	for _, name := range []string{
		"001_init.sql", "005_schema_parity.sql", "020_add_temp_unschedulable.sql",
		"030_add_account_expires_at.sql", "036_scheduler_outbox.sql",
		"037_add_account_rate_multiplier.sql", "067_add_account_load_factor.sql",
		"249_scheduler_dirty_work.sql",
	} {
		apply(name)
	}

	exec := func(query string) {
		t.Helper()
		_, err := db.ExecContext(ctx, query)
		require.NoError(t, err)
	}
	exec(`
		INSERT INTO accounts (id, name, platform, type, status, schedulable, credentials, extra, error_message, deleted_at)
		VALUES
		(1, 'free oauth', 'openai', 'oauth', 'active', true, '{"plan_type":"free"}', '{}', NULL, NULL),
		(2, 'free setup token', 'openai', 'setup-token', 'error', false,
		 '{"plan_type":" \tFr-E_e ","credential_field":"sample"}', '{"quota_used":9}', 'previous error', NULL),
		(3, 'inactive free', 'openai', 'oauth', 'inactive', true, '{"plan_type":"free"}', '{}', NULL, NULL),
		(4, 'already disabled free', 'openai', 'oauth', 'inactive', false, '{"plan_type":"free"}', '{}', NULL, NULL),
		(5, 'paid oauth', 'openai', 'oauth', 'active', true, '{"plan_type":"plus"}', '{}', NULL, NULL),
		(6, 'free workspace', 'openai', 'oauth', 'active', true, '{"plan_type":"free_workspace"}', '{}', NULL, NULL),
		(7, 'openai API key', 'openai', 'apikey', 'active', true, '{"plan_type":"free"}', '{}', NULL, NULL),
		(8, 'other platform', 'grok', 'oauth', 'active', true, '{"plan_type":"free"}', '{}', NULL, NULL),
		(9, 'deleted oauth', 'openai', 'oauth', 'active', true, '{"plan_type":"free"}', '{}', NULL, '2026-01-02'),
		(10, 'non-string plan', 'openai', 'oauth', 'active', true, '{"plan_type":["free"]}', '{}', NULL, NULL),
		(11, 'missing plan', 'openai', 'oauth', 'active', true, '{}', '{}', NULL, NULL),
		(12, 'null plan', 'openai', 'oauth', 'active', true, '{"plan_type":null}', '{}', NULL, NULL),
		(13, 'boolean plan', 'openai', 'oauth', 'active', true, '{"plan_type":true}', '{}', NULL, NULL)
	`)
	exec(`UPDATE accounts SET updated_at = '2026-01-02' WHERE id = 4`)
	exec(`DELETE FROM scheduler_dirty_account_sources`)

	const migration = "276_disable_openai_free_accounts.sql"
	apply(migration)

	checkState := func(id int64, expectedStatus string, expectedSchedulable bool) {
		t.Helper()
		var status string
		var schedulable bool
		require.NoError(t, db.QueryRowContext(ctx, `SELECT status, schedulable FROM accounts WHERE id = $1`, id).Scan(&status, &schedulable))
		require.Equal(t, expectedStatus, status, "account %d", id)
		require.Equal(t, expectedSchedulable, schedulable, "account %d", id)
	}
	for _, id := range []int64{1, 2, 3, 4} {
		checkState(id, "inactive", false)
	}
	for _, id := range []int64{5, 6, 7, 8, 9, 10, 11, 12, 13} {
		checkState(id, "active", true)
	}
	var credentials, extra, errorMessage string
	require.NoError(t, db.QueryRowContext(ctx, `
		SELECT credentials, extra, error_message FROM accounts WHERE id = 2
	`).Scan(&credentials, &extra, &errorMessage))
	require.JSONEq(t, `{"plan_type":" \tFr-E_e ","credential_field":"sample"}`, credentials)
	require.JSONEq(t, `{"quota_used":9}`, extra)
	require.Equal(t, "previous error", errorMessage)
	var unchangedTimestamp bool
	require.NoError(t, db.QueryRowContext(ctx, `
		SELECT updated_at = '2026-01-02'::timestamptz FROM accounts WHERE id = 4
	`).Scan(&unchangedTimestamp))
	require.True(t, unchangedTimestamp)

	apply(migration)
	var outboxAccounts, dirtyAccounts string
	require.NoError(t, db.QueryRowContext(ctx, `
		SELECT jsonb_agg(account_id ORDER BY account_id) FROM scheduler_outbox WHERE event_type = 'account_changed'
	`).Scan(&outboxAccounts))
	require.JSONEq(t, `[1,2,3]`, outboxAccounts)
	require.NoError(t, db.QueryRowContext(ctx, `
		SELECT jsonb_object_agg(account_id, jsonb_build_array(generation, bucket_dirty)) FROM scheduler_dirty_account_sources
	`).Scan(&dirtyAccounts))
	require.JSONEq(t, `{"1":[1,true],"2":[1,true],"3":[1,true]}`, dirtyAccounts)

	exec(`INSERT INTO accounts (id, name, platform, type, credentials) VALUES (14, 'new Free import', 'openai', 'oauth', '{"plan_type":"FREE"}')`)
	checkState(14, "inactive", false)
	exec(`UPDATE accounts SET credentials = '{"plan_type":"free"}' WHERE id = 5`)
	checkState(5, "inactive", false)
	exec(`UPDATE accounts SET status = 'active' WHERE id = 5`)
	exec(`UPDATE accounts SET schedulable = true WHERE id = 5`)
	checkState(5, "inactive", false)
	var generation int64
	require.NoError(t, db.QueryRowContext(ctx, `
		SELECT generation FROM scheduler_dirty_account_sources WHERE account_id = 5 AND bucket_dirty
	`).Scan(&generation))
	require.EqualValues(t, 1, generation, "repeated attempts to enable a Free account leave its scheduling state unchanged")

	exec(`UPDATE accounts SET credentials = '{"plan_type":"plus"}' WHERE id = 5`)
	checkState(5, "inactive", false)
	exec(`UPDATE accounts SET status = 'active', schedulable = true WHERE id = 5`)
	checkState(5, "active", true)
	exec(`UPDATE accounts SET credentials = '{"plan_type":"plus"}', status = 'active', schedulable = true WHERE id = 1`)
	checkState(1, "inactive", false)
	var planType string
	require.NoError(t, db.QueryRowContext(ctx, `SELECT credentials ->> 'plan_type' FROM accounts WHERE id = 1`).Scan(&planType))
	require.Equal(t, "plus", planType, "the stale status must not discard the new plan")
	exec(`UPDATE accounts SET status = 'active', schedulable = true WHERE id = 1`)
	checkState(1, "active", true)

	exec(`UPDATE accounts SET type = 'oauth' WHERE id = 7`)
	checkState(7, "inactive", false)
	exec(`UPDATE accounts SET platform = 'openai' WHERE id = 8`)
	checkState(8, "inactive", false)
	exec(`UPDATE accounts SET deleted_at = NULL WHERE id = 9`)
	checkState(9, "inactive", false)
}
