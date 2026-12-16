//go:build unit

package openai_ws_v2

import (
	"context"
	"testing"
	"time"

	coderws "github.com/coder/websocket"
	"github.com/stretchr/testify/require"
)

func TestRelayMeteredTerminalWithoutID(t *testing.T) {
	const created = `{"type":"response.created","response":{"id":"resp_live","model":"first"}}`
	const progress = `{"type":"response.in_progress","usage":{"input_tokens":3,"output_tokens":2}}`
	const bare = `{"type":"error","usage":{"input_tokens":13},"error":{"message":"overloaded"}}`
	const terminal = `{"type":"response.completed","response":{"model":"actual","service_tier":"priority","usage":{"input_tokens":3,"output_tokens":2}}}`
	const done = `{"type":"response.done","usage":{"input_tokens":3,"output_tokens":2}}`
	for _, tc := range []struct {
		name      string
		frames    []string
		event, id string
		ignored   int
	}{
		{"standalone", []string{terminal}, "response.completed", "", 0},
		{"active", []string{created, terminal}, "response.completed", "resp_live", 0},
		{"done", []string{done}, "response.done", "", 0},
		{"incomplete", []string{progress, `{"type":"response.incomplete"}`}, "response.incomplete", "", 0},
		{"cancelled", []string{created, progress, `{"type":"response.cancelled","usage":{"input_tokens":0,"output_tokens":0}}`}, "response.cancelled", "resp_live", 0},
		{"canceled", []string{progress, `{"type":"response.canceled","usage":"invalid"}`}, "response.canceled", "", 0},
		{"held_error", []string{bare, terminal}, "response.completed", "", 0},
		{"held_error_active", []string{created, bare, terminal}, "response.completed", "resp_live", 0},
		{"held_error_response_id", []string{created, bare, `{"type":"response.completed","response_id":"resp_live","usage":{"input_tokens":3,"output_tokens":2}}`}, "response.completed", "resp_live", 0},
		{"duplicate", []string{terminal, terminal, done}, "response.completed", "", 2},
		{"duplicate_late_id", []string{terminal, `{"type":"response.done","response":{"id":"resp_late","usage":{"input_tokens":3,"output_tokens":2}}}`}, "response.completed", "", 1},
		{"duplicate_active", []string{created, terminal, `{"type":"response.done","response":{"id":"resp_live","usage":{"input_tokens":3,"output_tokens":2}}}`, done}, "response.completed", "resp_live", 2},
		{"unmetered", []string{`{"type":"response.completed"}`}, "", "", 0},
		{"unmetered_active", []string{created, `{"type":"response.completed"}`}, "", "", 0},
		{"unmetered_zero", []string{`{"type":"response.done","usage":{"input_tokens":0,"output_tokens":0}}`}, "", "", 0},
		{"unmetered_invalid", []string{`{"type":"response.done","usage":{"input_tokens":3,"output_tokens":"bad"}}`}, "", "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var frames []passthroughTestFrame
			for _, data := range tc.frames {
				frames = append(frames, passthroughTestFrame{msgType: coderws.MessageText, payload: []byte(data)})
			}
			client := newPassthroughTestFrameConn(nil, false)
			var turns []RelayTurnResult
			var observations []string
			now := time.Unix(120, 0)
			start := now.Add(-2 * time.Second)
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			res, exit := Relay(ctx, client, newPassthroughTestFrameConn(frames, true), []byte(`{"type":"response.create","model":"requested","input":[]}`), RelayOptions{
				Now:                func() time.Time { return now },
				FirstTurnStartedAt: start,
				OnTurnEvent:        func(_ string, data []byte) { observations = append(observations, string(data)) },
				OnTurnComplete:     func(turn RelayTurnResult) { turns = append(turns, turn) },
			})
			require.Nil(t, exit)
			require.Nil(t, res.InterruptedTurn)
			require.Equal(t, frames, client.Writes())
			require.Equal(t, tc.frames[:len(tc.frames)-tc.ignored], observations)
			if tc.event == "" {
				require.Empty(t, turns)
				require.Equal(t, Usage{}, res.Usage)
				return
			}
			require.Len(t, turns, 1)
			require.Equal(t, tc.event, turns[0].TerminalEventType)
			require.Equal(t, tc.event, res.TerminalEventType)
			require.Equal(t, tc.id, turns[0].RequestID)
			require.Equal(t, tc.id, res.RequestID)
			require.Equal(t, "requested", turns[0].RequestModel)
			require.Equal(t, Usage{InputTokens: 3, OutputTokens: 2}, turns[0].Usage)
			require.Equal(t, turns[0].Usage, res.Usage)
			require.Equal(t, start, turns[0].StartedAt)
			require.Equal(t, 2*time.Second, turns[0].Duration)
			if tc.frames[len(tc.frames)-1-tc.ignored] == terminal {
				require.Equal(t, "actual", turns[0].ResponseModel)
				require.Equal(t, "priority", turns[0].ResponseServiceTier)
				require.Equal(t, tc.id != "", turns[0].ResponseModelConflict)
			}
		})
	}
}

