//go:build integration

package repository

import (
	"context"
	"testing"

	dbmigrations "github.com/Wei-Shaw/sub2api/migrations"
	"github.com/stretchr/testify/require"
)

func TestMigration277PelicanAstraDefaults(t *testing.T) {
	ctx := context.Background()
	tx := testTx(t)
	body, err := dbmigrations.FS.ReadFile("277_pelican_astra_63.sql")
	require.NoError(t, err)

	// The complete migration chain must configure a fresh installation too.
	var model string
	var timeout int
	require.NoError(t, tx.QueryRowContext(ctx, `SELECT config->>'model', config->>'timeout_seconds'
		FROM test_settings WHERE test_type='pelican'`).Scan(&model, &timeout))
	require.Equal(t, "gpt-6.3-astra", model)
	require.Equal(t, 600, timeout)

	for _, tc := range []struct {
		name, kind, model, wantModel string
		timeout, wantTimeout         int
	}{
		{"previous defaults", "pelican", "gpt-6.2-astra", "gpt-6.3-astra", 300, 600},
		{"older model and custom timeout", "pelican", " gpt-6-astra ", "gpt-6.3-astra", 450, 450},
		{"custom model", "pelican", "custom", "custom", 300, 600},
		{"blank model", "pelican", "", "", 300, 600},
		{"custom settings", "pelican", "custom", "custom", 180, 180},
		{"other test", "candy", "gpt-6.2-astra", "gpt-6.2-astra", 300, 300},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := tx.ExecContext(ctx, `UPDATE test_settings SET enabled=false, user_visible=true,
				config=jsonb_build_object('model',$2::text,'timeout_seconds',$3::int,'prompt','keep')
				WHERE test_type=$1`, tc.kind, tc.model, tc.timeout)
			require.NoError(t, err)
			for attempt := 0; attempt < 2; attempt++ {
				_, err = tx.ExecContext(ctx, string(body))
				require.NoError(t, err)
				var matches bool
				require.NoError(t, tx.QueryRowContext(ctx, `SELECT NOT enabled AND user_visible AND
					config=jsonb_build_object('model',$2::text,'timeout_seconds',$3::int,'prompt','keep')
					FROM test_settings WHERE test_type=$1`, tc.kind, tc.wantModel, tc.wantTimeout).Scan(&matches))
				require.True(t, matches, "unexpected settings after migration run %d", attempt+1)
			}
		})
	}
}
