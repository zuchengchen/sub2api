package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"time"
)

// OpsBillingCheck is a point-in-time read. Usage rows are not themselves
// proof of a debit. The dedup marker and outbox outcome are independent.
type OpsBillingCheck struct {
	Event     int    `json:"event"`
	State     string `json:"state"`
	UsageRows int    `json:"usage_rows"`
	DedupRows int    `json:"dedup_rows"`
	Cost      string `json:"recorded_cost,omitempty"`
	Outbox    string `json:"outbox,omitempty"`
	AccountID int64  `json:"-"`
}

type opsBillingReader interface {
	LookupBillingEvidence(context.Context, int64, []string) (map[string]OpsBillingCheck, error)
}

func (s *OpsService) checkFailureBilling(ctx context.Context, d *OpsErrorLogDetail) {
	repo, ok := s.opsRepo.(opsBillingReader)
	if !ok || d.APIKeyID == nil || *d.APIKeyID <= 0 || !strings.Contains(d.UpstreamErrors, "usage_request_id_sha256") {
		return
	}
	var events []struct {
		AccountID         int64  `json:"account_id"`
		UpstreamRequestID string `json:"upstream_request_id"`
		Billing           *struct {
			Digest  string `json:"usage_request_id_sha256"`
			Outcome string `json:"outcome"`
		} `json:"billing"`
	}
	if json.Unmarshal([]byte(d.UpstreamErrors), &events) != nil || len(events) > 128 {
		return
	}
	var requests []string
	byEvent := map[int]string{}
	counts := map[string]int{}
	for i, e := range events {
		if e.Billing == nil || len(e.Billing.Digest) != 64 || e.AccountID <= 0 {
			continue
		}
		candidates := []string{strings.TrimSpace(e.UpstreamRequestID)}
		if id := strings.TrimSpace(d.ClientRequestID); id != "" {
			candidates = append(candidates, "client:"+id)
		}
		if id := strings.TrimSpace(d.RequestID); id != "" {
			candidates = append(candidates, "local:"+id)
		}
		for _, id := range candidates {
			if id == "" || len(id) > 512 {
				continue
			}
			digest := sha256.Sum256([]byte(id))
			if hex.EncodeToString(digest[:]) != e.Billing.Digest {
				continue
			}
			if counts[id] == 0 {
				requests = append(requests, id)
			}
			counts[id]++
			byEvent[i] = id
			break
		}
	}
	if len(requests) == 0 {
		return
	}
	readCtx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()
	evidence, err := repo.LookupBillingEvidence(readCtx, *d.APIKeyID, requests)
	for i, e := range events {
		id, ok := byEvent[i]
		if !ok {
			continue
		}
		row, found := evidence[id]
		switch {
		case err != nil || !found:
			row = OpsBillingCheck{State: "unavailable"}
		case counts[id] != 1 || row.UsageRows > 1 || row.DedupRows > 1 || (row.UsageRows == 1 && row.AccountID != e.AccountID):
			row = OpsBillingCheck{State: "conflict"}
		case e.Billing.Outcome == "not_submitted" && (row.UsageRows != 0 || row.DedupRows != 0 || row.Outbox != ""):
			row = OpsBillingCheck{State: "conflict"}
		case row.Outbox == "terminal":
			row.State = "review"
		case row.Outbox != "" && row.Outbox != "succeeded":
			row.State = "pending"
		case row.UsageRows == 1 && row.DedupRows == 1:
			row.State = "matched"
		case row.UsageRows == 0 && row.DedupRows == 0 && row.Outbox == "":
			row.State = "no_record"
		default:
			row.State = "review"
		}
		row.Event = i
		d.BillingChecks = append(d.BillingChecks, row)
	}
}
