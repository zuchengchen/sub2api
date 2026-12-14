//go:build unit

package service

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	coderws "github.com/coder/websocket"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestOpenAIWSEdgeBillingInvalidOverloadUsage(t *testing.T) {
	for _, wire := range []string{
		`{"type":"response.failed","response":{"error":{"code":"server_is_overloaded"},"usage":{"input_tokens":12.5,"output_tokens":0}}}`,
		`{"type":"response.failed","response":{"error":{"code":"server_is_overloaded"},"usage":{"input_tokens":"12","output_tokens":0}}}`,
		`{"type":"error","error":{"code":"server_is_overloaded"},"usage":{"input_tokens":true}}`,
		`{"type":"error","error":{"code":"server_is_overloaded"},"data":{"usage":{"input_tokens":12}}}`,
		`{"type":"response.failed","response":{"error":{"code":"server_is_overloaded"},"usage":{"input_tokens":12,"input_tokens_details":{"cached_tokens":-1}}}}`,
		`{"type":"response.in_progress","response":{"usage":{"input_tokens":"12"}}}`,
	} {
		for _, initial := range []OpenAIUsage{{}, {InputTokens: 7, OutputTokens: 1}} {
			usage := initial
			require.False(t, parseOpenAIWSResponseUsageWithObservation([]byte(wire), &usage), wire)
			require.Equal(t, initial, usage)
		}
	}
	valid := []byte(`{"type":"response.failed","response":{"error":{"code":"server_is_overloaded"},"\u0075sage":{"input_tokens":12,"output_tokens":0}}}`)
	require.True(t, openAIWSMessageShouldParseUsage("response.failed", valid))
	var usage OpenAIUsage
	require.True(t, parseOpenAIWSResponseUsageWithObservation(valid, &usage))
	require.Equal(t, OpenAIUsage{InputTokens: 12}, usage)
}

func TestOpenAIWSEdgePreemptedNativeMeteredTurnSettlesOnce(t *testing.T) {
	h := newNativeInterruptHarness(t)
	h.begin(t)
	h.upstream.events <- []byte(`{"type":"response.in_progress","response":{"id":"resp_interrupt","usage":{"input_tokens":7,"output_tokens":1}}}`)
	require.Equal(t, "response.in_progress", gjson.GetBytes(h.read(t), "type").String())
	cancel := <-h.cancelControl
	cancel(errOpenAIWSSessionPreempted)
	out := h.outcome(t)
	require.ErrorIs(t, out.err, errOpenAIWSSessionPreempted)
	require.NotNil(t, out.result)
	require.True(t, out.result.ClientInterrupted)
	require.Equal(t, OpenAIUsage{InputTokens: 7, OutputTokens: 1}, out.result.Usage)
	select {
	case err := <-h.serverErr:
		require.ErrorIs(t, err, errOpenAIWSSessionPreempted)
	case <-time.After(3 * time.Second):
		t.Fatal("native preemption did not terminate")
	}
	require.Empty(t, h.outcomes)
	require.Empty(t, h.upstream.writes)
}

type preemptWSBridgeAfterBody struct {
	io.ReadCloser
	cancel context.CancelCauseFunc
}

func (p preemptWSBridgeAfterBody) Close() error {
	p.cancel(errOpenAIWSSessionPreempted)
	return p.ReadCloser.Close()
}

func TestOpenAIWSEdgePreemptedHTTPBridgeSettlesOnlyMeteredTurn(t *testing.T) {
	for _, tc := range []struct {
		name, usage string
		want        int
	}{
		{"absent", "", 0},
		{"metered", `,"usage":` + nativeWSMissingContextUsage, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, account, u, _ := nativeEdgeFixture(t, OpenAIWSIngressModeHTTPBridge)
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			control, preempt := context.WithCancelCause(ctx)
			defer preempt(context.Canceled)
			response := newOpenAIRejectedFieldTestResponse(http.StatusBadRequest, `{"type":"error","error":`+nativeWSMissingContextError+tc.usage+`}`)
			response.Body = preemptWSBridgeAfterBody{ReadCloser: response.Body, cancel: preempt}
			u.responses = []*http.Response{response}
			outcomes := make(chan nativeInterruptTestOutcome, 2)
			server, done := startPassthroughLifecycleServerWithHooks(t, control, svc, account, func(c *gin.Context) *OpenAIWSIngressHooks {
				c.Set("api_key", &APIKey{ID: 901, UserID: 902})
				return &OpenAIWSIngressHooks{ClientLifecycleContext: ctx, AfterTurn: func(_ int, result *OpenAIForwardResult, err error) {
					outcomes <- nativeInterruptTestOutcome{result, err}
				}}
			})
			defer server.Close()
			conn, _, err := coderws.Dial(ctx, "ws"+strings.TrimPrefix(server.URL, "http"), nil)
			require.NoError(t, err)
			defer conn.CloseNow()
			require.NoError(t, conn.Write(ctx, coderws.MessageText, []byte(nativeEdgeRequest)))
			select {
			case err := <-done:
				require.ErrorIs(t, err, errOpenAIWSSessionPreempted)
			case <-ctx.Done():
				t.Fatal("preempted HTTP bridge did not terminate")
			}
			require.Equal(t, 1, u.callCount)
			require.Len(t, outcomes, tc.want)
			if tc.want > 0 {
				out := <-outcomes
				require.ErrorIs(t, out.err, errOpenAIWSSessionPreempted)
				require.NotNil(t, out.result)
				require.True(t, out.result.ClientInterrupted)
				require.Equal(t, OpenAIUsage{InputTokens: 11, OutputTokens: 2}, out.result.Usage)
			}
		})
	}
}

func TestOpenAIWSEdgeAPIKeyNeverBridgesPrewarm(t *testing.T) {
	svc, account, u, dials := nativeEdgeFixture(t, OpenAIWSIngressModeHTTPBridge)
	svc.cfg.Gateway.OpenAIWS.APIKeyEnabled = true
	account.Type = AccountTypeAPIKey
	account.Credentials = map[string]any{"api_key": "sk-test"}
	account.Extra["openai_apikey_responses_websockets_v2_mode"] = OpenAIWSIngressModeHTTPBridge
	var closed *OpenAIWSClientCloseError
	require.ErrorAs(t, nativeEdgeAttempt(t, svc, account, 901, `{"type":"response.create","model":"gpt-5.5","generate":false,"input":"hello"}`), &closed)
	require.Equal(t, coderws.StatusTryAgainLater, closed.StatusCode())
	require.Zero(t, u.callCount)
	require.Zero(t, dials.Load())
}
