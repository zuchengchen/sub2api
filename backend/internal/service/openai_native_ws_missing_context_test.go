//go:build unit

package service

import (
	"context"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	coderws "github.com/coder/websocket"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

const (
	nativeWSMissingContextError = "{\"type\":\"invalid_request_error\",\"code\":\"item_not_found\",\"param\":\"input\",\"message\":\"Item with id 'rs_resp_chatcmpl-secret' not found. Items are not persisted when `store` is set to false. Try again with `store` set to true, or remove this item from your input.\"}"
	nativeWSMissingContextBare  = `{"type":"error","status":404,"error":` + nativeWSMissingContextError + `}`
	nativeWSMissingContextUsage = `{"input_tokens":11,"output_tokens":2}`
)

func requireNativeWSMissingContext(t *testing.T, wire []byte, event string, err error) {
	t.Helper()
	require.True(t, IsOpenAIMissingReasoningError(err), "%v", err)
	var failover *UpstreamFailoverError
	require.NotErrorAs(t, err, &failover)
	var closeErr *OpenAIWSClientCloseError
	require.ErrorAs(t, err, &closeErr)
	require.Equal(t, coderws.StatusNormalClosure, closeErr.StatusCode())
	require.Equal(t, event, gjson.GetBytes(wire, "type").String())
	require.NotContains(t, string(wire), "rs_resp_chatcmpl-secret")
	require.NotContains(t, string(wire), "Items are not persisted")
	root := "error."
	if event == "response.failed" {
		root = "response.error."
	} else {
		require.EqualValues(t, 400, gjson.GetBytes(wire, "status").Int())
	}
	require.Equal(t, "continuation_context_missing", gjson.GetBytes(wire, root+"code").String())
	require.Equal(t, "input", gjson.GetBytes(wire, root+"param").String())
	require.Equal(t, "invalid_request_error", gjson.GetBytes(wire, root+"type").String())
	require.Equal(t, openAIMissingReasoningMessage, gjson.GetBytes(wire, root+"message").String())
}

func TestOpenAINativeWSMissingContext(t *testing.T) {
	for _, mode := range []string{OpenAIWSIngressModeCtxPool, OpenAIWSIngressModePassthrough} {
		for _, tc := range []struct {
			name     string
			terminal string
			event    string
		}{
			{"paired_with_usage", oauthReliabilityContractFailed(nativeWSMissingContextError, nativeWSMissingContextUsage), "response.failed"},
			{"bare_then_EOF", "", "error"},
			{"tool_then_bare", "", "response.failed"},
			{"input_only", `{"type":"response.failed","response":{"status":"failed","error":` + nativeWSMissingContextError + `,"usage":{"input_tokens":11}}}`, "response.failed"},
		} {
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
				defer cancel()
				account := passthroughLifecycleAccount()
				account.Extra["openai_apikey_responses_websockets_v2_mode"] = mode
				account.Extra["openai_passthrough"] = mode == OpenAIWSIngressModePassthrough
				repo := newOpenAIModelUnavailableAccountRepo(account)
				upstream := newStagedPassthroughConn()
				cfg := passthroughLifecycleConfig()
				cfg.Gateway.OpenAIWS.MaxConnsPerAccount = 1
				svc := newPassthroughLifecycleService(cfg, upstream)
				svc.accountRepo = repo
				pool := newOpenAIWSConnPool(cfg)
				pool.setClientDialerForTest(&stagedPassthroughDialer{conn: &openAIWSModelTurnConn{upstream}})
				defer pool.Close()
				svc.openaiWSPool = pool

				var results []*OpenAIForwardResult
				var turnErrors []error
				var ops *gin.Context
				server, serverErr := startPassthroughLifecycleServerWithHooks(t, ctx, svc, account, func(c *gin.Context) *OpenAIWSIngressHooks {
					ops = c
					return &OpenAIWSIngressHooks{
						AfterTurn: func(_ int, result *OpenAIForwardResult, err error) {
							results = append(results, result)
							turnErrors = append(turnErrors, err)
						},
					}
				})
				defer server.Close()
				client := dialPassthroughLifecycleClient(t, server)
				defer client.CloseNow()
				requirePassthroughUpstreamWrite(t, upstream, 2*time.Second)
				if tc.name == "tool_then_bare" {
					upstream.Send(`{"type":"response.output_item.added","item":` + autoContinuationCall + `}`)
					tool, err := readPassthroughLifecycleFrame(t, client, 2*time.Second)
					require.NoError(t, err)
					require.Equal(t, "response.output_item.added", gjson.GetBytes(tool, "type").String())
				}
				if tc.name != "input_only" {
					upstream.Send(nativeWSMissingContextBare)
				}
				if tc.terminal == "" {
					upstream.Fail(io.EOF)
				} else {
					upstream.Send(tc.terminal)
				}
				frame, err := readPassthroughLifecycleFrame(t, client, 3*time.Second)
				require.NoError(t, err)
				second, readErr := readPassthroughLifecycleFrame(t, client, 2*time.Second)
				require.Error(t, readErr, "duplicate WS frame: %s", second)
				if mode == OpenAIWSIngressModePassthrough {
					require.Equal(t, coderws.StatusNormalClosure, coderws.CloseStatus(readErr))
				}
				select {
				case err = <-serverErr:
					requireNativeWSMissingContext(t, frame, tc.event, err)
				case <-ctx.Done():
					t.Fatal("native WS did not settle the rejected turn")
				}
				require.Len(t, turnErrors, 1)
				require.True(t, IsOpenAIMissingReasoningError(turnErrors[0]))
				require.Len(t, results, 1)
				if tc.terminal != "" {
					require.NotNil(t, results[0])
					require.Equal(t, "response.failed", results[0].UpstreamTerminalEvent)
					require.Equal(t, 11, results[0].Usage.InputTokens)
					if tc.name == "input_only" {
						require.Zero(t, results[0].Usage.OutputTokens)
						require.Empty(t, results[0].RequestID)
						require.Empty(t, results[0].ResponseID)
					} else {
						require.Equal(t, 2, results[0].Usage.OutputTokens)
					}
					require.EqualValues(t, 11, gjson.GetBytes(frame, "response.usage.input_tokens").Int())
				} else if results[0] != nil {
					require.False(t, openAIUsageHasTokens(&results[0].Usage))
				}
				failure, ok := GetOpsStreamError(ops)
				require.True(t, ok)
				require.Equal(t, http.StatusBadRequest, failure.IntendedStatus)
				if tc.name == "input_only" {
					require.Equal(t, http.StatusBadRequest, failure.UpstreamStatus)
				} else {
					require.Equal(t, http.StatusNotFound, failure.UpstreamStatus)
				}
				require.Equal(t, openAIMissingReasoningMessage, failure.UpstreamMessage)
				require.Equal(t, "continuation_context_missing", failure.Code)
				require.Empty(t, upstream.writes)
				require.Empty(t, repo.attempts)
				require.True(t, repo.accounts[0].IsSchedulable())
				require.Empty(t, svc.httpUpstream.(*httpUpstreamRecorder).requests)
			})
		}
	}
}

