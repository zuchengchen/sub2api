//go:build integration && embed

package integration

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/handler"
	"github.com/Wei-Shaw/sub2api/internal/pkg/timezone"
	"github.com/Wei-Shaw/sub2api/internal/repository"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/coder/websocket"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// Wait for the asynchronous Ops batch as well as the separate billing worker.
// A clean result must not pass just because an audit has not reached SQL yet.
func (f *codexIntegrationGateway) billingAudit(t *testing.T, ingressID string, dropped int64) (*service.OpsErrorLogDetail, []service.OpsUpstreamErrorEvent) {
	t.Helper()
	require.NotEmpty(t, ingressID)
	f.drain(t)
	require.Eventually(t, func() bool {
		return handler.OpsErrorLogProcessedTotal() == handler.OpsErrorLogEnqueuedTotal()
	}, 6*time.Second, 20*time.Millisecond)
	require.Equal(t, dropped, handler.OpsErrorLogDroppedTotal())
	var id int64
	var n int
	require.NoError(t, f.store.db.QueryRow(`SELECT coalesce(min(id),0), count(*) FROM ops_error_logs
   WHERE api_key_id=$1 AND client_request_id=$2`, f.keys[0].ID, ingressID).Scan(&id, &n))
	if n == 0 {
		return nil, nil
	}
	require.Equal(t, 1, n, "unexpected duplicate audit for this request")
	ops := service.NewOpsService(repository.NewOpsRepository(f.store.db), nil, nil, nil, nil, nil, nil, nil, nil)
	detail, err := ops.GetErrorLogByID(t.Context(), id)
	require.NoError(t, err)
	require.NotNil(t, detail)
	var events []service.OpsUpstreamErrorEvent
	if detail.UpstreamErrors != "" {
		require.NoError(t, json.Unmarshal([]byte(detail.UpstreamErrors), &events))
	}
	return detail, events
}

func (f *codexIntegrationGateway) checkBillingRecoveryAudit(t *testing.T, ingressID, requestID, source, decision string, dropped int64, attempts int) {
	t.Helper()
	detail, events := f.billingAudit(t, ingressID, dropped)
	if decision == "success" || decision == "cancel" {
		// A staged bare error settled by response.completed is not a failed
		// attempt. Cancellation after a committed 200 is not an upstream failure.
		require.True(t, detail == nil, "a clean terminal or client cancellation after HTTP 200 must not create a provider incident")
		t.Logf("provider_incidents=0 received_terminal=%t", decision == "success")
		return
	}
	require.NotNil(t, detail)
	var observed int
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte(requestID)))
	for i, ev := range events {
		d := ev.Billing
		if d == nil {
			continue
		}
		observed++
		t.Logf("stored attempt=%d turn=%d terminal=%s decision=%s source=%s outcome=%s", d.Attempt, d.Turn, d.Terminal, d.Decision, d.UsageSource, d.Outcome)
		require.Equal(t, observed, d.Attempt)
		require.Equal(t, 1, d.Turn)
		require.Equal(t, source, d.UsageSource)
		require.Equal(t, decision, d.Decision)
		if ev.Kind == "failover" {
			require.Empty(t, d.UsageRequestIDSHA256)
			require.Equal(t, "not_submitted", d.Outcome)
			continue
		}
		require.Equal(t, digest, d.UsageRequestIDSHA256)
		require.Len(t, detail.BillingChecks, 1)
		check := detail.BillingChecks[0]
		require.Equal(t, i, check.Event)
		if decision == "skip_estimate" {
			require.Equal(t, "no_record", check.State)
			require.Zero(t, check.UsageRows)
			require.Zero(t, check.DedupRows)
			require.Empty(t, check.Outbox)
			require.Empty(t, check.Cost)
		} else {
			require.Equal(t, "matched", check.State)
			require.Equal(t, "succeeded", check.Outbox)
			require.Equal(t, 1, check.UsageRows)
			require.Equal(t, 1, check.DedupRows)
		}
	}
	require.Equal(t, attempts, observed)
}

