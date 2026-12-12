//go:build unit

package service

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

const (
	wsMissingReasoningObject = "{\"type\":\"invalid_request_error\",\"message\":\"Item with id 'rs_resp_chatcmpl-synthetic' not found. Items are not persisted when `store` is set to false.\"}"
	wsMissingReasoningBare   = `{"type":"error","status":404,"error":` + wsMissingReasoningObject + `}`
	wsMissingReasoningUsage  = `{"input_tokens":17,"output_tokens":3}`
	wsMissingReasoningInline = `{"type":"reasoning","id":"rs_resp_chatcmpl-synthetic","status":"completed","summary":[],"encrypted_content":"opaque-history"}`
	wsMissingReasoningRef    = `{"type":"item_reference","id":"rs_resp_chatcmpl-synthetic"}`
)

// The provider keeps the socket open after an error. Do not settle the
// request by waiting for the normal inference timeout or for the peer to close.
type wsMissingReasoningHeldConn struct {
	*openAIWSCaptureConn
}

func (conn *wsMissingReasoningHeldConn) ReadMessage(ctx context.Context) ([]byte, error) {
	conn.mu.Lock()
	hasEvent := len(conn.events) > 0
	conn.mu.Unlock()
	if hasEvent {
		return conn.openAIWSCaptureConn.ReadMessage(ctx)
	}
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestOpenAIWSMissingReasoningBareErrorDeadline(t *testing.T) {
	svc, account, upstream := httpBridgeFixture(t, "http://127.0.0.1:1")
	svc.cfg.Gateway.OpenAIWS.ReadTimeoutSeconds = 900
	conn := &wsMissingReasoningHeldConn{&openAIWSCaptureConn{events: [][]byte{[]byte(wsMissingReasoningBare)}}}
	svc.openaiWSPool.setClientDialerForTest(&openAIWSSingleConnDialer{conn: conn})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	c, rec := httpBridgeContext("ws-missing-reasoning-deadline")
	SetOpenAIHTTPResponseOwner(c, 7, 123)
	c.Request = c.Request.WithContext(ctx)
	c.Request.URL.Path = "/responses"
	started := time.Now()
	result, err := svc.Forward(ctx, c, account, autoContinuationBody(true, wsMissingReasoningRef))
	elapsed := time.Since(started)
	require.Error(t, err)
	require.Nil(t, result)
	require.NoError(t, ctx.Err())
	require.GreaterOrEqual(t, elapsed, 1800*time.Millisecond)
	require.Less(t, elapsed, 3*time.Second)
	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Contains(t, rec.Header().Get("Content-Type"), "application/json")
	require.Equal(t, http.StatusNotFound, c.GetInt(OpsUpstreamStatusCodeKey))
	require.Equal(t, "invalid_request_error", gjson.Get(rec.Body.String(), "error.type").String())
	require.Equal(t, "continuation_context_missing", gjson.Get(rec.Body.String(), "error.code").String())
	require.Equal(t, "input", gjson.Get(rec.Body.String(), "error.param").String())
	require.NotContains(t, rec.Body.String(), "rs_resp_chatcmpl-synthetic")
	require.Len(t, conn.writes, 1)
	require.Zero(t, upstream.callCount)
}

func TestOpenAIWSMissingReasoningDeadlineCannotBeRenewed(t *testing.T) {
	svc, account, upstream := httpBridgeFixture(t, "http://127.0.0.1:1")
	svc.cfg.Gateway.OpenAIWS.ReadTimeoutSeconds = 900
	svc.cfg.Gateway.OpenAIMissingReasoningRecoveryEnabled = true
	conn := &oauthContractSchemaSettlementConn{openAIWSCaptureConn: &openAIWSCaptureConn{
		events:     [][]byte{[]byte(wsMissingReasoningBare), []byte(wsMissingReasoningBare), []byte(`{"type":"response.in_progress","response":{"id":"resp_pending"}}`)},
		readDelays: []time.Duration{0, 125 * time.Millisecond, 125 * time.Millisecond},
	}}
	svc.openaiWSPool.setClientDialerForTest(&openAIWSSingleConnDialer{conn: conn})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	c, rec := httpBridgeContext("ws-missing-reasoning-absolute")
	SetOpenAIHTTPResponseOwner(c, 7, 123)
	c.Request = c.Request.WithContext(ctx)
	result, err := svc.Forward(ctx, c, account, autoContinuationBody(false, wsMissingReasoningInline))
	require.ErrorIs(t, err, openAIMissingReasoningError())
	require.Nil(t, result)
	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Len(t, conn.observedDeadlines, 3)
	// Each transport read wraps its remaining budget in a new context.
	// Allow scheduler jitter, but never a fresh two seconds on each event.
	require.WithinDuration(t, conn.observedDeadlines[0], conn.observedDeadlines[2], 80*time.Millisecond)
	require.Len(t, conn.writes, 1)
	require.Zero(t, upstream.callCount)
}

func TestOpenAIWSMissingReasoningSettlesWithoutReplay(t *testing.T) {
	bare := []byte(wsMissingReasoningBare)
	failed := []byte(oauthReliabilityContractFailed(wsMissingReasoningObject, ""))
	metered := []byte(oauthReliabilityContractFailed(wsMissingReasoningObject, wsMissingReasoningUsage))
	sparse := []byte(`{"type":"response.failed","response":{"id":"resp_contract_failed","status":"failed","error":null,"usage":` + wsMissingReasoningUsage + `}}`)
	flat := []byte(strings.Replace(wsMissingReasoningObject, `"type":"invalid_request_error"`, `"type":"error","code":"item_not_found","status":404`, 1))
	progress := []byte(`{"type":"response.in_progress","response":{"id":"resp_contract_failed","usage":` + wsMissingReasoningUsage + `}}`)
	zero := []byte(`{"type":"response.in_progress","response":{"id":"resp_contract_failed","usage":{"input_tokens":0,"output_tokens":0}}}`)
	tool := []byte(`{"type":"response.output_item.added","item":` + autoContinuationCall + `}`)
	for _, tc := range []struct {
		name                     string
		events                   [][]byte
		prewarm, metered, stream bool
	}{
		{name: "terminal_usage", events: [][]byte{bare, metered}, metered: true, stream: true},
		{name: "terminal_without_bare_error", events: [][]byte{metered}, metered: true},
		{name: "concatenated_frame", events: [][]byte{[]byte(wsMissingReasoningBare + string(metered))}, metered: true},
		{name: "bare_eof", events: [][]byte{bare}},
		{name: "trailing_document", events: [][]byte{[]byte(string(failed) + `{"type":"ping"}`)}},
		{name: "heartbeat_does_not_commit", events: [][]byte{bare, []byte(`{"type":"ping"}`)}, stream: true},
		{name: "flat_bare_eof", events: [][]byte{flat}},
		{name: "conflicting_ids", events: [][]byte{[]byte(strings.Replace(wsMissingReasoningBare, "synthetic", "another", 1)), failed}},
		{name: "conflicting_bare_frames", events: [][]byte{bare, []byte(`{"type":"error","status":503,"error":{"type":"server_error","message":"temporary"}}`), failed}},
		{name: "bare_then_sparse_terminal", events: [][]byte{bare, sparse}, metered: true},
		{name: "prewarm_sparse_terminal", events: [][]byte{bare, sparse}, prewarm: true, metered: true},
		{name: "usage_before_eof", events: [][]byte{bare, progress}, metered: true},
		{name: "usage_before_sparse_terminal", events: [][]byte{progress, bare, failed}, metered: true},
		{name: "usage_before_malformed_frame", events: [][]byte{progress, bare, []byte(`{"type":`)}, metered: true},
		{name: "explicit_zero_usage", events: [][]byte{zero, failed}},
		{name: "hidden_tool", events: [][]byte{tool, failed}},
		{name: "prewarm_eof", events: [][]byte{bare}, prewarm: true},
		{name: "prewarm_concatenated_frame", events: [][]byte{[]byte(wsMissingReasoningBare + string(metered))}, prewarm: true, metered: true, stream: true},
		{name: "prewarm_rejection", events: [][]byte{failed}, prewarm: true},
		{name: "prewarm_terminal_usage", events: [][]byte{bare, metered}, prewarm: true, metered: true, stream: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, account, upstream := httpBridgeFixture(t, "http://127.0.0.1:1")
			svc.cfg.Gateway.OpenAIWS.PrewarmGenerateEnabled = tc.prewarm
			svc.cfg.Gateway.OpenAIMissingReasoningRecoveryEnabled = true
			svc.cfg.Gateway.LogUpstreamErrorBody = true
			conn := &openAIWSCaptureConn{events: tc.events}
			dialer := &openAIWSQueueDialer{conns: []openAIWSClientConn{conn}}
			svc.openaiWSPool.setClientDialerForTest(dialer)
			c, rec := httpBridgeContext("ws-missing-reasoning-" + tc.name)
			SetOpenAIHTTPResponseOwner(c, 7, 123)
			c.Request.Header.Set("User-Agent", "synthetic-missing-reasoning")
			result, err := svc.Forward(c.Request.Context(), c, account, autoContinuationBody(tc.stream, wsMissingReasoningInline))
			require.ErrorIs(t, err, openAIMissingReasoningError())
			require.Equal(t, http.StatusBadRequest, rec.Code)
			require.Contains(t, rec.Header().Get("Content-Type"), "application/json")
			require.JSONEq(t, string(openAIMissingReasoningErrorBody()), rec.Body.String())
			require.True(t, IsResponseCommitted(c))
			wantStatus := http.StatusBadRequest
			for _, frame := range tc.events {
				if gjson.GetBytes(frame, "status").Int() == http.StatusNotFound {
					wantStatus = http.StatusNotFound
				}
			}
			require.Equal(t, wantStatus, c.GetInt(OpsUpstreamStatusCodeKey))
			ops, marshalErr := json.Marshal(c.Keys[OpsUpstreamErrorsKey])
			require.NoError(t, marshalErr)
			require.NotContains(t, string(ops), "rs_resp_chatcmpl-synthetic")
			require.Len(t, conn.writes, 1)
			if tc.prewarm {
				require.Equal(t, false, conn.writes[0]["generate"])
			}
			require.Equal(t, 1, dialer.DialCount())
			require.Zero(t, upstream.callCount)
			if !tc.metered {
				require.Nil(t, result)
				return
			}
			require.NotNil(t, result)
			require.Equal(t, "resp_contract_failed", result.ResponseID)
			require.Equal(t, "response.failed", result.UpstreamTerminalEvent)
			require.Equal(t, 17, result.Usage.InputTokens)
			require.Equal(t, 3, result.Usage.OutputTokens)
		})
	}
}