func TestOpenAINativeWSMissingContextHTTPBridge(t *testing.T) {
	metered := `{"type":"error","error":` + nativeWSMissingContextError + `,"usage":` + nativeWSMissingContextUsage + `}`
	for _, tc := range []struct {
		name     string
		response *http.Response
		event    string
	}{
		{"HTTP_404", newOpenAIRejectedFieldTestResponse(404, `{"error":`+nativeWSMissingContextError+`}`), "error"},
		{"HTTP_400_metered", newOpenAIRejectedFieldTestResponse(400, metered), "response.failed"},
		{"SSE_bare", oauthReliabilityContractSSE(nativeWSMissingContextBare), "error"},
		{"SSE_paired", oauthReliabilityContractSSE(nativeWSMissingContextBare, oauthReliabilityContractFailed(nativeWSMissingContextError, nativeWSMissingContextUsage)), "response.failed"},
		{"SSE_sparse_terminal", oauthReliabilityContractSSE(metered, oauthReliabilityContractFailed(nativeWSMissingContextError, `{"input_tokens":0,"output_tokens":0}`)), "response.failed"},
		{"SSE_usage_only", oauthReliabilityContractSSE(nativeWSMissingContextBare, `{"type":"response.failed","response":{"id":"resp_contract_failed","status":"failed","usage":`+nativeWSMissingContextUsage+`}}`), "response.failed"},
		{"SSE_superseded", oauthReliabilityContractSSE(nativeWSMissingContextBare, `{"type":"response.completed","response":{"id":"resp_ok","status":"completed","output":[]}}`), "response.completed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			account := newOpenAIOAuthNamespaceTestAccount()
			repo := newOpenAIModelUnavailableAccountRepo(account)
			attempts := 0
			upstream := &openAIRecoveryUpstream{do: func(req *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
				attempts++
				tc.response.Request = req
				return tc.response, nil
			}}
			svc := &OpenAIGatewayService{cfg: &config.Config{}, accountRepo: repo, httpUpstream: upstream}
			c, _ := newOpenAIUpstreamErrorTestContext(t)
			payload := []byte(`{"type":"response.create","model":"gpt-5.1","instructions":"test","input":"hi"}`)
			var frames [][]byte
			result, err := svc.proxyOpenAIWSHTTPBridgeTurn(t.Context(), c, account, account.GetOpenAIAccessToken(), payload, len(payload), "gpt-5.1", "", "", "", "", 1, nil, func(b []byte) error {
				frames = append(frames, b)
				return nil
			})
			require.Equal(t, 1, attempts)
			require.Len(t, frames, 1)
			require.Empty(t, repo.attempts)
			require.True(t, repo.accounts[0].IsSchedulable())
			if tc.event == "response.completed" {
				require.NoError(t, err)
				require.Equal(t, tc.event, gjson.GetBytes(frames[0], "type").String())
				_, exists := GetOpsStreamError(c)
				require.False(t, exists)
				return
			}
			requireNativeWSMissingContext(t, frames[0], tc.event, err)
			failure, ok := GetOpsStreamError(c)
			require.True(t, ok)
			require.Equal(t, http.StatusBadRequest, failure.IntendedStatus)
			if tc.event == "response.failed" {
				require.NotNil(t, result)
				require.True(t, result.OpenAIWSMode)
				require.Equal(t, 11, result.Usage.InputTokens)
				require.Equal(t, 2, result.Usage.OutputTokens)
				require.EqualValues(t, 11, gjson.GetBytes(frames[0], "response.usage.input_tokens").Int())
			}
		})
	}
}

