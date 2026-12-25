//go:build linux

package main

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestNormalizePreservesExecutedToolSemanticMetadata(t *testing.T) {
	const beforeID = "01900000-1234-7123-8123-123456789abc"
	const afterID = "01900001-5678-7456-a456-abcdef123456"
	for _, tc := range []struct {
		name, container, key string
		before, after        any
	}{
		{"arguments duration", "arguments", "duration_ms", float64(12), float64(99)},
		{"arguments thread id", "arguments", "thread_id", beforeID, afterID},
		{"result metadata clock", "tool_result_metadata", "created_at", float64(12), float64(99)},
		{"result metadata turn id", "tool_result_metadata", "turn_id", beforeID, afterID},
		{"arguments nested envelope", "arguments", "internal_chat_message_metadata_passthrough", map[string]any{"create_time": 12}, map[string]any{"create_time": 99}},
		{"result dotted key", "tool_result_metadata", "trace.turn_id", beforeID, afterID},
		{"arguments arrays", "arguments", "items", []any{map[string]any{"duration_ms": 12}}, []any{map[string]any{"duration_ms": 99}}},
		{"result raw structured values", "tool_result_metadata", "x-codex-turn-metadata", `{"turn_id":"` + beforeID + `","turn_started_at_unix_ms":12}`, `{"turn_id":"` + afterID + `","turn_started_at_unix_ms":99}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := func(value any) string {
				b, err := json.Marshal(map[string]any{"input": []any{map[string]any{"type": "function_call_output", "call_id": "call_exact", "output": "same", "internal_chat_message_metadata_passthrough": map[string]any{"executed_tool_calls": []any{map[string]any{"name": "lookup", tc.container: map[string]any{tc.key: value}}}}}}})
				require.NoError(t, err)
				return string(b)
			}
			require.Positive(t, compareRecords(tc.name, comparisonRecord(body(tc.before)), comparisonRecord(body(tc.after)), false))
		})
	}
}

func TestNormalizeDoesNotInferTraceOwnershipFromNames(t *testing.T) {
	for _, body := range []string{
		`{"client_metadata":{"duration_ms":12}}`,
		`{"client_metadata":{"custom":{"duration_ms":12}}}`,
		`{"input":[{"internal_chat_message_metadata_passthrough":{"created_at":12}}]}`,
		`{"input":[{"internal_chat_message_metadata_passthrough":{"content_item_metadata":[{"create_time":12}]}}]}`,
		`{"other":{"internal_chat_message_metadata_passthrough":{"create_time":12}}}`,
		`{"input[].internal_chat_message_metadata_passthrough.create_time":12}`,
		`{"input":{"[]":{"internal_chat_message_metadata_passthrough":{"create_time":12}}}}`,
		`{"events":[{"event_params":{"custom":{"duration_ms":12}}}]}`,
	} {
		t.Run(body, func(t *testing.T) {
			require.Positive(t, compareRecords("unowned clock", comparisonRecord(body), comparisonRecord(strings.ReplaceAll(body, "12", "99")), false))
		})
	}
}

func TestNormalizeShallowTraceClocksAndIDsRemainDynamic(t *testing.T) {
	for _, pair := range [][2]string{
		{`{"input":[{"internal_chat_message_metadata_passthrough":{"create_time":12}}]}`, `{"input":[{"internal_chat_message_metadata_passthrough":{"create_time":99}}]}`},
		{`{"client_metadata":{"x-codex-ws-stream-request-start-ms":"12"}}`, `{"client_metadata":{"x-codex-ws-stream-request-start-ms":"99"}}`},
		{`{"events":[{"event_params":{"duration_ms":12}}]}`, `{"events":[{"event_params":{"duration_ms":99}}]}`},
		{`{"input":[{"internal_chat_message_metadata_passthrough":{"turn_id":"01900000-1234-7123-8123-123456789abc"}}]}`, `{"input":[{"internal_chat_message_metadata_passthrough":{"turn_id":"01900001-5678-7456-a456-abcdef123456"}}]}`},
	} {
		require.Zero(t, compareRecords("known shallow tracing", comparisonRecord(pair[0]), comparisonRecord(pair[1]), false))
	}
}

func TestNormalizeEmbeddedTurnMetadataPreservesNestedSemanticValues(t *testing.T) {
	body := func(id string, clock int, semantic int) string {
		// Legal multi-line JSON, with escaping, encoded inside an outer JSON string.
		embedded := "{\n\"turn_id\": " + string(mustJSON(id)) + ",\n\"turn_started_at_unix_ms\": " + string(mustJSON(clock)) + ",\n\"custom\": {\"duration_ms\": " + string(mustJSON(semantic)) + ", \"literal\": \"quoted \\\"turn_id\\\"\"}\n}"
		return string(mustJSON(map[string]any{"client_metadata": map[string]any{"x-codex-turn-metadata": embedded}}))
	}
	first := body("01900000-1234-7123-8123-123456789abc", 12, 12)
	normal := body("01900001-5678-7456-a456-abcdef123456", 99, 12)
	require.Zero(t, compareRecords("valid multiline metadata", comparisonRecord(first), comparisonRecord(normal), false))
	require.Positive(t, compareRecords("nested semantic metadata", comparisonRecord(first), comparisonRecord(body("01900001-5678-7456-a456-abcdef123456", 99, 99)), false))
}

func TestNormalizeSamplingRequestIDLinksRetriesAndSamplingSteps(t *testing.T) {
	const a, b = "ab123456-0000-4000-8000-123456789abc", "cd123456-0000-4000-9000-123456789abc"
	const x, y = "ef123456-0000-4000-a000-123456789abc", "fb123456-0000-4000-b000-123456789abc"
	for _, ws := range []bool{false, true} {
		records := func(ids ...string) map[recordKey]record {
			rows := make(map[recordKey]record)
			for i, id := range ids {
				body := map[string]any{"model": "gpt-5.5", "input": []any{}, "client_metadata": map[string]any{
					"originator": "codex_exec", "x-codex-turn-metadata": `{"request_kind":"turn","sampling_request_id":"` + id + `","predecessor_response_ids":[]}`,
				}}
				r := record{Kind: "http_request", Method: "POST", Target: "/backend-api/codex/responses", Conn: 1, Seq: i + 1, ConnReq: i + 1}
				if ws {
					r.Kind, r.Method, r.Target = "ws_message", "", ""
					body["type"] = "response.create"
				}
				r.BodyJSON = mustJSON(body)
				rows[recordKey{Conn: r.Conn, Seq: r.Seq}] = r
			}
			return rows
		}
		// The Mac projection hashes n.value directly, without grouped records.
		project := func(id string) any {
			var payload map[string]any
			require.NoError(t, unmarshalReferenceJSON(records(id)[recordKey{Conn: 1, Seq: 1}].BodyJSON, &payload))
			return (&referenceNormalizer{}).value(rootReferencePath("body"), payload)
		}
		require.Equal(t, project(a), project(x))
		base := records(a, a, b)
		require.Zero(t, compareRecords("sampling", base, records(x, x, y), false))
		require.Positive(t, compareRecords("retry changed ID", base, records(x, y, y), false))
		require.Positive(t, compareRecords("next step reused ID", base, records(x, x, x), false))
		if !ws {
			aux := func(id string) map[recordKey]record {
				rows := records(id)
				for k, r := range rows {
					r.Target = "/backend-api/codex/responses/compact"
					rows[k] = r
				}
				return rows
			}
			require.Positive(t, compareRecords("auxiliary path", aux(a), aux(x), false))
		}
	}
}

func TestNormalizeSamplingRequestIDPreservesUnownedAndInvalidValues(t *testing.T) {
	const a, b = "ab123456-0000-4000-8000-123456789abc", "cd123456-0000-4000-9000-123456789abc"
	const turn = `{"request_kind":"turn","sampling_request_id":"` + a + `"}`
	const create = `{"type":"response.create","model":"gpt-5.5","input":[],"client_metadata":{"originator":"codex_exec","x-codex-turn-metadata":`
	body := create + string(mustJSON(turn)) + `}}`
	check := func(name, input string) {
		t.Helper()
		require.Positive(t, compareRecords(name, comparisonRecord(input), comparisonRecord(strings.ReplaceAll(input, a, b)), false), name)
	}
	check("unencoded map", create+turn+`}}`)
	check("nested metadata", create+string(mustJSON(`{"request_kind":"turn","custom":`+turn+`}`))+`}}`)
	check("duplicate field", create+string(mustJSON(`{"sampling_request_id":"`+a+`","request_kind":"turn","sampling_request_id":"`+b+`"}`))+`}}`)
	check("legacy", strings.Replace(body, `"originator":"codex_exec",`, "", 1))
	check("other WS event", strings.Replace(body, "response.create", "response.cancel", 1))
	check("prewarm", strings.Replace(body, `"model"`, `"generate":false,"model"`, 1))
	check("compaction", create+string(mustJSON(strings.Replace(turn, `"turn"`, `"compaction"`, 1)))+`}}`)
	check("user input", strings.Replace(strings.Replace(body, a, b, 1), `"input":[]`, `"input":[`+turn+`]`, 1))
	check("predecessors", create+string(mustJSON(`{"request_kind":"turn","predecessor_response_ids":["`+a+`"]}`))+`}}`)
	header := func(id string) map[recordKey]record {
		return map[recordKey]record{{Conn: 1, Seq: 1}: {Conn: 1, Seq: 1, Kind: "ws_handshake", Headers: []headerKV{{Name: "x-codex-turn-metadata", Value: strings.Replace(turn, a, id, 1)}}}}
	}
	require.Positive(t, compareRecords("header", header(a), header(b), false))
	for _, malformed := range [][2]string{
		{strings.ToUpper(a), strings.ToUpper(b)},
		{strings.Replace(a, "-4", "-7", 1), strings.Replace(b, "-4", "-7", 1)},
		{strings.Replace(a, "-8", "-c", 1), strings.Replace(b, "-9", "-c", 1)},
		{"prefix" + a, "prefix" + b}, {a + "suffix", b + "suffix"}, {a, ""}, {a, "<ID:1:v4:rfc4122:lower>"},
	} {
		left, right := strings.Replace(body, a, malformed[0], 1), strings.Replace(body, a, malformed[1], 1)
		require.Positive(t, compareRecords("invalid sampling UUID", comparisonRecord(left), comparisonRecord(right), false), malformed)
	}
}