func TestOpenAIWSMissingReasoningSuccessTakesPrecedence(t *testing.T) {
	svc, account, upstream := httpBridgeFixture(t, "http://127.0.0.1:1")
	svc.cfg.Gateway.OpenAIMissingReasoningRecoveryEnabled = true
	conn := &openAIWSCaptureConn{events: [][]byte{
		[]byte(wsMissingReasoningBare), autoContinuationEvent("resp_success", autoContinuationAnswer),
	}}
	svc.openaiWSPool.setClientDialerForTest(&openAIWSSingleConnDialer{conn: conn})
	c, rec := httpBridgeContext("ws-missing-reasoning-success")
	SetOpenAIHTTPResponseOwner(c, 7, 123)
	result, err := svc.Forward(c.Request.Context(), c, account, autoContinuationBody(true, wsMissingReasoningInline))
	require.NoError(t, err)
	require.NotNil(t, result)
	require.Equal(t, 100, result.Usage.InputTokens)
	require.Equal(t, "resp_success", result.ResponseID)
	require.Equal(t, http.StatusOK, rec.Code)
	require.Contains(t, rec.Body.String(), "response.completed")
	require.NotContains(t, rec.Body.String(), "rs_resp_chatcmpl-synthetic")
	require.NotContains(t, rec.Body.String(), "response.failed")
	require.Len(t, conn.writes, 1)
	require.Zero(t, upstream.callCount)
}

