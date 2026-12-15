//go:build integration && embed

package integration

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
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

// A syntactically complete event followed by EOF is distinct from a successful
// response. The encrypted placeholder commits the attempt but has no text,
// tool or media and must not by itself cause a debit.
func billingRecoverySyntheticSSE(w http.ResponseWriter, r codexIntegrationRequest) bool {
	if !strings.HasPrefix(r.marker, "interrupted-") {
		return false
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("X-Request-ID", "request_"+r.marker)
	emit := func(v any) { data, _ := json.Marshal(v); _, _ = fmt.Fprintf(w, "data: %s\n\n", data) }
	emit(codexIntegrationCreated(r.marker))
	_, _ = io.WriteString(w, ": synthetic heartbeat\n\ndata: {\"type\":\"response.output_item.added\",\"item\":{\"type\":\"reasoning\",\"encrypted_content\":\"opaque\",\"summary\":[]}}\n\n")
	usage := func(n int) map[string]int { return map[string]int{"input_tokens": n, "output_tokens": 0} }
	switch r.marker {
	case "interrupted-absent":
		emit(map[string]any{"type": "response.output_text.delta", "delta": ""})
	case "interrupted-zero", "interrupted-metered":
		n := 0
		if r.marker == "interrupted-metered" {
			n = 37
		}
		emit(map[string]any{"type": "response.in_progress", "response": map[string]any{"usage": usage(n)}})
	case "interrupted-late", "interrupted-success":
		emit(map[string]any{"type": "error", "code": "server_is_overloaded", "message": "Our servers are currently overloaded."})
		if r.marker == "interrupted-success" {
			emit(codexIntegrationCompleted(r.marker))
		} else {
			emit(map[string]any{"type": "response.failed", "response": map[string]any{"id": "resp_" + r.marker, "status": "failed", "error": map[string]string{"code": "server_is_overloaded", "message": "Our servers are currently overloaded."}, "usage": usage(37)}})
		}
	case "interrupted-partial":
		emit(map[string]any{"type": "response.output_text.delta", "delta": "partial"})
	case "interrupted-tool":
		emit(map[string]any{"type": "response.output_item.added", "item": map[string]string{"type": "function_call", "call_id": "call_synthetic", "name": "lookup"}})
	case "interrupted-review":
		emit(map[string]any{"type": "response.output_item.added", "item": map[string]string{"type": "unrecognized_output"}})
	}
	return true
}

func TestOpenAIFailureBillingRecoveryLedger(t *testing.T) {
	require.NoError(t, timezone.Init("UTC"))
	gin.SetMode(gin.TestMode)
	for _, subscription := range []bool{false, true} {
		t.Run(fmt.Sprintf("subscription=%t", subscription), func(t *testing.T) {
			store := newCodexIntegrationStore(t)
			upstream := newCodexIntegrationUpstream(t)
			upstream.faults = &codexIntegrationFaults{subscription: subscription, ledger: true, http: func(w http.ResponseWriter, r codexIntegrationRequest) bool {
				if r.marker == "billing-retry" && len(upstream.requestsFor(r.marker)) == 1 {
					w.Header().Set("Retry-After-Ms", "100")
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusServiceUnavailable)
					_, _ = io.WriteString(w, `{"error":{"code":"server_is_overloaded","type":"service_unavailable_error","message":"Our servers are currently overloaded."}}`)
					return true
				}
				return billingRecoverySyntheticSSE(w, r)
			}}
			f := newCodexIntegrationGateway(t, store, upstream, "http")
			key := f.keys[0]
			paid := 0
			cost := 0.0
			for _, tc := range []struct {
				marker, source, decision string
				input, output            int // -1 denotes a positive estimate
				effective, review        bool
			}{
				{"interrupted-absent", "absent", "skip_estimate", 0, 0, false, false},
				{"interrupted-zero", "upstream_zero", "skip_estimate", 0, 0, false, false},
				{"interrupted-metered", "upstream", "metered", 37, 0, false, false},
				{"interrupted-partial", "estimated", "preserve_partial", -1, -1, true, false},
				{"interrupted-tool", "estimated", "preserve_partial", -1, 0, true, false},
				{"interrupted-review", "estimated", "preserve_existing", -1, 0, false, true},
				{"interrupted-late", "upstream", "metered", 37, 0, false, false},
				{"interrupted-success", "upstream", "success", 100, 20, true, false},
				{"http-cancel", "upstream", "cancel", 100, 20, true, false},
			} {
				t.Run(tc.marker, func(t *testing.T) {
					ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
					defer cancel()
					if tc.marker == "interrupted-metered" {
						f.armBillingRecoveryRestart(t)
					}
					dropped := handler.OpsErrorLogDroppedTotal()
					var resp *http.Response
					var err error
					if tc.decision == "cancel" {
						// Observe the real inbound cancellation before ending the upstream
						// stream. Otherwise EOF may win the race and test a truncation instead.
						canceled := make(chan struct{}, 1)
						observed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
							signal := func() {
								select {
								case canceled <- struct{}{}:
								default:
								}
							}
							stop := context.AfterFunc(r.Context(), signal)
							defer func() {
								stop()
								if r.Context().Err() != nil {
									signal()
								}
							}()
							f.server.Config.Handler.ServeHTTP(w, r)
						}))
						defer observed.Close()
						observedClient := &codexIntegrationGateway{server: observed}
						resp, err = observedClient.post(ctx, key.Key, tc.marker, "/v1/responses")
						require.NoError(t, err)
						scan := bufio.NewScanner(resp.Body)
						seen := false
						for scan.Scan() {
							if strings.Contains(scan.Text(), `"output_tokens":20`) {
								seen = true
								break
							}
						}
						require.True(t, seen)
						cancel()
						require.NoError(t, resp.Body.Close())
						select {
						case <-canceled:
						case <-time.After(4 * time.Second):
							t.Fatal("gateway did not observe the downstream cancellation")
						}
						upstream.finishCancel()
					} else {
						body := fmt.Sprintf(`{"model":"gpt-5.2","stream":true,"messages":[{"role":"user","content":%q}]}`, tc.marker)
						req, e := http.NewRequestWithContext(ctx, http.MethodPost, f.server.URL+"/v1/chat/completions", bytes.NewBufferString(body))
						require.NoError(t, e)
						req.Header = codexIntegrationHeaders(key.Key)
						resp, err = f.server.Client().Do(req)
						require.NoError(t, err)
						data, e := io.ReadAll(resp.Body)
						require.NoError(t, resp.Body.Close())
						require.NoError(t, e)
						if tc.decision == "success" {
							require.Contains(t, string(data), "[DONE]")
							require.NotContains(t, string(data), "overloaded")
						}
					}
					ingressID := resp.Header.Get("X-Client-Request-ID")
					require.NotEmpty(t, ingressID)
					requestID := "client:" + ingressID
					digest := fmt.Sprintf("%x", sha256.Sum256([]byte(requestID)))
					f.drain(t)
					require.Empty(t, upstream.errorsSnapshot())
					attempts := upstream.requestsFor(tc.marker)
					require.Len(t, attempts, 1, "progress forbids retries independently of billing")
					if tc.marker == "interrupted-metered" {
						f.restartWithPendingBilling(t, requestID, subscription, cost)
					}
					if tc.decision != "success" && tc.decision != "cancel" {
						terminal := "upstream_truncated"
						if tc.marker == "interrupted-late" {
							terminal = "overload"
						}
						outcome := "partial"
						if tc.input == 0 {
							outcome = "not_submitted"
						}
						require.Eventually(t, func() bool {
							var n int
							e := store.db.QueryRow(`SELECT count(*) FROM ops_error_logs e CROSS JOIN LATERAL jsonb_array_elements(e.upstream_errors) x
        WHERE e.api_key_id=$1 AND e.client_request_id=$2 AND x->'billing'->>'usage_request_id_sha256'=$3
        AND x->'billing'->>'usage_source'=$4 AND x->'billing'->>'decision'=$5 AND x->'billing'->>'terminal'=$6
        AND (x->'billing'->>'effective_output')::boolean=$7 AND COALESCE((x->'billing'->>'review_required')::boolean,false)=$8
        AND x->'billing'->>'outcome'=$9 AND x->'billing'->>'turn'='1' AND x->'billing'->>'attempt'='1'`, key.ID, ingressID, digest, tc.source, tc.decision, terminal, tc.effective, tc.review, outcome).Scan(&n)
							return e == nil && n == 1
						}, 6*time.Second, 25*time.Millisecond, "missing or ambiguous persisted evidence")
					}
					if tc.input != 0 {
						paid++
					}
					require.Eventually(t, func() bool {
						var jobs, applied, dedup, joined int
						e := store.db.QueryRow(`SELECT count(*),count(*) FILTER(WHERE status='succeeded' AND apply_result->>'applied'='true'),
       (SELECT count(*) FROM usage_billing_dedup WHERE api_key_id=$1),
       (SELECT count(*) FROM usage_logs l JOIN usage_billing_dedup d USING(api_key_id,request_id)
        JOIN billing_attempt_outbox o ON o.api_key_id=l.api_key_id AND o.command->>'request_id'=l.request_id
        WHERE l.api_key_id=$1 AND l.request_id=$2 AND (l.subscription_id IS NOT NULL)=$3)
       FROM billing_attempt_outbox WHERE api_key_id=$1`, key.ID, requestID, subscription).Scan(&jobs, &applied, &dedup, &joined)
						want := 0
						if tc.input != 0 {
							want = 1
						}
						return e == nil && jobs == paid && applied == paid && dedup == paid && joined == want
					}, 8*time.Second, 20*time.Millisecond, "outbox, dedup and usage rows must agree")
					rows := f.rows(t, key.ID)
					require.Len(t, rows, paid)
					if tc.input != 0 {
						row := rows[paid-1]
						require.Equal(t, requestID, row.requestID)
						require.Equal(t, "request_"+tc.marker, row.upstreamID)
						require.Equal(t, attempts[0].accountID, row.accountID)
						if tc.input < 0 {
							require.Positive(t, row.input)
						} else {
							require.Equal(t, tc.input, row.input)
						}
						if tc.output < 0 {
							require.Positive(t, row.output)
						} else {
							require.Equal(t, tc.output, row.output)
						}
						total := float64(row.input)*1.75e-6 + float64(row.output)*14e-6
						require.InDelta(t, total, row.total, 1e-9)
						require.InDelta(t, total*2, row.actual, 1e-9)
						cost += total * 2
					}
					if tc.marker == "interrupted-metered" {
						f.assertBillingRecoveryRestart(t, requestID)
						upstream.faults.restart()
						f.assertBillingRecoveryReplay(t, requestID)
						require.Len(t, f.rows(t, key.ID), paid)
					}
					f.checkBillingRecoveryBalance(t, subscription, cost)
					f.checkBillingRecoveryAudit(t, ingressID, requestID, tc.source, tc.decision, dropped, len(attempts))
					t.Logf("decision=%s source=%s effective_output=%t review_required=%t attempts=%d paid_rows=%d aggregate=%.9f", tc.decision, tc.source, tc.effective, tc.review, len(attempts), paid, cost)
				})
				if t.Failed() {
					return
				}
			}
			t.Run("recovered_second_attempt", func(t *testing.T) { f.checkBillingSecondAttempt(t, subscription, paid, cost) })
		})
	}
	t.Run("ws_duplicate_terminal", testBillingRecoveryDuplicateTerminal)
}

// Restart before concurrently submitting the same durable command and the
// same direct apply. Neither may mutate the already finalized ledger.
func (f *codexIntegrationGateway) assertBillingRecoveryReplay(t *testing.T, requestID string) {
	t.Helper()
	store, key := f.store, f.keys[0]
	var command []byte
	require.NoError(t, store.db.QueryRow("SELECT command FROM billing_attempt_outbox WHERE api_key_id=$1 AND command->>'request_id'=$2", key.ID, requestID).Scan(&command))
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

}

func (f *codexIntegrationGateway) checkBillingRecoveryBalance(t *testing.T, subscription bool, cost float64) {
	t.Helper()
	store, key := f.store, f.keys[0]
	balance := 100.0
	if !subscription {
		balance -= cost
	}
	var dbBalance, quota float64
	require.NoError(t, store.db.QueryRow("SELECT (SELECT balance FROM users WHERE id=$2),quota_used FROM api_keys WHERE id=$1", key.ID, key.UserID).Scan(&dbBalance, &quota))
	require.InDelta(t, balance, dbBalance, 1e-9)
	require.InDelta(t, cost, quota, 1e-9)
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
