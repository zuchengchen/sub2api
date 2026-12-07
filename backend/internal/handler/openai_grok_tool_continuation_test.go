//go:build unit

package handler

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestGrokResponsesToolContinuation(t *testing.T) {
	const call = `{"type":"function_call","id":"fc_lookup","call_id":"call_lookup","name":"lookup","arguments":"{}"}`
	const secondCall = `{"type":"function_call","id":"fc_read","call_id":"call_lookup","name":"read","arguments":"{}"}`
	const canonicalResult = `{"type":"function_call_output","call_id":"call_lookup","output":"found"}`
	const aliasedResult = `{"type":"function_call_output","call_id":"fc_lookup","output":"found"}`
	const pendingCall = `{"type":"function_call","call_id":"call_lookup","name":"lookup","arguments":"{}","status":"in_progress"}`
	const pendingResult = `{"type":"function_call_output","call_id":"call_lookup","output":"partial","status":"in_progress"}`
	for _, tc := range []struct {
		name   string
		input  string
		status int
	}{
		{"call ID", call + "," + canonicalResult, http.StatusOK},
		{"unique call item ID", call + "," + aliasedResult, http.StatusOK},
		{"missing call", canonicalResult, http.StatusBadRequest},
		{"unrelated call", call + `,{"type":"function_call_output","call_id":"unknown","output":"found"}`, http.StatusBadRequest},
		{"overlapping calls share ID", call + "," + secondCall + "," + canonicalResult, http.StatusBadRequest},
		{"reuse before call completes", pendingCall + "," + canonicalResult + "," + secondCall + "," + canonicalResult, http.StatusBadRequest},
		{"reuse before output completes", call + "," + pendingResult + "," + secondCall + "," + canonicalResult, http.StatusBadRequest},
		{"output before call", canonicalResult + "," + call, http.StatusBadRequest},
		{"two outputs for one call", call + "," + canonicalResult + "," + canonicalResult, http.StatusBadRequest},
		{"alias of already completed call", call + "," + canonicalResult + "," + secondCall + "," + aliasedResult, http.StatusBadRequest},
		{"alias of future call", call + `,{"type":"function_call_output","call_id":"fc_read","output":"found"},` + secondCall + "," + canonicalResult, http.StatusBadRequest},
		{"mismatched output name", call + `,{"type":"function_call_output","name":"read","call_id":"call_lookup","output":"found"}`, http.StatusBadRequest},
		{"mismatched output family", call + `,{"type":"custom_tool_call_output","call_id":"call_lookup","output":"found"}`, http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec, bodies := serveGrokResponsesToolHistory(t, service.PlatformGrok, "["+tc.input+"]", false)
			require.Equal(t, tc.status, rec.Code, rec.Body.String())
			if tc.status == http.StatusBadRequest {
				require.Equal(t, "continuation_context_missing", gjson.GetBytes(rec.Body.Bytes(), "error.code").String())
				require.Empty(t, bodies)
				return
			}
			require.Len(t, bodies, 1)
			require.JSONEq(t, `[
				{"type":"function_call","call_id":"call_lookup","name":"lookup","arguments":"{}"},
				{"type":"function_call_output","call_id":"call_lookup","output":"found"}
			]`, gjson.GetBytes(bodies[0], "input").Raw)
		})
	}
}

func TestGrokResponsesToolContinuationSeparatesReusedCallIDs(t *testing.T) {
	const history = `[
		{"type":"function_call","call_id":"call_shared","name":"read_file","arguments":"{\"path\":\"first.txt\"}"},
		{"type":"function_call_output","call_id":"call_shared","output":"first result"},
		{"type":"function_call","call_id":%q,"name":"read_file","arguments":"{\"path\":\"second.txt\"}"},
		{"type":"function_call_output","call_id":%q,"output":"second result"}
	]`
	for _, platform := range []string{service.PlatformGrok, service.PlatformComposite} {
		t.Run(platform, func(t *testing.T) {
			rec, bodies := serveGrokResponsesToolHistory(t, platform, fmt.Sprintf(history, "call_shared", "call_shared"), platform == service.PlatformGrok)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			require.Len(t, bodies, 1)
			input := gjson.GetBytes(bodies[0], "input")
			secondID := input.Get("2.call_id").String()
			require.NotEmpty(t, secondID)
			require.NotEqual(t, "call_shared", secondID)
			require.JSONEq(t, fmt.Sprintf(history, secondID, secondID), input.Raw)
		})
	}
}