func TestOpenAIWSMissingReasoningCommittedStreamSingleTerminal(t *testing.T) {
	svc, account, upstream := httpBridgeFixture(t, "http://127.0.0.1:1")
	svc.cfg.Gateway.OpenAIMissingReasoningRecoveryEnabled = true
	conn := &openAIWSCaptureConn{events: [][]byte{
		[]byte(`{"type":"response.created","response":{"id":"resp_contract_failed","status":"in_progress"}}`),
		[]byte(`{"type":"response.output_text.delta","delta":"partial"}`),
		[]byte(strings.TrimSuffix(wsMissingReasoningBare, "}") + `,"usage":` + wsMissingReasoningUsage + `}`),
		[]byte(oauthReliabilityContractFailed(wsMissingReasoningObject, `{"input_tokens":0,"output_tokens":0}`)),
	}}
	svc.openaiWSPool.setClientDialerForTest(&openAIWSSingleConnDialer{conn: conn})
	c, rec := httpBridgeContext("ws-missing-reasoning-committed")
	SetOpenAIHTTPResponseOwner(c, 7, 123)
	result, err := svc.Forward(c.Request.Context(), c, account, autoContinuationBody(true, wsMissingReasoningInline))
	require.ErrorIs(t, err, openAIMissingReasoningError())
	require.NotNil(t, result)
	require.Equal(t, 17, result.Usage.InputTokens)
	require.Equal(t, 3, result.Usage.OutputTokens)
	require.Equal(t, http.StatusOK, rec.Code)
	require.True(t, IsResponseCommitted(c))
	require.Contains(t, rec.Header().Get("Content-Type"), "text/event-stream")
	require.Contains(t, rec.Body.String(), "partial")
	require.NotContains(t, rec.Body.String(), "rs_resp_chatcmpl-synthetic")
	require.NotContains(t, rec.Body.String(), `"type":"error"`)
	require.Equal(t, 1, strings.Count(rec.Body.String(), `"type":"response.failed"`))
	require.Equal(t, 1, strings.Count(rec.Body.String(), "continuation_context_missing"))
	var terminal []byte
	forEachOpenAISSEFrame(rec.Body.String(), func(_ string, event []byte) { terminal = event })
	require.Equal(t, "response.failed", gjson.GetBytes(terminal, "type").Str)
	require.Equal(t, "resp_contract_failed", gjson.GetBytes(terminal, "response.id").Str)
	require.Equal(t, "continuation_context_missing", gjson.GetBytes(terminal, "response.error.code").Str)
	require.JSONEq(t, wsMissingReasoningUsage, gjson.GetBytes(terminal, "response.usage").Raw)
	require.Equal(t, http.StatusNotFound, c.GetInt(OpsUpstreamStatusCodeKey))
	streamErr, ok := GetOpsStreamError(c)
	require.True(t, ok)
	require.Equal(t, http.StatusBadRequest, streamErr.IntendedStatus)
	require.Len(t, conn.writes, 1)
	require.Zero(t, upstream.callCount)
}