func TestRelayMeteredTerminalIgnoredSparseFramePreservesBareFailure(t *testing.T) {
	upstream := newPassthroughTestFrameConn([]passthroughTestFrame{
		{msgType: coderws.MessageText, payload: []byte(`{"type":"error","error":{"message":"overloaded"}}`)},
		{msgType: coderws.MessageText, payload: []byte(`{"type":"response.completed"}`)},
	}, true)
	var turns []RelayTurnResult
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	res, exit := Relay(ctx, newPassthroughTestFrameConn(nil, false), upstream, []byte(`{"type":"response.create","model":"requested"}`), RelayOptions{
		OnTurnComplete: func(turn RelayTurnResult) { turns = append(turns, turn) },
	})
	require.Nil(t, exit)
	require.Len(t, turns, 1)
	require.Equal(t, "error", turns[0].TerminalEventType)
	require.Equal(t, Usage{}, res.Usage)
	require.Nil(t, res.InterruptedTurn)
}

type meteredRelayWriteBarrier struct {
	*passthroughTestFrameConn
	accepted chan struct{}
}

func (b *meteredRelayWriteBarrier) WriteFrame(ctx context.Context, typ coderws.MessageType, payload []byte) error {
	if err := b.passthroughTestFrameConn.WriteFrame(ctx, typ, payload); err != nil {
		return err
	}
	if len(b.Writes()) > 1 {
		b.accepted <- struct{}{}
	}
	return nil
}

func TestRelayMeteredTerminalImmediateNextTurn(t *testing.T) {
	const anonymous = `{"type":"response.completed","usage":{"input_tokens":3,"output_tokens":2}}`
	upstream := &meteredRelayWriteBarrier{
		passthroughTestFrameConn: newPassthroughTestFrameConn([]passthroughTestFrame{
			{msgType: coderws.MessageText, payload: []byte(`{"type":"response.created","response":{"id":"resp_first"}}`)},
			{msgType: coderws.MessageText, payload: []byte(`{"type":"response.completed","response":{"id":"resp_first","usage":{"input_tokens":7,"output_tokens":1}}}`)},
			{msgType: coderws.MessageText, payload: []byte(anonymous)},
			{msgType: coderws.MessageText, payload: []byte(anonymous)},
		}, true),
		accepted: make(chan struct{}, 2),
	}
	client := newPassthroughTestFrameConn(nil, false)
	var turns []RelayTurnResult
	var previouslyWrote []bool
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	res, exit := Relay(ctx, client, upstream, []byte(`{"type":"response.create","model":"first"}`), RelayOptions{
		StartClientAfterFirstDownstream: true,
		OnTurnComplete:                  func(turn RelayTurnResult) { turns = append(turns, turn) },
		BeforeWriteClient: func(_ coderws.MessageType, _ []byte, wrote bool) error {
			previouslyWrote = append(previouslyWrote, wrote)
			return nil
		},
		AfterClientWrite: func(_ coderws.MessageType, _ []byte, err error) {
			n := len(previouslyWrote)
			if err != nil || n < 2 || n > 3 {
				return
			}
			// The lifecycle lock was just released. Force the next create to
			// reach the upstream before the previous write callback returns.
			create := []string{`{"type":"response.create","model":"second"}`, `{"type":"response.create","model":"third"}`}[n-2]
			select {
			case client.readCh <- passthroughTestFrame{msgType: coderws.MessageText, payload: []byte(create)}:
			case <-ctx.Done():
				return
			}
			select {
			case <-upstream.accepted:
			case <-ctx.Done():
			}
		},
	})
	require.Nil(t, exit)
	require.NoError(t, ctx.Err())
	require.Len(t, upstream.Writes(), 3)
	require.Equal(t, []bool{false, true, false, false}, previouslyWrote)
	require.Len(t, turns, 3)
	require.Equal(t, "resp_first", turns[0].RequestID)
	require.Equal(t, "second", turns[1].RequestModel)
	require.Equal(t, "third", turns[2].RequestModel)
	for _, turn := range turns[1:] {
		require.Empty(t, turn.RequestID)
		require.Equal(t, Usage{InputTokens: 3, OutputTokens: 2}, turn.Usage)
		require.False(t, turn.StartedAt.IsZero())
	}
	require.Empty(t, res.RequestID)
	require.Nil(t, res.InterruptedTurn)
	require.Equal(t, Usage{InputTokens: 13, OutputTokens: 5}, res.Usage)
}
