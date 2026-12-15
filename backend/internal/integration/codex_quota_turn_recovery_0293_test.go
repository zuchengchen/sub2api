//go:build integration && embed

package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/timezone"
	"github.com/Wei-Shaw/sub2api/internal/repository"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/coder/websocket"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// Spend both temporary retries on the first turn, then let a different
// scheduler writer park its account before the next response.create. Quota
// preflight happens before the usual slot acquisition hook on long-lived WS.
// A portable root must still get all three business writes on the new account.
// An explicit response anchor must never reach either account in this state.
func TestCodexOAuthQuotaAfterTemporaryRetriesOnOpenSocket(t *testing.T) {
	require.NoError(t, timezone.Init("UTC"))
	gin.SetMode(gin.TestMode)
	for _, mode := range []string{"ctx_pool", "passthrough"} {
		for _, bound := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/bound=%t", mode, bound), func(t *testing.T) {
				store := newCodexIntegrationStore(t)
				upstream := newCodexIntegrationUpstream(t)
				first, second := mode+"-quota-recovered", mode+"-quota-new"
				var hintMu sync.Mutex
				retryAt := make(map[string]time.Time)
				upstream.faults = &codexIntegrationFaults{handshake: func(w http.ResponseWriter, r *http.Request) bool {
					ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
					if err != nil {
						upstream.recordError("quota recovery handshake failed")
						return true
					}
					defer ws.CloseNow()
					ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
					defer cancel()
					for {
						kind, body, err := ws.Read(ctx)
						if err != nil {
							return true
						}
						event, ok := upstream.capture(r, body, true)
						if !ok || kind != websocket.MessageText || gjson.GetBytes(body, "type").String() != "response.create" || gjson.GetBytes(body, "generate").Type == gjson.False || (event.marker != first && event.marker != second) {
							upstream.recordError("expected an independent WS business turn")
							return true
						}
						now := time.Now()
						hintMu.Lock()
						tooEarly := now.Before(retryAt[event.marker])
						retryAt[event.marker] = now.Add(100 * time.Millisecond)
						hintMu.Unlock()
						if tooEarly {
							upstream.recordError("retried before the provider deadline")
						}
						if len(upstream.requestsFor(event.marker)) < 3 {
							// The provider rejects the attempt before sending a response ID,
							// usage, tool activity or any output. Never expose this frame on success.
							err = ws.Write(ctx, websocket.MessageText, []byte(`{"type":"error","error":{"type":"rate_limit_error","code":"rate_limit_exceeded","message":"synthetic transient limit","headers":{"retry-after-ms":"100"}}}`))
							if err != nil {
								upstream.recordError("could not deliver synthetic transient error")
							}
							return true
						}
						for _, frame := range []map[string]any{codexIntegrationCreated(event.marker), codexIntegrationCompleted(event.marker)} {
							data, _ := json.Marshal(frame)
							if err := ws.Write(ctx, websocket.MessageText, data); err != nil {
								upstream.recordError("could not deliver recovered WS response")
								return true
							}
						}
					}
				}}
				f := newCodexIntegrationGateway(t, store, upstream, mode, false)
				ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
				defer cancel()
				socket, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(f.server.URL, "http")+"/v1/responses", &websocket.DialOptions{HTTPHeader: codexIntegrationHeaders(f.failoverKey.Key)})
				require.NoError(t, err)
				defer socket.CloseNow()
				recovered := func(marker string, body []byte) int64 {
					t.Helper()
					require.True(t, service.OpenAIContinuationMaySwitchAccount(body))
					require.NoError(t, socket.Write(ctx, websocket.MessageText, body))
					for _, want := range []string{"response.created", "response.completed"} {
						_, raw, err := socket.Read(ctx)
						require.NoError(t, err)
						require.Equal(t, want, gjson.GetBytes(raw, "type").String())
						require.Equal(t, "resp_"+marker, gjson.GetBytes(raw, "response.id").String())
					}
					seen := upstream.requestsFor(marker)
					require.Len(t, seen, 3, "two rejected writes followed by one successful execution")
					for _, event := range seen {
						require.True(t, event.websocket)
						require.Equal(t, seen[0].accountID, event.accountID, "a temporary rejection can retry on the same account")
						require.False(t, gjson.GetBytes(event.body, "previous_response_id").Exists())
					}
					f.expected[f.failoverKey.ID]++
					return seen[0].accountID
				}
				owner := recovered(first, codexIntegrationPayload(first, true))
				// Use the real quota repository and scheduler snapshot, without touching
				// the live gateway's local cooldown map. This models a replica observing
				// hard quota after the original business request succeeded.
				cache := repository.NewSchedulerCache(store.redis)
				peer := repository.NewAccountRepository(store.ent, store.db, cache)
				writer, ok := peer.(interface {
					SetOpenAIQuotaCooldown(context.Context, int64, time.Time, bool, *time.Time) (bool, error)
				})
				require.True(t, ok)
				until := time.Now().UTC().Add(2 * time.Hour).Truncate(time.Second)
				changed, err := writer.SetOpenAIQuotaCooldown(ctx, owner, until, false, nil)
				require.NoError(t, err)
				require.True(t, changed)
				require.Eventually(t, func() bool {
					a, err := cache.GetAccount(ctx, owner)
					return err == nil && a != nil && a.RateLimitResetAt != nil && a.RateLimitResetAt.Unix() == until.Unix() && a.Extra[service.OpenAIQuotaCooldownExtraKey] != nil
				}, 5*time.Second, 25*time.Millisecond, "preflight must see the replicated hard quota")
				next := codexIntegrationPayload(second, true)
				if bound {
					next, err = sjson.SetBytes(next, "previous_response_id", "resp_"+first)
					require.NoError(t, err)
					require.False(t, service.OpenAIContinuationMaySwitchAccount(next))
					require.NoError(t, socket.Write(ctx, websocket.MessageText, next))
					_, _, err = socket.Read(ctx)
					require.Equal(t, websocket.StatusTryAgainLater, websocket.CloseStatus(err), "%v", err)
					require.ErrorContains(t, err, "Start a new conversation")
					require.ErrorContains(t, err, until.Format(time.RFC3339))
					require.Empty(t, upstream.requestsFor(second))
				} else {
					replacement := recovered(second, next)
					require.NotEqual(t, owner, replacement)
					require.NoError(t, socket.Close(websocket.StatusNormalClosure, "done"))
				}
				f.testLedgerAndSlots(t)
				require.Empty(t, upstream.errorsSnapshot())
				require.Equal(t, 3*f.expected[f.failoverKey.ID], upstream.requestCount(), "no unobserved warmup or replay")
				require.Len(t, upstream.requestsFor(first), 3, "a later failover must never resend the first request")
				t.Logf("mode=%s bound=%t first_writes=3 second_writes=%d settlements=%d", mode, bound, len(upstream.requestsFor(second)), f.expected[f.failoverKey.ID])
			})
		}
	}
}
