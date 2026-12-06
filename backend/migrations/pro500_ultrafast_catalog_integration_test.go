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

func TestMigration275BackfillsPro500UltrafastCatalog(t *testing.T) {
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

	apply := func(name string) int64 {
		t.Helper()
		body, err := FS.ReadFile(name)
		require.NoError(t, err)
		tx, err := db.BeginTx(ctx, nil)
		require.NoError(t, err)
		defer func() { _ = tx.Rollback() }()
		result, err := tx.ExecContext(ctx, string(body))
		require.NoError(t, err, name)
		count, err := result.RowsAffected()
		require.NoError(t, err)
		require.NoError(t, tx.Commit(), name)
		return count
	}
	for _, name := range []string{
		"001_init.sql", "005_schema_parity.sql", "020_add_temp_unschedulable.sql",
		"030_add_account_expires_at.sql", "036_scheduler_outbox.sql",
		"037_add_account_rate_multiplier.sql", "067_add_account_load_factor.sql",
		"249_scheduler_dirty_work.sql",
	} {
		apply(name)
	}

	const explicitCatalog = `{"upstream_model_metadata":{"source":"upstream","models":{
		"gpt-6.2-astra":{"id":"gpt-6.2-astra","codex_tool_capabilities":{"service_tiers":[{"id":"ultrafast"}]}},
		"gpt-6.2-sol":{"id":"gpt-6.2-sol","codex_tool_capabilities":{"service_tiers":[{"id":"ultrafast"}]}}
	}}}`
	_, err = db.ExecContext(ctx, `
		INSERT INTO accounts (id, name, platform, type, status, schedulable, credentials, extra, deleted_at)
		VALUES
		(1, 'partial catalog', 'openai', 'oauth', 'active', true, '{"plan_type":" PRO _ MAX "}',
		 '{"quota_used":5,"upstream_model_metadata":{"source":"upstream","synced_at":"2026-01-02T00:00:00Z","provider_flag":true,"models":{
		   "gpt-6.2-astra":{"id":"gpt-6.2-astra","context_window":100000,"codex_tool_capabilities":{"supports_search_tool":true,"service_tiers":[{"id":"priority","provider_field":4}]}},
		   "gpt-6.2-sol":{"id":"gpt-6.2-sol","codex_tool_capabilities":{"service_tiers":[{"id":"ultrafast","description":"upstream grant"}]}},
		   "other-model":{"id":"other-model","codex_tool_capabilities":{"service_tiers":[{"id":"flex"}]}}
		 }}}', NULL),
		(2, 'missing catalog', 'openai', 'setup-token', 'error', false, '{"plan_type":"Pro 500"}', '{"quota_used":9}', NULL),
		(3, 'explicit empty tiers', 'openai', 'oauth', 'disabled', false, '{"plan_type":"pro500"}',
		 '{"upstream_model_metadata":{"source":"upstream","models":{
		   "gpt-6.2-astra":{"id":"gpt-6.2-astra","reasoning":true,"codex_tool_capabilities":{"service_tiers":null}},
		   "gpt-6.2-sol":{"id":"gpt-6.2-sol","codex_tool_capabilities":{"service_tiers":[]}}
		 }}}', NULL),
		(4, 'existing upstream grant', 'openai', 'oauth', 'active', true, '{"plan_type":"promax"}', $1::jsonb, NULL),
		(5, 'other plan', 'openai', 'oauth', 'active', true, '{"plan_type":"pro200"}', '{}', NULL),
		(6, 'API key', 'openai', 'apikey', 'active', true, '{"plan_type":"promax"}', '{}', NULL),
		(7, 'other platform', 'grok', 'oauth', 'active', true, '{"plan_type":"promax"}', '{}', NULL),
		(8, 'deleted account', 'openai', 'oauth', 'active', true, '{"plan_type":"promax"}', '{}', '2026-01-02'),
		(9, 'non-string plan', 'openai', 'oauth', 'active', true, '{"plan_type":["promax"]}', '{}', NULL)
	`, explicitCatalog)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `DELETE FROM scheduler_dirty_account_sources`)
	require.NoError(t, err)

	const migration = "275_pro500_ultrafast_catalog.sql"
	require.EqualValues(t, 3, apply(migration))
	readExtra := func(id int64) string {
		t.Helper()
		var extra string
		require.NoError(t, db.QueryRowContext(ctx, `SELECT extra FROM accounts WHERE id = $1`, id).Scan(&extra))
		return extra
	}
	const ultra = `{"id":"ultrafast","name":"Ultrafast","description":"Lowest latency; increased subscription usage.","_sub2api_pro500_default":true}`
	const fast = `{"id":"priority","name":"Fast","description":"Priority processing for lower latency."}`
	require.JSONEq(t, `{"quota_used":5,"upstream_model_metadata":{"source":"upstream","synced_at":"2026-01-02T00:00:00Z","provider_flag":true,"models":{
		"gpt-6.2-astra":{"id":"gpt-6.2-astra","context_window":100000,"codex_tool_capabilities":{"supports_search_tool":true,"service_tiers":[{"id":"priority","provider_field":4},`+ultra+`]}},
		"gpt-6.2-sol":{"id":"gpt-6.2-sol","codex_tool_capabilities":{"service_tiers":[{"id":"ultrafast","description":"upstream grant"}]}},
		"other-model":{"id":"other-model","codex_tool_capabilities":{"service_tiers":[{"id":"flex"}]}}
	}}}`, readExtra(1))
	require.JSONEq(t, `{"quota_used":9,"upstream_model_metadata":{"source":"pro500_default","models":{
		"gpt-6.2-astra":{"id":"gpt-6.2-astra","codex_tool_capabilities":{"service_tiers":[`+fast+`,`+ultra+`]}},
		"gpt-6.2-sol":{"id":"gpt-6.2-sol","codex_tool_capabilities":{"service_tiers":[`+fast+`,`+ultra+`]}}
	}}}`, readExtra(2))
	require.JSONEq(t, `{"upstream_model_metadata":{"source":"upstream","models":{
		"gpt-6.2-astra":{"id":"gpt-6.2-astra","reasoning":true,"codex_tool_capabilities":{"service_tiers":[`+ultra+`]}},
		"gpt-6.2-sol":{"id":"gpt-6.2-sol","codex_tool_capabilities":{"service_tiers":[`+ultra+`]}}
	}}}`, readExtra(3))
	require.JSONEq(t, explicitCatalog, readExtra(4))
	for _, id := range []int64{5, 6, 7, 8, 9} {
		require.JSONEq(t, `{}`, readExtra(id), "account %d", id)
	}

	require.Zero(t, apply(migration), "a second run should not modify accounts or enqueue work")
	var outboxAccounts, dirtyAccounts string
	require.NoError(t, db.QueryRowContext(ctx, `
		SELECT jsonb_agg(account_id ORDER BY account_id) FROM scheduler_outbox WHERE event_type = 'account_changed'
	`).Scan(&outboxAccounts))
	require.JSONEq(t, `[1,2,3]`, outboxAccounts)
	require.NoError(t, db.QueryRowContext(ctx, `
		SELECT jsonb_object_agg(account_id, generation) FROM scheduler_dirty_account_sources
	`).Scan(&dirtyAccounts))
	require.JSONEq(t, `{"1":1,"2":1,"3":1}`, dirtyAccounts)
}