// The ingress is ordinary HTTP. Reject any HTTP fallback or second business
// frame. The opaque progress crosses the execution boundary without output.
func billingHTTPViaWSFault(upstream *codexIntegrationUpstream) func(http.ResponseWriter, *http.Request) bool {
	return func(w http.ResponseWriter, r *http.Request) bool {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			upstream.recordError("failed WS accept")
			return true
		}
		defer conn.CloseNow()
		ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
		defer cancel()
		_, body, err := conn.Read(ctx)
		if err != nil || gjson.GetBytes(body, "type").String() != "response.create" {
			upstream.recordError("missing WS business frame")
			return true
		}
		record, ok := upstream.capture(r, body, true)
		if !ok {
			return true
		}
		marker := record.marker
		frames := []any{
			codexIntegrationCreated(marker),
			map[string]any{"type": "response.output_item.added", "item": map[string]any{"type": "reasoning", "encrypted_content": "opaque", "summary": []any{}}},
			map[string]any{"type": "error", "code": "server_is_overloaded", "message": "Our servers are currently overloaded."},
		}
		switch marker {
		case "bare-eof":
		case "late-zero", "late-input":
			n := 0
			if marker == "late-input" {
				n = 37
			}
			frames = append(frames, map[string]any{"type": "response.failed", "response": map[string]any{
				"id": "resp_" + marker, "status": "failed", "error": map[string]string{"code": "server_is_overloaded", "message": "Our servers are currently overloaded."},
				"usage": map[string]int{"input_tokens": n, "output_tokens": 0},
			}})
		case "late-recovered":
			frames = append(frames, codexIntegrationCompleted(marker))
		default:
			upstream.recordError("unexpected business request")
			return true
		}
		for _, frame := range frames {
			payload, _ := json.Marshal(frame)
			if err := conn.Write(ctx, websocket.MessageText, payload); err != nil {
				upstream.recordError("failed WS fixture write")
				return true
			}
		}
		return true
	}
}

