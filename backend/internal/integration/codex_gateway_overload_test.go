//go:build integration && embed

package integration

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/handler"
	"github.com/Wei-Shaw/sub2api/internal/pkg/timezone"
	"github.com/Wei-Shaw/sub2api/internal/repository"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type codexIntegrationFaults struct {
	subscription, ledger bool
	restart              func()
	handshake            func(http.ResponseWriter, *http.Request) bool
	http                 func(http.ResponseWriter, codexIntegrationRequest) bool
}

// The encrypted reasoning placeholder used to turn a no-output rejection
// into a charge for an estimated prompt. Keep the upstream and the request
// identical across cases except for the usage evidence.
func codexOverloadedChat(w http.ResponseWriter, r codexIntegrationRequest) bool {
	if !strings.HasPrefix(r.marker, "overload-") {
		return false
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("X-Request-Id", "request_"+r.marker)
	response := map[string]any{
		"id": "resp_" + r.marker, "status": "failed", "model": "gpt-5.2",
		"error": map[string]any{"type": "service_unavailable_error", "code": "server_is_overloaded", "message": "Our servers are currently overloaded."},
	}
	switch r.marker {
	case "overload-metered":
		response["usage"] = map[string]int{"input_tokens": 37, "output_tokens": 0}
	case "overload-zero":
		response["usage"] = map[string]int{"input_tokens": 0, "output_tokens": 0}
	case "overload-invalid":
		response["usage"] = map[string]any{"input_tokens": -1, "output_tokens": 0}
	}
	for _, event := range []any{codexIntegrationCreated(r.marker),
		map[string]any{"type": "response.output_item.added", "item": map[string]any{"type": "reasoning", "encrypted_content": "opaque", "summary": []string{}}},
		map[string]any{"type": "response.failed", "response": response}} {
		data, _ := json.Marshal(event)
		_, _ = fmt.Fprintf(w, "data: %s\n\n", data)
	}
	return true
}

func TestOpenAIOverloadBillingLedger(t *testing.T) {
	require.NoError(t, timezone.Init("UTC"))
	gin.SetMode(gin.TestMode)
	for _, subscription := range []bool{false, true} {
		t.Run(fmt.Sprintf("subscription=%t", subscription), func(t *testing.T) {
			store := newCodexIntegrationStore(t)
			upstream := newCodexIntegrationUpstream(t)
			upstream.faults = &codexIntegrationFaults{ledger: true, subscription: subscription, http: codexOverloadedChat}
			f := newCodexIntegrationGateway(t, store, upstream, "http")
			key := f.keys[0]
			for i, tc := range []struct{ marker, source, decision string }{
				{"overload-absent", "absent", "skip_estimate"},
				{"overload-zero", "upstream_zero", "skip_estimate"},
				{"overload-invalid", "invalid", "skip_estimate"},
				{"overload-metered", "upstream", "metered"},
			} {
				body := fmt.Sprintf(`{"model":"gpt-5.2","stream":true,"messages":[{"role":"user","content":%q}]}`, tc.marker)
				req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, f.server.URL+"/v1/chat/completions", bytes.NewBufferString(body))
				require.NoError(t, err)
				req.Header = codexIntegrationHeaders(key.Key)
				dropped := handler.OpsErrorLogDroppedTotal()
				resp, err := f.server.Client().Do(req)
				require.NoError(t, err)
				payload, err := io.ReadAll(resp.Body)
				require.NoError(t, resp.Body.Close())
				require.NoError(t, err)
				require.Empty(t, upstream.errorsSnapshot())
				require.Contains(t, string(payload), "overload", tc.marker)
				require.NotContains(t, string(payload), "opaque")
				f.drain(t)
				require.Empty(t, upstream.errorsSnapshot())
				attempts := upstream.requestsFor(tc.marker)
				require.NotEmpty(t, attempts)
				require.LessOrEqual(t, len(attempts), 3)
				if tc.decision == "metered" {
					require.Len(t, attempts, 1, "a metered failure must not be replayed")
				}
				if tc.decision != "metered" {
					var n int
					require.NoError(t, store.db.QueryRow("select count(*) from billing_attempt_outbox where api_key_id=$1", key.ID).Scan(&n))
					require.Zero(t, n, "an unmetered rejection must not reach the outbox")
				}
				// Read the persisted audit, not a vanished handler context. Require an
				// observation per request even when no billing task is enqueued.
				require.Eventually(t, func() bool {
					var count, matched int
					err := store.db.QueryRow(`SELECT COUNT(DISTINCT e.id),COUNT(*) FILTER (WHERE x->'billing'->>'terminal'='overload' AND x->'billing'->>'usage_source'=$2 AND x->'billing'->>'decision'=$3 AND x->'billing'->>'effective_output'='false')
      FROM ops_error_logs e CROSS JOIN LATERAL jsonb_array_elements(e.upstream_errors) x WHERE e.api_key_id=$1`, key.ID, tc.source, tc.decision).Scan(&count, &matched)
					return err == nil && count == i+1 && matched > 0
				}, 6*time.Second, 30*time.Millisecond, "expected persisted source %s, decision %s", tc.source, tc.decision)
				paid := 0
				if tc.decision == "metered" {
					paid = 1
				}
				f.checkOverloadLedger(t, paid, subscription)
				ingressID := resp.Header.Get("X-Client-Request-ID")
				f.checkBillingRecoveryAudit(t, ingressID, "client:"+ingressID, tc.source, tc.decision, dropped, len(attempts))
				t.Logf("source=%s decision=%s attempts=%d charge_rows=%d", tc.source, tc.decision, len(attempts), paid)
			}
			// Restart the same production worker with fresh repositories. Race
			// durable outbox re-enqueue with direct retries against the same dedup key.
			upstream.faults.restart()
			var command []byte
			require.NoError(t, store.db.QueryRow("SELECT command FROM billing_attempt_outbox WHERE api_key_id=$1", key.ID).Scan(&command))
			results := make(chan error, 8)
			for i := range 8 {
				go func() {
					var cmd service.BillingOutboxCommand
					err := json.Unmarshal(command, &cmd)
					if err == nil {
						if i%2 == 0 {
							var record *service.BillingOutboxRecord
							record, err = repository.NewBillingOutboxRepository(store.db).Enqueue(t.Context(), &cmd)
							if err == nil && record.Status != "succeeded" {
								err = fmt.Errorf("requeued status %s", record.Status)
							}
						} else {
							var result *service.UsageBillingApplyResult
							result, err = repository.NewUsageBillingRepository(store.ent, store.db).Apply(t.Context(), &cmd.Billing)
							if err == nil && (result == nil || result.Applied) {
								err = fmt.Errorf("duplicate applied")
							}
						}
					}
					results <- err
				}()
			}
			for range 8 {
				require.NoError(t, <-results)
			}
			f.checkOverloadLedger(t, 1, subscription)
		})
	}
}

