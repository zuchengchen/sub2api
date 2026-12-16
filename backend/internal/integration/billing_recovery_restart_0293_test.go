//go:build integration && embed

package integration

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/repository"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/coder/websocket"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// Only the disposable per-test PostgreSQL instance sees this trigger. Record
// committed apply claims, then fail the first worker just before staging its
// result in the debit transaction. Its retry must return to the durable queue.
// The same worker can never beat our restart and finish the pending row.
func (f *codexIntegrationGateway) armBillingRecoveryRestart(t *testing.T) {
	t.Helper()
	_, err := f.store.db.ExecContext(t.Context(), fmt.Sprintf(`
 CREATE TABLE billing_recovery_claims (
   outbox_id bigint NOT NULL, attempt int NOT NULL, worker text NOT NULL,
   PRIMARY KEY (outbox_id, attempt)
 );
 CREATE FUNCTION billing_recovery_restart_fault() RETURNS trigger LANGUAGE plpgsql AS $body$
 BEGIN
   IF NEW.status = 'processing' THEN
     INSERT INTO billing_recovery_claims VALUES (NEW.id, NEW.attempts, NEW.leased_by);
   ELSIF NEW.status = 'finalization_pending' AND OLD.status = 'processing'
         AND EXISTS (SELECT 1 FROM billing_recovery_claims WHERE outbox_id=OLD.id AND attempt=1 AND worker=OLD.leased_by) THEN
     RAISE EXCEPTION 'synthetic billing staging unavailable' USING ERRCODE = '55P03';
   END IF;
   RETURN NEW;
 END;
 $body$;
 CREATE TRIGGER billing_recovery_restart BEFORE UPDATE OF status ON billing_attempt_outbox
 FOR EACH ROW WHEN (NEW.api_key_id=%d) EXECUTE FUNCTION billing_recovery_restart_fault();`, f.keys[0].ID))
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := f.store.db.Exec(`DROP TRIGGER billing_recovery_restart ON billing_attempt_outbox;
    DROP FUNCTION billing_recovery_restart_fault(); DROP TABLE billing_recovery_claims;`)
		require.NoError(t, err)
	})
}

func (f *codexIntegrationGateway) restartWithPendingBilling(t *testing.T, requestID string, subscription bool, cost float64) {
	t.Helper()
	key := f.keys[0]
	require.Eventually(t, func() bool {
		var n int
		err := f.store.db.QueryRow(`SELECT count(*) FROM billing_attempt_outbox o
   JOIN billing_recovery_claims c ON c.outbox_id=o.id AND c.attempt=1
   WHERE o.api_key_id=$1 AND o.command->>'request_id'=$2 AND o.status='pending'
     AND o.attempts>=1 AND o.last_error LIKE '%synthetic billing staging unavailable%'
     AND o.apply_result IS NULL AND o.leased_by IS NULL AND o.lease_until IS NULL
     AND NOT EXISTS (SELECT 1 FROM usage_billing_dedup WHERE api_key_id=$1 AND request_id=$2)`, key.ID, requestID).Scan(&n)
		return err == nil && n == 1
	}, 8*time.Second, 20*time.Millisecond, "the transient staging failure must roll back and persist a retry")
	// No wallet, subscription, key quota or cache effect is allowed before commit.
	f.checkBillingRecoveryBalance(t, subscription, cost)
	f.upstream.faults.restart()
}

func (f *codexIntegrationGateway) assertBillingRecoveryRestart(t *testing.T, requestID string) {
	t.Helper()
	var attempts, claims, workers int
	require.NoError(t, f.store.db.QueryRow(`SELECT o.attempts, count(*),count(DISTINCT c.worker)
 FROM billing_attempt_outbox o JOIN billing_recovery_claims c ON c.outbox_id=o.id
 WHERE o.api_key_id=$1 AND o.command->>'request_id'=$2 AND o.status='succeeded'
 AND o.apply_result->>'applied'='true' AND o.last_error IS NULL
 GROUP BY o.id,o.attempts`, f.keys[0].ID, requestID).Scan(&attempts, &claims, &workers))
	require.Equal(t, 2, workers, "a different worker must reclaim the original pending command")
	require.GreaterOrEqual(t, claims, 2)
	// The finalization claim also increments attempts. It is not an apply retry.
	require.Equal(t, claims+1, attempts)
	t.Logf("rolled_back_before_restart=true apply_claims=%d workers=%d finalization_claims=1", claims, workers)
}