func TestOpenAINativeWSMissingContextPassthroughSettlement(t *testing.T) {
	success := `{"type":"response.completed","response":{"id":"resp_completed","status":"completed","output":[]}}`
	another := oauthReliabilityContractFailed(`{"type":"invalid_request_error","code":"unsupported_parameter","param":"truncation","message":"Unsupported parameter: truncation."}`, "")
	for _, tc := range []struct {
		name   string
		frame  string
		active bool
		hold   bool
	}{
		{"superseded_by_success", success, true, true},
		{"superseded_by_other_failure", another, true, true},
		{"unrelated_failure", another, true, false},
		{"superseded_by_bare_auth", `{"type":"error","status":401,"error":{"code":"invalid_api_key"}}`, true, true},
		{"outside_a_turn", nativeWSMissingContextBare, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upstream := newStagedPassthroughConn()
			filter := &openAINativeWSMissingContextConn{
				openAIWSPassthroughFirstOutputFrameConn: &openAIWSPassthroughFirstOutputFrameConn{inner: upstream},
				activeModel:                             func() (string, bool) { return "gpt-5.1", tc.active },
			}
			if tc.hold {
				upstream.Send(nativeWSMissingContextBare)
			}
			upstream.Send(tc.frame)
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			_, frame, err := filter.ReadFrame(ctx)
			require.NoError(t, err)
			require.Equal(t, tc.frame, string(frame))
			require.False(t, filter.rejected)
			require.Nil(t, filter.pending.raw)
			require.Equal(t, tc.hold, filter.pending.seen)
		})
	}
}