func (f *codexIntegrationGateway) checkOverloadLedger(t *testing.T, paid int, subscription bool) {
	t.Helper()
	key := f.keys[0]
	store := f.store
	const actual = 37 * 1.75 * 2 / 1e6
	cost := float64(paid) * actual
	balance := 100.0
	if !subscription {
		balance -= cost
	}
	var jobs, applied, dedup int
	var dbBalance, quota float64
	require.Eventually(t, func() bool {
		err := store.db.QueryRow(`SELECT COUNT(*),COUNT(*) FILTER(WHERE status='succeeded' AND apply_result->>'applied'='true'),
  (SELECT COUNT(*) FROM usage_billing_dedup WHERE api_key_id=$1),
  (SELECT balance FROM users WHERE id=$2),(SELECT quota_used FROM api_keys WHERE id=$1)
  FROM billing_attempt_outbox WHERE api_key_id=$1`, key.ID, key.UserID).Scan(&jobs, &applied, &dedup, &dbBalance, &quota)
		return err == nil && jobs == paid && applied == paid && dedup == paid
	}, 8*time.Second, 30*time.Millisecond, "billing outbox must finalize exactly once per metered request")
	require.InDelta(t, balance, dbBalance, 1e-9)
	require.InDelta(t, cost, quota, 1e-9)
	rows := f.rows(t, key.ID)
	require.Len(t, rows, paid)
	if paid == 1 {
		require.Equal(t, 37, rows[0].input)
		require.Equal(t, 0, rows[0].output)
		require.InDelta(t, actual/2, rows[0].total, 1e-9)
		require.InDelta(t, actual, rows[0].actual, 1e-9)
		require.Equal(t, "request_overload-metered", rows[0].upstreamID)
		var subscriptionRow bool
		require.NoError(t, store.db.QueryRow("SELECT subscription_id IS NOT NULL FROM usage_logs WHERE api_key_id=$1", key.ID).Scan(&subscriptionRow))
		require.Equal(t, subscription, subscriptionRow)
	}
	// The outbox invalidates affected keys after commit. Read through
	// the production service first, then verify its asynchronous Redis fill.
	cache := repository.NewBillingCache(store.redis)
	if subscription {
		live, err := f.billingCache.GetSubscriptionStatus(t.Context(), key.UserID, *key.GroupID)
		require.NoError(t, err)
		require.NotNil(t, live)
		for _, used := range []float64{live.DailyUsage, live.WeeklyUsage, live.MonthlyUsage} {
			require.InDelta(t, cost, used, 1e-9)
		}
		sub, err := repository.NewUserSubscriptionRepository(store.ent).GetByUserIDAndGroupID(t.Context(), key.UserID, *key.GroupID)
		require.NoError(t, err)
		for _, used := range []float64{sub.DailyUsageUSD, sub.WeeklyUsageUSD, sub.MonthlyUsageUSD} {
			require.InDelta(t, cost, used, 1e-9)
		}
		require.Eventually(t, func() bool {
			data, err := cache.GetSubscriptionCache(t.Context(), key.UserID, *key.GroupID)
			return err == nil && data != nil && math.Abs(data.DailyUsage-cost) < 1e-9 && math.Abs(data.WeeklyUsage-cost) < 1e-9 && math.Abs(data.MonthlyUsage-cost) < 1e-9
		}, 3*time.Second, 20*time.Millisecond, "subscription cache must agree with ledger")
	} else {
		live, err := f.billingCache.GetUserBalance(t.Context(), key.UserID)
		require.NoError(t, err)
		require.InDelta(t, balance, live, 1e-9)
		require.Eventually(t, func() bool {
			got, err := cache.GetUserBalance(t.Context(), key.UserID)
			return err == nil && math.Abs(got-balance) < 1e-9
		}, 3*time.Second, 20*time.Millisecond, "balance cache must agree with ledger")
	}
}
