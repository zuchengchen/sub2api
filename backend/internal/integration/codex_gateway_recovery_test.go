//go:build integration && embed

package integration

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/timezone"
	"github.com/coder/websocket"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestOpenAIWSEdgeGatewayRecovery(t *testing.T) {
	require.NoError(t, timezone.Init("UTC"))
	gin.SetMode(gin.TestMode)
	for _, mode := range []string{"ctx_pool", "passthrough"} {
		t.Run(mode, func(t *testing.T) {
			store := newCodexIntegrationStore(t)
			upstream := newCodexIntegrationUpstream(t)
			var denied atomic.Int64
			var block atomic.Bool
			block.Store(true)
			upstream.faults = &codexIntegrationFaults{handshake: func(w http.ResponseWriter, r *http.Request) bool {
				if !block.Load() {
					time.Sleep(80 * time.Millisecond)
					return false
				}
				denied.Add(1)
				w.Header().Set("Server", "cloudflare")
				w.Header().Set("CF-Ray", "9abbccddeeff0011-SEA")
				w.Header().Set("Content-Type", "text/plain")
				w.WriteHeader(http.StatusForbidden)
				return true
			}}
			f := newCodexIntegrationGateway(t, store, upstream, mode)
			// The client always upgrades. Only an upstream handshake is denied.
			exercise := func(user, index int, expectReject, expectBridge bool) {
				t.Helper()
				key := f.keys[user]
				label := fmt.Sprintf("%s-user-%d-turn-%d", mode, user, index)
				ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
				defer cancel()
				start := time.Now()
				ws, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(f.server.URL, "http")+"/v1/responses", &websocket.DialOptions{HTTPHeader: codexIntegrationHeaders(key.Key)})
				require.NoError(t, err)
				defer ws.CloseNow()
				require.NoError(t, ws.Write(ctx, websocket.MessageText, codexIntegrationPayload(label, true)))
				var events []string
				for {
					_, data, readErr := ws.Read(ctx)
					if expectReject {
						require.Equal(t, websocket.StatusTryAgainLater, websocket.CloseStatus(readErr), "%v", readErr)
						require.ErrorContains(t, readErr, "retry")
						require.Empty(t, upstream.requestsFor(label))
						t.Logf("mode=%s user=%d turn=%d close=%d executions=0", mode, user, index, websocket.CloseStatus(readErr))
						return
					}
					require.NoError(t, readErr)
					name := gjson.GetBytes(data, "type").String()
					events = append(events, name)
					require.LessOrEqual(t, len(events), 2)
					if name != "response.completed" {
						continue
					}
					first := time.Since(start).Microseconds()
					require.Positive(t, first)
					require.Equal(t, []string{"response.created", "response.completed"}, events)
					require.Equal(t, "resp_"+label, gjson.GetBytes(data, "response.id").String())
					require.Equal(t, "OK", gjson.GetBytes(data, "response.output.0.content.0.text").String())
					_ = ws.Close(websocket.StatusNormalClosure, "complete")
					records := upstream.requestsFor(label)
					require.Len(t, records, 1)
					require.Equal(t, !expectBridge, records[0].websocket)
					require.Equal(t, f.accounts[0].ID, records[0].accountID)
					require.Equal(t, label, gjson.GetBytes(records[0].body, "input.0.content.0.text").String())
					f.expected[key.ID]++
					f.waitRows(t, key.ID, f.expected[key.ID])
					t.Logf("mode=%s user=%d turn=%d bridge=%t executions=1 first_output_us=%d", mode, user, index, expectBridge, first)
					return
				}
			}
			exercise(0, 0, true, false)
			require.Equal(t, int64(1), denied.Load())
			exercise(0, 1, false, true)
			exercise(0, 2, false, true)
			require.Equal(t, int64(2), denied.Load())
			// A healthy peer sharing the same upstream account still dials normally.
			block.Store(false)
			exercise(1, 0, false, false)
			require.Empty(t, upstream.errorsSnapshot())
			f.testLedgerAndSlots(t)
			t.Logf("denied=%d", denied.Load())
		})
	}
}

func TestOpenAIOverloadGatewayRecovery(t *testing.T) {
	require.NoError(t, timezone.Init("UTC"))
	gin.SetMode(gin.TestMode)
	store := newCodexIntegrationStore(t)
	upstream := newCodexIntegrationUpstream(t)
	var sent atomic.Int64
	upstream.faults = &codexIntegrationFaults{http: func(w http.ResponseWriter, r codexIntegrationRequest) bool {
		if r.marker == "http-overload-peer" {
			time.Sleep(80 * time.Millisecond)
		}
		if r.marker != "http-overload-recovery" || !sent.CompareAndSwap(0, time.Now().UnixNano()) {
			return false
		}
		w.Header().Set("Retry-After-Ms", "100")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(w, `{"error":{"code":"server_is_overloaded","type":"service_unavailable_error","message":"Our servers are currently overloaded."}}`)
		return true
	}}
	f := newCodexIntegrationGateway(t, store, upstream, "http")
	start := time.Now()
	resp, err := f.post(t.Context(), f.keys[0].Key, "http-overload-recovery", "/v1/responses")
	require.NoError(t, err)
	payload, err := io.ReadAll(resp.Body)
	elapsed := time.Since(start)
	require.NoError(t, resp.Body.Close())
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, 1, strings.Count(string(payload), `"type":"response.completed"`))
	require.Contains(t, string(payload), `"text":"OK"`)
	attempts := upstream.requestsFor("http-overload-recovery")
	require.Len(t, attempts, 2)
	require.Equal(t, f.accounts[0].ID, attempts[0].accountID)
	require.Equal(t, attempts[0].accountID, attempts[1].accountID)
	require.Positive(t, sent.Load())
	require.GreaterOrEqual(t, time.Since(time.Unix(0, sent.Load())), 100*time.Millisecond)
	f.expected[f.keys[0].ID]++
	f.waitRows(t, f.keys[0].ID, 1)
	start = time.Now()
	resp, err = f.post(t.Context(), f.keys[1].Key, "http-overload-peer", "/v1/responses")
	require.NoError(t, err)
	payload, err = io.ReadAll(resp.Body)
	peerElapsed := time.Since(start)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, 1, strings.Count(string(payload), `"type":"response.completed"`))
	require.Contains(t, string(payload), `"text":"OK"`)
	f.expected[f.keys[1].ID]++
	f.waitRows(t, f.keys[1].ID, 1)
	t.Logf("peer=1 first_output_us=%d", peerElapsed.Microseconds())
	require.Len(t, upstream.requestsFor("http-overload-peer"), 1)
	require.Empty(t, upstream.errorsSnapshot())
	f.testLedgerAndSlots(t)
	t.Logf("attempts=%d recovered=1 first_output_us=%d peer=1", len(attempts), elapsed.Microseconds())
}
