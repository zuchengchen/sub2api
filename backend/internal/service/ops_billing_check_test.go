//go:build unit

package service

import (
	"context"
	"crypto/sha256"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type opsEvidenceStub struct {
	OpsRepository
	key      int64
	requests []string
	rows     map[string]OpsBillingCheck
}

func (r *opsEvidenceStub) LookupBillingEvidence(_ context.Context, key int64, ids []string) (map[string]OpsBillingCheck, error) {
	r.key = key
	r.requests = ids
	return r.rows, nil
}
func TestOpsErrorBillingCheckRequiresExactKeyAndDigest(t *testing.T) {
	repo := &opsEvidenceStub{rows: map[string]OpsBillingCheck{"client:hello": {UsageRows: 1, AccountID: 7, DedupRows: 1, Cost: "0.1234567890"}}}
	s := &OpsService{opsRepo: repo}
	key := int64(82)
	event := fmt.Sprintf(`{"account_id":7,"billing":{"outcome":"partial","usage_request_id_sha256":"%x"}}`, sha256.Sum256([]byte("client:hello")))
	d := &OpsErrorLogDetail{OpsErrorLog: OpsErrorLog{APIKeyID: &key, ClientRequestID: "wrong"}, UpstreamErrors: "[" + event + "]"}
	s.checkFailureBilling(t.Context(), d)
	require.Empty(t, d.BillingChecks)
	require.Empty(t, repo.requests)
	d.ClientRequestID = "hello"
	s.checkFailureBilling(t.Context(), d)
	require.Equal(t, key, repo.key)
	require.Equal(t, []string{"client:hello"}, repo.requests)
	require.Len(t, d.BillingChecks, 1)
	require.Equal(t, "matched", d.BillingChecks[0].State)
	require.Equal(t, "0.1234567890", d.BillingChecks[0].Cost)
	d.UpstreamErrors = "[" + event + "," + event + "]"
	d.BillingChecks = nil
	s.checkFailureBilling(t.Context(), d)
	require.Len(t, d.BillingChecks, 2)
	for _, v := range d.BillingChecks {
		require.Equal(t, "conflict", v.State)
		require.Empty(t, v.Cost)
	}
}

type wsDigestReader struct {
	*opsEvidenceStub
	matches []string
}

func (r *wsDigestReader) FindUsageByDigest(context.Context, int64, time.Time, []string) ([]string, error) {
	return r.matches, nil
}

func TestOpsErrorBillingCheckWSDigestWithoutResponseID(t *testing.T) {
	const id = "resp_per_turn"
	repo := &wsDigestReader{opsEvidenceStub: &opsEvidenceStub{rows: map[string]OpsBillingCheck{id: {UsageRows: 1, AccountID: 5, DedupRows: 1}}}}
	svc := &OpsService{opsRepo: repo}
	key := int64(46)
	event := fmt.Sprintf(`{"account_id":5,"upstream_request_id":"handshake","billing":{"outcome":"partial","usage_request_id_sha256":"%s"}}`, BillingRequestIDSHA256(id))
	d := &OpsErrorLogDetail{OpsErrorLog: OpsErrorLog{CreatedAt: time.Now(), APIKeyID: &key}, UpstreamErrors: "[" + strings.Repeat("{},", 255) + event + "]"}
	repo.matches = []string{"resp_other"}
	svc.checkFailureBilling(t.Context(), d)
	require.Empty(t, d.BillingChecks)
	require.Empty(t, repo.requests)
	repo.matches = append(repo.matches, id)
	svc.checkFailureBilling(t.Context(), d)
	require.Equal(t, []string{id}, repo.requests)
	require.Len(t, d.BillingChecks, 1)
	require.Equal(t, 255, d.BillingChecks[0].Event)
	require.Equal(t, "matched", d.BillingChecks[0].State)
}
