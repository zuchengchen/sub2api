//go:build unit

package openai_ws_v2

import (
	"context"
	coderws "github.com/coder/websocket"
	"github.com/stretchr/testify/require"
	"testing"
	"time"
)

func TestBillingRecoveryRelayTurns(t *testing.T) {
	const created = `{"type":"response.created","response":{"id":"resp_one"}}`
	const overload = `{"type":"error","code":"server_is_overloaded","message":"Our servers are currently overloaded."}`
	const done = `{"type":"response.completed","response":{"id":"resp_one","usage":{"input_tokens":17,"output_tokens":3}}}`
	for _, tc := range []struct {
		name           string
		frames         []string
		event          string
		input, partial int
	}{
		{"sparse_failed", []string{created, overload, `{"type":"response.failed","response":{"usage":{"input_tokens":21}}}`}, "response.failed", 21, 0},
		{"recovery", []string{created, overload, done}, "response.completed", 17, 0},
		{"bare_eof", []string{created, overload}, "error", 0, 0},
		{"next_interrupted", []string{created, done, `{"type":"response.created","response":{"id":"resp_two"}}`, `{"type":"response.in_progress","response":{"id":"resp_two","usage":{"input_tokens":34}}}`}, "response.completed", 17, 34},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var frames []passthroughTestFrame
			for _, raw := range tc.frames {
				frames = append(frames, passthroughTestFrame{msgType: coderws.MessageText, payload: []byte(raw)})
			}
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			var turns []RelayTurnResult
			var observations []string
			result, _ := Relay(ctx, newPassthroughTestFrameConn(nil, false), newPassthroughTestFrameConn(frames, true), []byte(`{"type":"response.create","model":"gpt-5.2","input":[]}`), RelayOptions{
				OnTurnEvent:    func(_ string, data []byte) { observations = append(observations, string(data)) },
				OnTurnComplete: func(turn RelayTurnResult) { turns = append(turns, turn) },
			})
			require.Equal(t, tc.frames, observations)
			require.Len(t, turns, 1)
			require.Equal(t, "resp_one", turns[0].RequestID)
			require.Equal(t, tc.event, turns[0].TerminalEventType)
			require.Equal(t, tc.input, turns[0].Usage.InputTokens)
			require.Equal(t, tc.input, result.Usage.InputTokens)
			if tc.partial > 0 {
				require.NotNil(t, result.InterruptedTurn)
				require.Equal(t, "resp_two", result.InterruptedTurn.RequestID)
				require.Equal(t, tc.partial, result.InterruptedTurn.Usage.InputTokens)
			} else {
				require.Nil(t, result.InterruptedTurn)
			}
		})
	}
}
