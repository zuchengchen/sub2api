//go:build unit

package service

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/Wei-Shaw/sub2api/internal/pkg/adminaccess"
)

type scopedOpsBillingRepo struct {
	OpsRepository
	events       string
	digestReads  int
	billingReads int
}

func (r *scopedOpsBillingRepo) GetErrorLogByID(_ context.Context, id int64) (*OpsErrorLogDetail, error) {
	key := int64(86)
	return &OpsErrorLogDetail{
		OpsErrorLog:    OpsErrorLog{ID: id, CreatedAt: time.Unix(1700000000, 0), APIKeyID: &key, Message: "gateway failure"},
		UpstreamErrors: r.events,
		// Returning a previously enriched object must not bypass the reader's policy.
		BillingChecks: []OpsBillingCheck{{State: "matched", Cost: "9.9999999999"}},
	}, nil
}

func (r *scopedOpsBillingRepo) FindUsageByDigest(context.Context, int64, time.Time, []string) ([]string, error) {
	r.digestReads++
	return []string{"per-turn"}, nil
}

func (r *scopedOpsBillingRepo) LookupBillingEvidence(_ context.Context, _ int64, ids []string) (map[string]OpsBillingCheck, error) {
	r.billingReads++
	rows := make(map[string]OpsBillingCheck)
	for _, id := range ids {
		rows[id] = OpsBillingCheck{AccountID: 7, UsageRows: 1, DedupRows: 1, Cost: "0.1234567890", Outbox: "succeeded"}
	}
	return rows, nil
}

func TestOpsErrorBillingCheckScopedPermissions(t *testing.T) {
	events := fmt.Sprintf(`[
		{"account_id":7,"upstream_request_id":"direct","billing":{"outcome":"partial","usage_request_id_sha256":"%s"}},
		{"account_id":7,"upstream_request_id":"handshake","billing":{"outcome":"partial","usage_request_id_sha256":"%s"}}
	]`, BillingRequestIDSHA256("direct"), BillingRequestIDSHA256("per-turn"))
	for _, tc := range []struct {
		name        string
		permissions []string
		allowed     bool
	}{
		{"ordinary admin", nil, true},
		{"errors and usage", []string{"ops.errors.read", "usage.read"}, true},
		{"errors only", []string{"ops.errors.read"}, false},
		{"metrics and errors", []string{"ops.read", "ops.errors.read"}, false},
		{"usage only", []string{"usage.read"}, false},
		{"no grants", []string{}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			if tc.permissions != nil {
				ctx = adminaccess.WithPrincipal(ctx, &adminaccess.Principal{Policy: adminaccess.Policy{GlobalPermissions: tc.permissions}})
			}
			repo := &scopedOpsBillingRepo{events: events}
			svc := &OpsService{opsRepo: repo}
			// Direct and correlated detail expansion use this same entry point.
			for _, id := range []int64{37, 38} {
				d, err := svc.GetErrorLogByID(ctx, id)
				require.NoError(t, err)
				require.NotNil(t, d)
				require.Equal(t, id, d.ID)
				require.Contains(t, d.UpstreamErrors, "usage_request_id_sha256")
				data, err := json.Marshal(d)
				require.NoError(t, err)
				require.NotContains(t, string(data), "9.9999999999")
				if tc.allowed {
					require.Len(t, d.BillingChecks, 2)
					require.Contains(t, string(data), `"recorded_cost":"0.1234567890"`)
					continue
				}
				require.Empty(t, d.BillingChecks)
				for _, field := range []string{"billing_checks", "recorded_cost", "0.1234567890", "usage_rows", "dedup_rows", "outbox"} {
					require.NotContains(t, string(data), field)
				}
			}
			if tc.allowed {
				require.Equal(t, 2, repo.digestReads)
				require.Equal(t, 2, repo.billingReads)
			} else {
				require.Zero(t, repo.digestReads)
				require.Zero(t, repo.billingReads)
			}
		})
	}
}