func TestOpenAIBillingRecoveryHTTPViaWSLedger(t *testing.T) {
	require.NoError(t, timezone.Init("UTC"))
	gin.SetMode(gin.TestMode)
	for _, subscription := range []bool{false, true} {
		t.Run(fmt.Sprintf("subscription=%t", subscription), func(t *testing.T) {
			store := newCodexIntegrationStore(t)
			upstream := newCodexIntegrationUpstream(t)
			upstream.faults = &codexIntegrationFaults{ledger: true, subscription: subscription, handshake: billingHTTPViaWSFault(upstream)}
			f := newCodexIntegrationGateway(t, store, upstream, "ctx_pool", false)
			key := f.keys[0]
			paid := 0
			cumulative := 0.0
			for index, tc := range []struct {
				marker, source, decision string
				input, output            int
			}{
				{"bare-eof", "absent", "skip_estimate", 0, 0},
				{"late-zero", "upstream_zero", "skip_estimate", 0, 0},
				{"late-input", "upstream", "metered", 37, 0},
				{"late-recovered", "upstream", "success", 100, 20},
			} {
				t.Run(tc.marker, func(t *testing.T) {
					dropped := handler.OpsErrorLogDroppedTotal()
					resp, err := f.post(t.Context(), key.Key, tc.marker, "/v1/responses")
					require.NoError(t, err)
					data, err := io.ReadAll(resp.Body)
					require.NoError(t, resp.Body.Close())
					require.NoError(t, err)
					ingressID := resp.Header.Get("X-Client-Request-ID")
					f.drain(t)
					require.Empty(t, upstream.errorsSnapshot())
					require.Equal(t, index+1, upstream.requestCount())
					requests := upstream.requestsFor(tc.marker)
					require.Equal(t, 1, len(requests))
					require.True(t, requests[0].websocket, "HTTP ingress must execute once over the WS transport")
					require.Equal(t, f.accounts[0].ID, requests[0].accountID)
					require.Equal(t, http.StatusOK, resp.StatusCode)
					completed := strings.Count(string(data), `"type":"response.completed"`)
					if tc.decision == "success" {
						require.Equal(t, 1, completed)
						require.False(t, strings.Contains(string(data), "overloaded"))
					} else {
						require.Zero(t, completed)
						require.True(t, strings.Contains(string(data), "overloaded"))
					}
					requestID := "resp_" + tc.marker
					want := 0
					if tc.input > 0 {
						want = 1
						paid++
					}
					require.Eventually(t, func() bool {
						var jobs, applied, dedup, joined int
						err := store.db.QueryRow(`SELECT count(*),count(*) FILTER(WHERE status='succeeded' AND apply_result->>'applied'='true'),
       (SELECT count(*) FROM usage_billing_dedup WHERE api_key_id=$1),
       (SELECT count(*) FROM usage_logs l JOIN usage_billing_dedup d USING(api_key_id,request_id)
        JOIN billing_attempt_outbox o ON o.api_key_id=l.api_key_id AND o.command->>'request_id'=l.request_id
        WHERE l.api_key_id=$1 AND l.request_id=$2 AND (l.subscription_id IS NOT NULL)=$3 AND l.openai_ws_mode)
       FROM billing_attempt_outbox WHERE api_key_id=$1`, key.ID, requestID, subscription).Scan(&jobs, &applied, &dedup, &joined)
						return err == nil && jobs == paid && applied == paid && dedup == paid && joined == want
					}, 8*time.Second, 20*time.Millisecond)
					rows := f.rows(t, key.ID)
					require.Equal(t, paid, len(rows))
					if want > 0 {
						row := rows[paid-1]
						require.Equal(t, requestID, row.requestID)
						require.Equal(t, requests[0].accountID, row.accountID)
						require.Equal(t, tc.input, row.input)
						require.Equal(t, tc.output, row.output)
						total := float64(tc.input)*1.75e-6 + float64(tc.output)*14e-6
						require.InDelta(t, total, row.total, 1e-9)
						require.InDelta(t, total*2, row.actual, 1e-9)
						cumulative += total * 2
					}
					f.checkBillingRecoveryBalance(t, subscription, cumulative)
					detail, events := f.billingAudit(t, ingressID, dropped)
					if tc.decision == "success" {
						require.True(t, detail == nil, "successful recovery must not produce a failed terminal")
					} else {
						require.NotNil(t, detail)
						require.Equal(t, 503, detail.StatusCode)
						require.Equal(t, 503, detail.FinalRequestStatus)
						var seen int
						for i, event := range events {
							if event.Billing == nil {
								continue
							}
							seen++
							d := event.Billing
							require.Equal(t, "ws_error", event.Kind)
							require.Equal(t, requests[0].accountID, event.AccountID)
							require.Equal(t, "overload", d.Terminal)
							require.Equal(t, tc.source, d.UsageSource)
							require.Equal(t, tc.decision, d.Decision)
							require.False(t, d.EffectiveOutput)
							require.Equal(t, 1, d.Turn)
							require.Equal(t, 1, d.Attempt)
							require.Equal(t, fmt.Sprintf("%x", sha256.Sum256([]byte(requestID))), d.UsageRequestIDSHA256)
							if want == 1 {
								require.Equal(t, "partial", d.Outcome)
								require.Len(t, detail.BillingChecks, 1)
								check := detail.BillingChecks[0]
								require.Equal(t, i, check.Event)
								require.Equal(t, "matched", check.State)
								require.Equal(t, "succeeded", check.Outbox)
								require.Equal(t, 1, check.UsageRows)
								require.Equal(t, 1, check.DedupRows)
							} else {
								require.Equal(t, "not_submitted", d.Outcome)
								// A digest alone cannot prove the absence of an upstream-response
								// row. The direct key-scoped SQL counts above provide that proof.
								require.Empty(t, detail.BillingChecks)
							}
							t.Logf("stored terminal=%s decision=%s source=%s turn=%d attempt=%d", d.Terminal, d.Decision, d.UsageSource, d.Turn, d.Attempt)
						}
						require.Equal(t, 1, seen)
					}
					t.Logf("wire_status=%d completed=%d executions=1 ledger_rows=%d aggregate=%.9f", resp.StatusCode, completed, len(rows), cumulative)
				})
				if t.Failed() {
					return
				}
			}
		})
	}
}

