//go:build unit

package service

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	coderws "github.com/coder/websocket"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// Leave the HTTP request and admission lease live throughout. Only a real
// downstream socket read can observe the peer closing during confirmation.
func TestOpenAIWSEdgeDeferredClientLifecycle(t *testing.T) {
	for _, mode := range []string{OpenAIWSIngressModePassthrough, OpenAIWSIngressModeCtxPool} {
		for _, action := range []string{"peer_close", "bridge_followup"} {
			t.Run(mode+"/"+action, func(t *testing.T) {
				svc, account, upstream, dials := nativeEdgeFixture(t, mode)
				var failure *UpstreamFailoverError
				require.ErrorAs(t, nativeEdgeAttempt(t, svc, account, 901, nativeEdgeRequest), &failure)
				require.Equal(t, OpenAIWSEdgeForbiddenReason, failure.Reason)
				reg := svc.getOpenAIWSEdgeBackoff()
				reg.mu.Lock()
				var key openAIWSEdgeBackoffKey
				count := len(reg.entries)
				for k := range reg.entries {
					key = k
				}
				reg.mu.Unlock()
				require.Equal(t, 1, count)
				ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
				defer cancel()
				// An independent request owns the only in-flight confirmation.
				owner, blocked, wait := reg.acquireForDial(ctx, key, time.Now(), true, nil)
				require.False(t, blocked)
				require.Nil(t, wait)
				require.NotNil(t, owner)
				defer func() { owner.Finish(context.Canceled, time.Now()) }()
				require.True(t, owner.confirm)
				var settled atomic.Int32
				var relay *gin.Context
				server, done := startPassthroughLifecycleServerWithHooks(t, ctx, svc, account, func(c *gin.Context) *OpenAIWSIngressHooks {
					relay = c
					c.Set("api_key", &APIKey{ID: 901, UserID: 902})
					SetOpenAIClientTransport(c, OpenAIClientTransportWS)
					return &OpenAIWSIngressHooks{ClientLifecycleContext: ctx,
						BeforeTurn: func(int) error { return nil },
						AfterTurn: func(_ int, r *OpenAIForwardResult, err error) {
							if r != nil && err == nil {
								settled.Add(1)
							}
						},
					}
				})
				defer server.Close()
				before := (&OpsService{}).SnapshotOpenAIWSTransport().Actions
				conn, _, err := coderws.Dial(ctx, "ws"+strings.TrimPrefix(server.URL, "http"), nil)
				require.NoError(t, err)
				defer conn.CloseNow()
				require.NoError(t, conn.Write(ctx, coderws.MessageText, []byte(nativeEdgeRequest)))
				require.Eventually(t, func() bool { return openAIWSEdgeActions["native_wait"].Load() == before["native_wait"]+1 },
					time.Second, time.Millisecond, "test must reach the actual notification wait")
				if action == "peer_close" {
					require.NoError(t, conn.CloseNow())
				} else {
					// The wakeup must hand the same reader to the bridge. A second
					// real frame on this socket must not disappear or be read twice.
					owner.Finish(oauthReliabilityEdge403("<html>fixture</html>"), time.Now())
					for i, id := range []string{"resp_edge", "resp_next"} {
						if i > 0 {
							follow := `{"type":"response.create","model":"gpt-5.5","store":false,"previous_response_id":"resp_edge","input":[` + autoContinuationTool + `]}`
							require.NoError(t, conn.Write(ctx, coderws.MessageText, []byte(follow)))
						}
						_, msg, readErr := conn.Read(ctx)
						require.NoError(t, readErr)
						require.Equal(t, "response.completed", gjson.GetBytes(msg, "type").Str)
						require.Equal(t, id, gjson.GetBytes(msg, "response.id").Str)
					}
					_ = conn.Close(coderws.StatusNormalClosure, "done")
				}
				select {
				case err = <-done:
				case <-ctx.Done():
					t.Fatal("relay did not return")
				}
				require.NoError(t, ctx.Err(), "the admission context must still be live")
				after := (&OpsService{}).SnapshotOpenAIWSTransport().Actions
				require.EqualValues(t, 1, after["native_wait"]-before["native_wait"])
				require.EqualValues(t, 0, after["native_wait_timeout"]-before["native_wait_timeout"])
				require.EqualValues(t, 1, dials.Load(), "the waiting client must not open another socket")
				if action == "peer_close" {
					require.ErrorIs(t, err, context.Canceled)
					require.EqualValues(t, 1, after["native_wait_canceled"]-before["native_wait_canceled"])
					require.EqualValues(t, 0, after["native_allowed"]-before["native_allowed"])
					require.Zero(t, settled.Load())
					require.Zero(t, upstream.callCount)
				} else {
					require.NoError(t, err)
					require.EqualValues(t, 1, after["native_resumed"]-before["native_resumed"])
					require.EqualValues(t, 2, settled.Load())
					require.Equal(t, 2, upstream.callCount)
					require.Equal(t, "lookup result", gjson.GetBytes(upstream.bodies[1], `input.#(type=="function_call_output").output`).Str)
				}
				reader := relay.MustGet(openAIWSInterruptClientReaderKey).(*openAIWSInterruptClientReader)
				select {
				case <-reader.done:
				case <-ctx.Done():
					t.Fatal("connection reader leaked")
				}
				if ap, ok := svc.openaiWSPool.getAccountPool(account.ID); ok {
					ap.mu.Lock()
					creating := ap.creating
					ap.mu.Unlock()
					require.Zero(t, creating)
				}
			})
		}
	}
}