func TestOpenAIWSMissingReasoningRepairsOnlyRealTerminal(t *testing.T) {
	svc, account, upstream := httpBridgeFixture(t, "http://127.0.0.1:1")
	svc.cfg.Gateway.OpenAIMissingReasoningRecoveryEnabled = true
	first := &openAIWSCaptureConn{events: [][]byte{
		[]byte(wsMissingReasoningBare), []byte(oauthReliabilityContractFailed(wsMissingReasoningObject, "")),
	}}
	second := &openAIWSCaptureConn{events: [][]byte{autoContinuationEvent("resp_repaired", autoContinuationAnswer)}}
	dialer := &openAIWSQueueDialer{conns: []openAIWSClientConn{first, second}}
	svc.openaiWSPool.setClientDialerForTest(dialer)
	c, rec := httpBridgeContext("ws-missing-reasoning-repaired")
	SetOpenAIHTTPResponseOwner(c, 7, 123)
	result, err := svc.Forward(c.Request.Context(), c, account, autoContinuationBody(true, wsMissingReasoningInline))
	require.NoError(t, err)
	require.NotNil(t, result)
	require.Equal(t, "resp_repaired", result.ResponseID)
	require.Equal(t, http.StatusOK, rec.Code)
	require.NotContains(t, rec.Body.String(), "response.failed")
	require.NotContains(t, rec.Body.String(), "continuation_context_missing")
	require.Equal(t, 2, dialer.DialCount())
	require.Len(t, first.writes, 1)
	require.Len(t, second.writes, 1)
	initial, marshalErr := json.Marshal(first.writes[0]["input"])
	require.NoError(t, marshalErr)
	repaired, marshalErr := json.Marshal(second.writes[0]["input"])
	require.NoError(t, marshalErr)
	require.Contains(t, string(initial), "rs_resp_chatcmpl-synthetic")
	require.NotContains(t, string(repaired), "rs_resp_chatcmpl-synthetic")
	require.Contains(t, string(repaired), "opaque-history")
	require.Zero(t, upstream.callCount)
}