// A separate successful retry shares the downstream request ID with its
// failed predecessor. Only the successful attempt may own the ledger row.
func (f *codexIntegrationGateway) checkBillingSecondAttempt(t *testing.T, subscription bool, paid int, cost float64) {
	t.Helper()
	key := f.keys[0]
	dropped := handler.OpsErrorLogDroppedTotal()
	resp, err := f.post(t.Context(), key.Key, "billing-retry", "/v1/responses")
	require.NoError(t, err)
	data, err := io.ReadAll(resp.Body)
	require.NoError(t, resp.Body.Close())
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, 1, strings.Count(string(data), `"type":"response.completed"`))
	ingressID := resp.Header.Get("X-Client-Request-ID")
	detail, events := f.billingAudit(t, ingressID, dropped)
	require.Empty(t, f.upstream.errorsSnapshot())
	attempts := f.upstream.requestsFor("billing-retry")
	require.Equal(t, 2, len(attempts))
	require.Equal(t, attempts[0].accountID, attempts[1].accountID)
	require.NotNil(t, detail)
	require.Equal(t, http.StatusOK, detail.FinalRequestStatus)
	require.Equal(t, http.StatusServiceUnavailable, detail.StatusCode)
	require.Empty(t, detail.BillingChecks)
	observed := 0
	for _, ev := range events {
		if d := ev.Billing; d != nil {
			observed++
			require.Equal(t, attempts[0].accountID, ev.AccountID)
			require.Equal(t, http.StatusServiceUnavailable, ev.UpstreamStatusCode)
			require.Equal(t, "overload", d.Terminal)
			require.Equal(t, "absent", d.UsageSource)
			require.Equal(t, "skip_estimate", d.Decision)
			require.Equal(t, "not_submitted", d.Outcome)
			require.Equal(t, 1, d.Turn)
			require.Equal(t, 1, d.Attempt)
			require.Empty(t, d.UsageRequestIDSHA256, "failed attempts must not claim a later debit")
		}
	}
	require.Equal(t, 1, observed)
	requestID := "client:" + ingressID
	require.Eventually(t, func() bool {
		var matched int
		err := f.store.db.QueryRow(`SELECT count(*) FROM usage_logs l JOIN usage_billing_dedup d USING(api_key_id,request_id)
    JOIN billing_attempt_outbox o ON o.api_key_id=l.api_key_id AND o.command->>'request_id'=l.request_id
    WHERE l.api_key_id=$1 AND l.request_id=$2 AND (l.subscription_id IS NOT NULL)=$3
    AND o.status='succeeded' AND o.apply_result->>'applied'='true'`, key.ID, requestID, subscription).Scan(&matched)
		return err == nil && matched == 1
	}, 8*time.Second, 20*time.Millisecond)
	rows := f.rows(t, key.ID)
	require.Equal(t, paid+1, len(rows))
	row := rows[paid]
	require.Equal(t, requestID, row.requestID)
	require.Equal(t, "request_billing-retry", row.upstreamID)
	require.Equal(t, 100, row.input)
	require.Equal(t, 20, row.output)
	require.InDelta(t, 0.00091, row.actual, 1e-9)
	f.checkBillingRecoveryBalance(t, subscription, cost+0.00091)
	t.Logf("attempts=%d recovered_status=%d failed_attempts=%d charged_rows=%d", len(attempts), detail.FinalRequestStatus, observed, len(rows)-paid)
}