// Two admitted requests share a socket, a caller-provided ID and no response
// ID. The first gets two identical failed terminals before the second request
// is admitted. Each logical request must have one independent debit and audit.
func testBillingRecoveryDuplicateTerminal(t *testing.T) {
	store := newCodexIntegrationStore(t)
	upstream := newCodexIntegrationUpstream(t)
	markers := []string{"ws-billing-first", "ws-billing-second"}
	inputs := []int{37, 43}
	upstream.faults = &codexIntegrationFaults{ledger: true, handshake: func(w http.ResponseWriter, r *http.Request) bool {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			upstream.recordError("billing fixture accept failed")
			return true
		}
		defer conn.CloseNow()
		ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
		defer cancel()
		for i, marker := range markers {
			kind, body, err := conn.Read(ctx)
			if err != nil || kind != websocket.MessageText || gjson.GetBytes(body, "type").String() != "response.create" {
				upstream.recordError("expected an admitted WS request")
				return true
			}
			request, ok := upstream.capture(r, body, true)
			if !ok || request.marker != marker {
				upstream.recordError("unexpected WS billing request order")
				return true
			}
			terminal := fmt.Sprintf(`{"type":"response.failed","response":{"status":"failed","error":{"code":"server_is_overloaded","message":"Our servers are currently overloaded."},"usage":{"input_tokens":%d,"output_tokens":0}}}`, inputs[i])
			copies := 1
			if i == 0 {
				copies = 2
			}
			for range copies {
				if err := conn.Write(ctx, websocket.MessageText, []byte(terminal)); err != nil {
					upstream.recordError("billing terminal write failed")
					return true
				}
			}
		}
		if _, _, err := conn.Read(ctx); err == nil {
			upstream.recordError("unexpected replay after metered failure")
		}
		return true
	}}
	f := newCodexIntegrationGateway(t, store, upstream, "passthrough")
	key := f.keys[0]
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	headers := codexIntegrationHeaders(key.Key)
	const callerID = "caller-supplied-id"
	headers.Set("X-Client-Request-ID", callerID)
	headers.Set("X-Request-ID", callerID)
	conn, _, err := websocket.Dial(ctx, strings.Replace(f.server.URL, "http://", "ws://", 1)+"/backend-api/codex/responses", &websocket.DialOptions{HTTPHeader: headers})
	require.NoError(t, err)
	defer conn.CloseNow()
	for i, marker := range markers {
		require.NoError(t, conn.Write(ctx, websocket.MessageText, codexIntegrationPayload(marker, true)))
		for range 2 - i {
			_, data, err := conn.Read(ctx)
			require.NoError(t, err)
			require.Equal(t, "response.failed", gjson.GetBytes(data, "type").String())
			require.Equal(t, int64(inputs[i]), gjson.GetBytes(data, "response.usage.input_tokens").Int())
		}
	}
	_ = conn.Close(websocket.StatusNormalClosure, "done")
	f.drain(t)
	require.Empty(t, upstream.errorsSnapshot())
	require.Equal(t, 2, upstream.requestCount())
	require.Len(t, upstream.requestsFor(markers[0]), 1)
	require.Len(t, upstream.requestsFor(markers[1]), 1)
	require.Eventually(t, func() bool {
		var complete, dedup, audits int
		err := store.db.QueryRow(`SELECT
    (SELECT count(*) FROM billing_attempt_outbox WHERE api_key_id=$1 AND status='succeeded' AND apply_result->>'applied'='true'),
    (SELECT count(*) FROM usage_billing_dedup WHERE api_key_id=$1),
    (SELECT count(*) FROM ops_error_logs WHERE api_key_id=$1)`, key.ID).Scan(&complete, &dedup, &audits)
		return err == nil && complete == 2 && dedup == 2 && audits == 2
	}, 8*time.Second, 30*time.Millisecond, "expected one audit and one debit per admitted turn")
	rows := f.rows(t, key.ID)
	require.Len(t, rows, 2)
	var clientID string
	var connections, jobs int
	require.NoError(t, store.db.QueryRow(`SELECT min(client_request_id),count(DISTINCT client_request_id),
 (SELECT count(*) FROM billing_attempt_outbox WHERE api_key_id=$1)
 FROM ops_error_logs WHERE api_key_id=$1`, key.ID).Scan(&clientID, &connections, &jobs))
	require.Equal(t, 2, jobs)
	require.Equal(t, 1, connections)
	require.NotEmpty(t, clientID)
	require.NotEqual(t, callerID, clientID)
	ops := service.NewOpsService(repository.NewOpsRepository(store.db), nil, nil, nil, nil, nil, nil, nil, nil)
	var cost float64
	for i, n := range inputs {
		turnHash := sha256.Sum256([]byte(fmt.Sprintf("%s\x00%d", clientID, i+1)))
		id := "ws-turn:" + base64.RawURLEncoding.EncodeToString(turnHash[:])
		require.LessOrEqual(t, len(id), 64)
		digest := fmt.Sprintf("%x", sha256.Sum256([]byte(id)))
		var auditID int64
		var matches int
		require.NoError(t, store.db.QueryRow(`SELECT coalesce(min(e.id),0),count(*)
    FROM ops_error_logs e CROSS JOIN LATERAL jsonb_array_elements(e.upstream_errors) x
    WHERE e.api_key_id=$1 AND e.client_request_id=$2
      AND x->'billing'->>'usage_request_id_sha256'=$3 AND x->'billing'->>'terminal'='overload'
      AND x->'billing'->>'usage_source'='upstream' AND x->'billing'->>'decision'='metered'
      AND x->'billing'->>'outcome'='partial' AND (x->'billing'->>'turn')::int=$4
      AND x->'billing'->>'attempt'='1'`, key.ID, clientID, digest, i+1).Scan(&auditID, &matches))
		require.Equal(t, 1, matches)
		detail, err := ops.GetErrorLogByID(t.Context(), auditID)
		require.NoError(t, err)
		require.Len(t, detail.BillingChecks, 1)
		check := detail.BillingChecks[0]
		require.Equal(t, "matched", check.State)
		require.Equal(t, "succeeded", check.Outbox)
		require.Equal(t, 1, check.UsageRows)
		require.Equal(t, 1, check.DedupRows)
		var events []service.OpsUpstreamErrorEvent
		require.NoError(t, json.Unmarshal([]byte(detail.UpstreamErrors), &events))
		require.GreaterOrEqual(t, check.Event, 0)
		require.Less(t, check.Event, len(events))
		require.NotNil(t, events[check.Event].Billing)
		require.Equal(t, digest, events[check.Event].Billing.UsageRequestIDSHA256)
		found := false
		for _, row := range rows {
			if row.requestID != id {
				continue
			}
			require.False(t, found)
			found = true
			require.Equal(t, n, row.input)
			require.Zero(t, row.output)
			require.Equal(t, upstream.requestsFor(markers[i])[0].accountID, row.accountID)
			require.InDelta(t, float64(n)*1.75e-6*2, row.actual, 1e-9)
			cost += row.actual
		}
		require.True(t, found)
	}
	f.checkBillingRecoveryBalance(t, false, cost)
	t.Logf("admitted_turns=2 failed_terminals=3 matched_audits=2 settled=2 actual=%.9f", cost)
}