func TestOpenAINativeWSMissingContextDeadline(t *testing.T) {
	upstream := newStagedPassthroughConn()
	filter := &openAINativeWSMissingContextConn{
		openAIWSPassthroughFirstOutputFrameConn: &openAIWSPassthroughFirstOutputFrameConn{inner: upstream},
		activeModel:                             func() (string, bool) { return "gpt-5.1", true },
		responseID:                              "resp_in_progress",
		started:                                 true,
	}
	require.True(t, filter.pending.observe("error", []byte(nativeWSMissingContextBare)))
	// Shorten the first deadline. Repeated errors cannot start a new window.
	deadline := time.Now().Add(50 * time.Millisecond)
	filter.pending.deadline = deadline
	upstream.Send(nativeWSMissingContextBare)
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	_, frame, err := filter.ReadFrame(ctx)
	require.NoError(t, err)
	require.NoError(t, ctx.Err())
	require.Equal(t, deadline, filter.pending.deadline)
	require.Equal(t, "resp_in_progress", gjson.GetBytes(frame, "response.id").String())
	_, second, err := filter.ReadFrame(ctx)
	require.Empty(t, second)
	requireNativeWSMissingContext(t, frame, "response.failed", err)
}

// Signal once the first (bare error) read has been consumed and the reader
// is waiting for the authoritative terminal. No sleeps or server timing races.
type nativeWSMissingContextReadGate struct {
	*openAIWSModelTurnConn
	reads   int
	waiting chan struct{}
}

func (g *nativeWSMissingContextReadGate) ReadFrame(ctx context.Context) (coderws.MessageType, []byte, error) {
	g.reads++
	if g.reads == 2 {
		close(g.waiting)
	}
	return g.stagedPassthroughConn.ReadFrame(ctx)
}

func (g *nativeWSMissingContextReadGate) ReadMessage(ctx context.Context) ([]byte, error) {
	_, payload, err := g.ReadFrame(ctx)
	return payload, err
}