// Cancel the HTTP client during the outstanding read, after the gateway
// consumed the bare error and before the provider sends its usage.
type wsMissingReasoningCancelBeforeTerminalConn struct {
	*openAIWSCaptureConn
	cancel context.CancelFunc
}

func (conn *wsMissingReasoningCancelBeforeTerminalConn) ReadMessage(ctx context.Context) ([]byte, error) {
	conn.mu.Lock()
	last := len(conn.events) == 1
	conn.mu.Unlock()
	if last {
		conn.cancel()
	}
	return conn.openAIWSCaptureConn.ReadMessage(ctx)
}

func TestOpenAIWSMissingReasoningCanceledBeforeUsage(t *testing.T) {
	for _, tc := range []struct {
		name    string
		created bool
	}{
		{"without_response_id", false},
		{"with_response_id", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, account, upstream := httpBridgeFixture(t, "http://127.0.0.1:1")
			svc.cfg.Gateway.OpenAIMissingReasoningRecoveryEnabled = true
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			conn := &wsMissingReasoningCancelBeforeTerminalConn{
				openAIWSCaptureConn: &openAIWSCaptureConn{},
				cancel:              cancel,
			}
			if tc.created {
				conn.events = append(conn.events, []byte(`{"type":"response.created","response":{"id":"resp_contract_failed"}}`))
				conn.readDelays = append(conn.readDelays, 0)
			}
			conn.events = append(conn.events, []byte(wsMissingReasoningBare), []byte(oauthReliabilityContractFailed(wsMissingReasoningObject, wsMissingReasoningUsage)))
			conn.readDelays = append(conn.readDelays, 0, 40*time.Millisecond)
			svc.openaiWSPool.setClientDialerForTest(&openAIWSSingleConnDialer{conn: conn})
			c, _ := httpBridgeContext("ws-missing-reasoning-cancel-" + tc.name)
			SetOpenAIHTTPResponseOwner(c, 7, 123)
			c.Request = c.Request.WithContext(ctx)
			result, err := svc.Forward(ctx, c, account, autoContinuationBody(true, wsMissingReasoningInline))
			require.ErrorIs(t, err, context.Canceled)
			require.NotNil(t, result)
			require.True(t, result.ClientDisconnect)
			require.Equal(t, "resp_contract_failed", result.ResponseID)
			require.Equal(t, "response.failed", result.UpstreamTerminalEvent)
			require.Equal(t, 17, result.Usage.InputTokens)
			require.Equal(t, 3, result.Usage.OutputTokens)
			require.False(t, c.Writer.Written())
			require.Nil(t, c.Keys[OpsUpstreamErrorsKey])
			require.Len(t, conn.writes, 1)
			require.Zero(t, upstream.callCount)
		})
	}
}

func TestOpenAIWSMissingReasoningCanceledAfterUsage(t *testing.T) {
	svc, account, upstream := httpBridgeFixture(t, "http://127.0.0.1:1")
	svc.cfg.Gateway.OpenAIMissingReasoningRecoveryEnabled = true
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	conn := &oauthContractSchemaSettlementConn{cancel: cancel, openAIWSCaptureConn: &openAIWSCaptureConn{events: [][]byte{
		[]byte(wsMissingReasoningBare),
		[]byte(`{"type":"response.in_progress","response":{"id":"resp_pending","usage":` + wsMissingReasoningUsage + `}}`),
		[]byte(wsMissingReasoningBare),
	}}}
	svc.openaiWSPool.setClientDialerForTest(&openAIWSSingleConnDialer{conn: conn})
	c, _ := httpBridgeContext("ws-missing-reasoning-canceled")
	SetOpenAIHTTPResponseOwner(c, 7, 123)
	c.Request = c.Request.WithContext(ctx)
	result, err := svc.Forward(ctx, c, account, autoContinuationBody(true, wsMissingReasoningInline))
	require.ErrorIs(t, err, context.Canceled)
	require.NotNil(t, result)
	require.Equal(t, 17, result.Usage.InputTokens)
	require.Equal(t, 3, result.Usage.OutputTokens)
	require.False(t, c.Writer.Written())
	require.Nil(t, c.Keys[OpsUpstreamErrorsKey])
	require.Len(t, conn.writes, 1)
	require.Zero(t, upstream.callCount)
}

