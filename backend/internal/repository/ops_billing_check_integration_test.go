//go:build integration

package repository

import (
	"context"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func TestOpsErrorBillingEvidenceLookup(t *testing.T) {
	ctx := t.Context()
	client := testEntClient(t)
	// The ops repository uses the shared SQL pool, so these fixtures must
	// be committed. Remove all of them in reverse dependency order before
	// any other test can enumerate the schedulable account pool.
	cleanup := func(query string, id int64) {
		t.Cleanup(func() {
			cleanupCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_, err := integrationDB.ExecContext(cleanupCtx, query, id)
			require.NoError(t, err)
		})
	}
	u := mustCreateUser(t, client, &service.User{})
	cleanup("DELETE FROM users WHERE id=$1", u.ID)
	a := mustCreateAccount(t, client, &service.Account{Name: "evidence"})
	cleanup("DELETE FROM accounts WHERE id=$1", a.ID)
	key := mustCreateApiKey(t, client, &service.APIKey{UserID: u.ID})
	cleanup("DELETE FROM api_keys WHERE id=$1", key.ID)
	cleanup("DELETE FROM usage_logs WHERE api_key_id=$1", key.ID)
	cleanup("DELETE FROM usage_billing_dedup WHERE api_key_id=$1", key.ID)
	_, err := integrationDB.ExecContext(ctx, `INSERT INTO usage_logs(user_id,api_key_id,account_id,model,request_id,actual_cost) VALUES ($1,$2,$3,'gpt-synthetic','client:fixture',0.012345)`, u.ID, key.ID, a.ID)
	require.NoError(t, err)
	_, err = integrationDB.ExecContext(ctx, `INSERT INTO usage_billing_dedup(request_id,api_key_id,request_fingerprint) VALUES('client:fixture',$1,'fixture')`, key.ID)
	require.NoError(t, err)
	repo := NewOpsRepository(integrationDB).(*opsRepository)
	digests := []string{service.BillingRequestIDSHA256("client:fixture")}
	for _, tc := range []struct {
		key     int64
		digests []string
		ids     []string
	}{{key.ID, digests, []string{"client:fixture"}}, {key.ID + 1, digests, nil}, {key.ID, []string{service.BillingRequestIDSHA256("resp_other")}, nil}} {
		ids, err := repo.FindUsageByDigest(ctx, tc.key, time.Now(), tc.digests)
		require.NoError(t, err)
		require.Equal(t, tc.ids, ids)
	}
	rows, err := repo.LookupBillingEvidence(ctx, key.ID, []string{"client:fixture", "client:missing"})
	require.NoError(t, err)
	require.Equal(t, a.ID, rows["client:fixture"].AccountID)
	require.Equal(t, 1, rows["client:fixture"].DedupRows)
	require.Contains(t, rows["client:fixture"].Cost, "0.012345")
	require.Zero(t, rows["client:missing"].UsageRows)
	other, err := repo.LookupBillingEvidence(ctx, key.ID+1, []string{"client:fixture"})
	require.NoError(t, err)
	require.Zero(t, other["client:fixture"].UsageRows)
	require.Zero(t, other["client:fixture"].DedupRows)
}