func TestOpenAINativeWSMissingContextCancellation(t *testing.T) {
	const metered = `{"type":"error","status":404,"error":` + nativeWSMissingContextError + `,"usage":{"input_tokens":9}}`
	for _, tc := range []struct {
		name   string
		cause  error
		status coderws.StatusCode
	}{
		{"canceled", context.Canceled, coderws.StatusGoingAway},
		{"lease_lost", ErrOpenAIWSIngressLeaseLost, coderws.StatusTryAgainLater},
	} {
		for _, mode := range []string{OpenAIWSIngressModePassthrough, OpenAIWSIngressModeCtxPool, OpenAIWSIngressModeHTTPBridge} {
			t.Run(tc.name+"/"+mode, func(t *testing.T) {
				ctx, cancel := context.WithCancelCause(t.Context())
				defer cancel(context.Canceled)
				var ops *gin.Context
				var result *OpenAIForwardResult
				var err error
				if mode == OpenAIWSIngressModeHTTPBridge {
					account := newOpenAIOAuthNamespaceTestAccount()
					reader, writer := io.Pipe()
					defer reader.Close()
					go func() {
						defer writer.Close()
						_, _ = io.WriteString(writer, "data: "+metered+"\n\n")
						cancel(tc.cause)
					}()
					upstream := &openAIRecoveryUpstream{do: func(req *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
						return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"text/event-stream"}}, Body: reader, Request: req}, nil
					}}
					svc := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream}
					ops, _ = newOpenAIUpstreamErrorTestContext(t)
					payload := []byte(`{"type":"response.create","model":"gpt-5.1","instructions":"test","input":"hi"}`)
					result, err = svc.proxyOpenAIWSHTTPBridgeTurn(ctx, ops, account, account.GetOpenAIAccessToken(), payload, len(payload), "gpt-5.1", "", "", "", "", 1, nil, func([]byte) error {
						t.Error("a canceled bridge must not emit an in-band failure")
						return nil
					})
				} else {
					account := passthroughLifecycleAccount()
					account.Extra["openai_apikey_responses_websockets_v2_mode"] = mode
					account.Extra["openai_passthrough"] = mode == OpenAIWSIngressModePassthrough
					cfg := passthroughLifecycleConfig()
					cfg.Gateway.OpenAIWS.MaxConnsPerAccount = 1
					upstream := newStagedPassthroughConn()
					gate := &nativeWSMissingContextReadGate{openAIWSModelTurnConn: &openAIWSModelTurnConn{upstream}, waiting: make(chan struct{})}
					dialer := &stagedPassthroughDialer{conn: gate}
					svc := newPassthroughLifecycleService(cfg, upstream)
					svc.openaiWSPassthroughDialer = dialer
					svc.openaiWSPool = newOpenAIWSConnPool(cfg)
					svc.openaiWSPool.setClientDialerForTest(dialer)
					defer svc.openaiWSPool.Close()
					count := 0
					var terminalErr error
					server, done := startPassthroughLifecycleServerWithHooks(t, ctx, svc, account, func(c *gin.Context) *OpenAIWSIngressHooks {
						ops = c
						return &OpenAIWSIngressHooks{AfterTurn: func(_ int, r *OpenAIForwardResult, e error) {
							count++
							result, terminalErr = r, e
						}}
					})
					defer server.Close()
					client := dialPassthroughLifecycleClient(t, server)
					defer client.CloseNow()
					requirePassthroughUpstreamWrite(t, upstream, 2*time.Second)
					upstream.Send(metered)
					select {
					case <-gate.waiting:
						cancel(tc.cause)
					case <-time.After(2 * time.Second):
						t.Fatal("no terminal read after a bare error")
					}
					frame, readErr := readPassthroughLifecycleFrame(t, client, 3*time.Second)
					require.Error(t, readErr, "unexpected in-band error %s", frame)
					if mode == OpenAIWSIngressModePassthrough {
						require.Equal(t, tc.status, coderws.CloseStatus(readErr))
					}
					select {
					case err = <-done:
					case <-time.After(2 * time.Second):
						t.Fatal("canceled turn did not finish")
					}
					require.Equal(t, 1, count)
					require.ErrorIs(t, terminalErr, tc.cause)
					require.Empty(t, upstream.writes)
				}
				require.ErrorIs(t, err, tc.cause)
				var closed *OpenAIWSClientCloseError
				require.ErrorAs(t, err, &closed)
				require.Equal(t, tc.status, closed.StatusCode())
				require.NotNil(t, result)
				require.Equal(t, 9, result.Usage.InputTokens)
				_, reported := GetOpsStreamError(ops)
				require.False(t, reported)
			})
		}
	}
}

func TestOpenAINativeWSMissingContextPeerCloseDrainsWithoutInterrupt(t *testing.T) {
	h := newNativeInterruptHarness(t)
	h.begin(t)
	h.upstream.events <- []byte(nativeWSMissingContextBare)
	// Receiving the progress frame confirms the error is already pending.
	h.upstream.events <- []byte(`{"type":"response.in_progress","response":{"id":"resp_interrupt"}}`)
	require.Equal(t, "response.in_progress", gjson.GetBytes(h.read(t), "type").String())
	_ = h.client.CloseNow()
	select {
	case extra := <-h.upstream.writes:
		t.Fatalf("unexpected interrupt or replay after a rejection: %s", extra)
	case <-h.outcomes:
		t.Fatal("a peer close ended settlement before terminal usage arrived")
	case <-time.After(100 * time.Millisecond):
	}
	h.upstream.events <- []byte(`{"type":"response.failed","response":{"id":"resp_interrupt","status":"failed","usage":` + nativeWSMissingContextUsage + `}}`)
	out := h.outcome(t)
	require.NotNil(t, out.result)
	require.True(t, out.result.ClientDisconnect)
	require.Equal(t, 11, out.result.Usage.InputTokens)
	require.Equal(t, 2, out.result.Usage.OutputTokens)
	require.Empty(t, h.upstream.writes)
}