func TestOpenAIWSMissingReasoningNoReplayAfterDelta(t *testing.T) {
	svc, account, upstream := httpBridgeFixture(t, "http://127.0.0.1:1")
	svc.cfg.Gateway.OpenAIMissingReasoningRecoveryEnabled = true
	svc.cfg.Gateway.OpenAIWS.PrewarmGenerateEnabled = true
	conn := &openAIWSCaptureConn{events: [][]byte{
		[]byte(`{"type":"response.completed","response":{"id":"resp_warm","status":"completed","output":[]}}`),
		[]byte(oauthReliabilityContractFailed(wsMissingReasoningObject, "")),
	}}
	svc.openaiWSPool.setClientDialerForTest(&openAIWSSingleConnDialer{conn: conn})
	c, rec := httpBridgeContext("ws-missing-reasoning-delta")
	SetOpenAIHTTPResponseOwner(c, 7, 123)
	c.Request.Header.Set("User-Agent", "synthetic-missing-reasoning")
	result, err := svc.Forward(c.Request.Context(), c, account, autoContinuationBody(false, wsMissingReasoningInline))
	require.ErrorIs(t, err, openAIMissingReasoningError())
	require.Nil(t, result)
	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Len(t, conn.writes, 2)
	require.Equal(t, false, conn.writes[0]["generate"])
	require.Equal(t, "resp_warm", conn.writes[1]["previous_response_id"])
	require.True(t, c.GetBool("openai_ws_auto_incremental"))
	require.False(t, c.GetBool("openai_ws_auto_incremental_replay"))
	require.Zero(t, upstream.callCount)
}

func TestOpenAIWSMissingReasoningRetainOnlyMetering(t *testing.T) {
	previous := []byte(`{"type":"error","usage":` + wsMissingReasoningUsage + `,"tool_usage":{"web_search":{"num_requests":2}},"body":"omit-history","error":{"message":"omit-error"}}`)
	zero := `{"input_tokens":0,"output_tokens":0}`
	next := []byte(`{"type":"error","usage":` + zero + `}`)
	held := openAIRetainMissingReasoningUsage(previous, next)
	require.JSONEq(t, wsMissingReasoningUsage, gjson.GetBytes(held, "usage").Raw)
	require.NotContains(t, string(held), "omit-")
	terminal := openAIRetainMissingReasoningUsage(held, []byte(`{"type":"response.failed","response":{"usage":`+zero+`,"tool_usage":{}}}`))
	require.JSONEq(t, wsMissingReasoningUsage, gjson.GetBytes(terminal, "response.usage").Raw)
	require.Equal(t, int64(2), gjson.GetBytes(terminal, "response.tool_usage.web_search.num_requests").Int())
	final := openAIRetainMissingReasoningUsage(terminal, []byte(`{"type":"response.failed","response":{"usage":{"input_tokens":25},"tool_usage":{"web_search":{"num_requests":3}}}}`))
	require.Equal(t, int64(25), gjson.GetBytes(final, "response.usage.input_tokens").Int())
	require.Equal(t, int64(3), gjson.GetBytes(final, "response.tool_usage.web_search.num_requests").Int())
	explicitZero := openAIRetainMissingReasoningUsage(next, []byte(`{"type":"response.failed","response":{"status":"failed"}}`))
	require.JSONEq(t, zero, gjson.GetBytes(explicitZero, "response.usage").Raw)
}

func TestOpenAIWSMissingReasoningSparseExcludesOtherFailures(t *testing.T) {
	for _, frame := range []string{
		`{"type":"response.failed","status":401,"response":{"status":"failed"}}`,
		`{"type":"response.failed","response":{"status":"failed","status_code":403}}`,
		`{"type":"response.failed","status_code":429,"response":{"status":"failed"}}`,
		`{"type":"response.failed","status":503,"response":{"status":"failed"}}`,
		`{"type":"response.failed","response":{"status":"completed"}}`,
		`{"type":"response.failed","response":{"status":"failed","error":{"message":"other failure"}}}`,
		`{"type":"response.failed","response":{"status":"failed"}`,
	} {
		require.False(t, openAIWSSparseMissingReasoningFailure("response.failed", []byte(frame)), frame)
	}
}
