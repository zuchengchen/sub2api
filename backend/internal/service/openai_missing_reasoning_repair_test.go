package service

import (
	"bytes"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRepairOpenAIMissingReasoningItemKeepsExactHistory(t *testing.T) {
	const (
		target = `{"id":"rs_resp_chatcmpl-caseA","type":"reasoning","summary":[{"type":"summary_text","text":"keep"}],"status":"completed","content":[{"type":"reasoning_text","text":"retain native text"}],"encrypted_content":"opaque\u003d","future":{"n":9007199254740993,"weight":1.20e-008}}`
		user   = `{"role":"user","content":"continue"}`
		call   = `{"type":"function_call","id":"fc_1","call_id":"call_1","name":"lookup","arguments":"{\"key\":\"v\"}","status":"completed"}`
		output = `{"type":"function_call_output","call_id":"call_1","output":"{\"id\":\"rs_resp_chatcmpl-caseA\"}"}`
	)
	for _, tc := range []struct {
		name, body, id, remove string
	}{
		{
			"native websocket with tool history",
			`{"type":"response.create","model":"gpt-6.2-sol","store":false,"client_metadata":{"turn_id":"turn_1"},"input":[
				{"type":"message","role":"developer","content":"instructions"},
				{"type":"message","role":"user","content":[{"type":"input_text","text":"find it"}]},
				{"type":"reasoning","id":"rs_prior","summary":[],"encrypted_content":"prior"},
				` + target + `,` + call + `,` + output + `,
				{"type":"message","id":"msg_last","role":"assistant","content":[{"type":"output_text","text":"done"}]}],
				"tools":[{"type":"function","name":"lookup","parameters":{"type":"object"}}],"future":9007199254740997}`,
			"rs_resp_chatcmpl-caseA", `"id":"rs_resp_chatcmpl-caseA",`,
		},
		{
			"http with untyped user message",
			`{"store":false,"input":[{"type":"reasoning","summary":[],"encrypted_content":"opaque","id":"rs_native"},` + user + `]}`,
			"rs_native", `,"id":"rs_native"`,
		},
		{
			"escaped ID value and paired custom tool",
			`{"store":false,"input":[` + user + `,{"type":"reasoning","id":"rs_\u0074arget","encrypted_content":"opaque","summary":[],"content":null},
				{"type":"custom_tool_call","id":"ctc_a","call_id":"call_a","name":"inspect","input":"synthetic"},
				{"type":"custom_tool_call_output","id":"ctco_a","call_id":"call_a","output":[{"type":"input_text","text":"OK"}]}]}`,
			"rs_target", `"id":"rs_\u0074arget",`,
		},
		{
			"long history",
			`{"store":false,"input":[` + strings.Repeat(user+",", 270) + target + `]}`,
			"rs_resp_chatcmpl-caseA", `"id":"rs_resp_chatcmpl-caseA",`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := []byte(tc.body)
			next, changed, err := repairOpenAIMissingReasoningItem(body, tc.id, body)
			require.NoError(t, err)
			require.True(t, changed)
			require.Equal(t, strings.Replace(tc.body, tc.remove, "", 1), string(next))
			require.Equal(t, tc.body, string(body), "the rejected request must remain immutable")
			repeated, changed, err := repairOpenAIMissingReasoningItem(next, tc.id, body)
			require.NoError(t, err)
			require.False(t, changed)
			require.Nil(t, repeated)
		})
	}
}