func TestGrokResponsesToolContinuationPreservesHostedSearches(t *testing.T) {
	const web = `
		{"type":"web_search_call","id":"ws_history","status":"completed","action":{"type":"search","query":"example"}},
		{"type":"web_search_call","id":"ws_history","status":"completed","action":{"type":"open_page","url":"https://example.com/"}}
	`
	const custom = `
		{"type":"custom_tool_call","id":"ctc_history","call_id":%[1]q,"name":%[2]q,"input":"{\"query\":\"one\"}","status":"completed"},
		{"type":"custom_tool_call","id":"ctc_history","call_id":%[1]q,"name":%[2]q,"input":"{\"query\":\"two\"}","status":"completed"}
	`
	const local = `
		{"type":"function_call","call_id":"call_read","name":"read_file","arguments":"{\"path\":\"notes.txt\"}"},
		{"type":"function_call_output","call_id":"call_read","output":"file contents"}
	`
	for _, tc := range []struct{ name, hosted, id, outputType string }{
		{"web search", web, "ws_history", "function_call_output"},
		{"X search", fmt.Sprintf(custom, "xs_history", "x_keyword_search"), "xs_history", "custom_tool_call_output"},
		{"attachment search", fmt.Sprintf(custom, "as_history", "attachment_search"), "as_history", "custom_tool_call_output"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := "[" + tc.hosted + "," + local + "]"
			rec, bodies := serveGrokResponsesToolHistory(t, service.PlatformGrok, input, true)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			require.Len(t, bodies, 1)
			require.JSONEq(t, input, gjson.GetBytes(bodies[0], "input").Raw)

			orphan := fmt.Sprintf(`[%s,{"type":%q,"call_id":%q,"output":"orphan"}]`, tc.hosted, tc.outputType, tc.id)
			rec, bodies = serveGrokResponsesToolHistory(t, service.PlatformGrok, orphan, true)
			require.Equal(t, http.StatusBadRequest, rec.Code)
			require.Equal(t, "continuation_context_missing", gjson.GetBytes(rec.Body.Bytes(), "error.code").String())
			require.Empty(t, bodies)
		})
	}
}

func serveGrokResponsesToolHistory(t *testing.T, platform, input string, stream bool) (*httptest.ResponseRecorder, [][]byte) {
	t.Helper()
	account := service.Account{
		ID: 1, Platform: service.PlatformGrok, Type: service.AccountTypeAPIKey,
		Status: service.StatusActive, Schedulable: true, Concurrency: 1,
		Credentials: map[string]any{"api_key": "synthetic-key"},
	}
	const completed = `{"id":"resp_lookup","object":"response","model":"grok-4.6","status":"completed",` +
		`"output":[{"id":"msg_read","type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"read complete"}]}],` +
		`"usage":{"input_tokens":2,"output_tokens":1}}`
	payload, contentType := completed, "application/json"
	if stream {
		payload = `data: {"type":"response.output_text.delta","output_index":0,"item_id":"msg_read","content_index":0,"delta":"read complete"}` + "\n\n" +
			`data: {"type":"response.completed","response":` + completed + "}\n\n"
		contentType = "text/event-stream"
	}
	upstream := newAstraProCapturedUpstream(&http.Response{
		StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {contentType}},
		Body: io.NopCloser(strings.NewReader(payload)),
	})
	h := oauthReliabilityReviewContinuationHandler(t, &grokCredentialHandlerRepo{accounts: []service.Account{account}}, upstream)
	c, rec := newAstraProFailoverContext(t, fmt.Sprintf(`{"model":"grok-4.6","stream":%t,"input":%s}`, stream, input))
	key, ok := middleware.GetAPIKeyFromContext(c)
	require.True(t, ok)
	key.Group.Platform = platform
	h.Responses(c)
	if stream && rec.Code == http.StatusOK {
		require.Contains(t, rec.Header().Get("Content-Type"), "text/event-stream")
		require.Contains(t, rec.Body.String(), `"type":"response.completed"`)
		require.Contains(t, rec.Body.String(), `"delta":"read complete"`)
	}
	_, _, bodies := upstream.snapshot()
	return rec, bodies
}