func TestRepairOpenAIMissingReasoningItemDeclinesUnsafeRequests(t *testing.T) {
	const (
		user   = `{"role":"user","content":"continue"}`
		item   = `{"type":"reasoning","id":"rs_target","summary":[],"encrypted_content":"opaque"}`
		base   = `{"store":false,"input":[` + user + `,` + item + `]}`
		call   = `{"type":"function_call","call_id":"call_x","name":"lookup","arguments":"{}"}`
		result = `{"type":"function_call_output","call_id":"call_x","output":"done"}`
	)
	field := func(raw string) string { return "{" + raw + "," + base[1:] }
	extra := func(raw string) string { return base[:len(base)-2] + "," + raw + "]}" }
	change := func(from, to string) string { return strings.Replace(base, from, to, 1) }
	for name, body := range map[string]string{
		"absent store":               change(`"store":false,`, ""),
		"enabled store":              change("false", "true"),
		"string store":               change("false", `"false"`),
		"null store":                 change("false", "null"),
		"previous response":          field(`"previous_response_id":"resp_prior"`),
		"null previous":              field(`"previous_response_id":null`),
		"stored conversation":        field(`"conversation":{"id":"conv_prior"}`),
		"empty conversation":         field(`"conversation":""`),
		"additional body":            field(`"response":{"input":[]}`),
		"stored prompt":              field(`"prompt":{"id":"prompt_1"}`),
		"response delta":             field(`"type":"response.append"`),
		"partial input":              field(`"input_delta":[]`),
		"prewarm":                    field(`"generate":false`),
		"background":                 field(`"background":true`),
		"bad JSON":                   base[:len(base)-1],
		"duplicate store":            field(`"store":false`),
		"duplicate escaped ID":       change(`"id":"rs_target"`, `"id":"rs_target","\u0069d":"rs_other"`),
		"duplicate nested":           field(`"metadata":{"child":{"a":0,"a":1}}`),
		"ambiguous role":             change(`"role"`, `"Role":"assistant","role"`),
		"no user":                    change(user+",", ""),
		"assistant only":             change(`"user"`, `"assistant"`),
		"instructions only":          change(`"user"`, `"developer"`),
		"empty string":               change(`"continue"`, `"  \t "`),
		"empty content":              change(`"continue"`, `[]`),
		"empty array text":           change(`"continue"`, `[{"type":"input_text","text":" "}]`),
		"partial message":            change(`"continue"`, `[{"type":"input_text","text":"yes"},{"type":"input_text"}]`),
		"message using target ID":    change(item, `{"type":"message","id":"rs_target","role":"assistant","content":"text"}`),
		"reference alone":            change(item, `{"type":"item_reference","id":"rs_target"}`),
		"implicit reference":         change(item, `{"id":"rs_target"}`),
		"other reference":            extra(`{"type":"item_reference","id":"msg_other"}`),
		"reference to target":        extra(`{"type":"item_reference","id":"rs_target"}`),
		"nested reference to target": field(`"metadata":{"links":[{"item_id":"rs_\u0074arget"}]}`),
		"unknown keyed reference":    field(`"links":{"rs_target":"another"}`),
		"call identity reused":       extra(strings.ReplaceAll(call+","+result, "call_x", "rs_target")),
		"duplicate target":           extra(item),
		"wrong case ID":              change("rs_target", "rs_Target"),
		"only summary":               change(`"summary":[],"encrypted_content":"opaque"`, `"summary":[{"type":"summary_text","text":"summary"}]`),
		"no ciphertext":              change(`,"encrypted_content":"opaque"`, ""),
		"empty ciphertext":           change(`"opaque"`, `" \t"`),
		"non-string ciphertext":      change(`"opaque"`, "123"),
		"missing summary":            change(`"summary":[],`, ""),
		"invalid summary":            change(`"summary":[]`, `"summary":[{"type":"summary_text","text":3}]`),
		"unknown content":            change(`"summary":[]`, `"summary":[],"content":[{"type":"item_reference","id":"rs_other"}]`),
		"unfinished reasoning":       change(`"summary":[]`, `"summary":[],"status":"in_progress"`),
		"contradictory reasoning":    change(`"summary":[]`, `"summary":[],"call_id":"call_x"`),
		"hosted state":               change(`"summary":[]`, `"summary":[],"file_id":"remote"`),
		"other unresolved reasoning": extra(`{"type":"reasoning","id":"rs_other","summary":[{"type":"summary_text","text":"summary"}]}`),
		"unknown input":              extra(`{"type":"future_item"}`),
		"compacted history":          extra(`{"type":"compaction","encrypted_content":"opaque"}`),
		"hosted tool":                extra(`{"type":"web_search_call","id":"ws_search","status":"completed","action":{"type":"search","query":"q"}}`),
		"output without call":        extra(result),
		"call without output":        extra(call),
		"reversed pair":              extra(result + "," + call),
		"duplicate output":           extra(call + "," + result + "," + result),
		"nonmatching output":         extra(call + "," + strings.Replace(result, "call_x", "call_y", 1)),
		"wrong family":               extra(call + "," + strings.Replace(result, "function_call_output", "custom_tool_call_output", 1)),
		"named standalone output":    extra(`{"type":"function_call_output","name":"delegate","output":"done"}`),
		"over proof count":           extra(strings.Repeat(user+",", openAIContinuationProofMaxItems-2) + user),
	} {
		t.Run(name, func(t *testing.T) {
			original := []byte(body)
			next, changed, err := repairOpenAIMissingReasoningItem(original, "rs_target", original)
			require.NoError(t, err)
			require.False(t, changed)
			require.Nil(t, next)
			require.True(t, bytes.Equal([]byte(body), original))
		})
	}
	for _, id := range []string{"", "rs_", "fc_target", "msg_target", "rs_" + strings.Repeat("x", openAIContinuationProofMaxID)} {
		_, changed, err := repairOpenAIMissingReasoningItem([]byte(change("rs_target", id)), id, []byte(base))
		require.NoError(t, err)
		require.False(t, changed)
	}
}
