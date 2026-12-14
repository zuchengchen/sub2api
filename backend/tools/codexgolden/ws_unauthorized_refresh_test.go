//go:build linux

package main

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func wsRefreshTestScenario() scenario {
	return scenario{Name: "ws_unauthorized_refresh", NativeState: true, UnauthorizedUntilRefresh: true}
}

// Preserve the retry and the intervening bootstrap request. The observed order
// links the two rejected connections, refresh and successful upgrade.
func wsRefreshTestRows(prewarms int) []record {
	handshake := func(conn, status int) record {
		claims := map[string]any{"exp": 4102444800, "https://api.openai.com/auth": goldenAuthClaims()}
		if status == 101 {
			claims["golden_refreshed"] = true
		}
		return record{
			Conn: conn, ConnReq: 1, Kind: "ws_handshake", Method: "GET", Target: "/backend-api/codex/responses", Proto: "HTTP/1.1",
			Headers:        []headerKV{{Name: "authorization", Value: "Bearer " + fakeJWT(claims)}, {Name: "upgrade", Value: "websocket"}},
			NativeResponse: &nativeResponseEvidence{Status: status, Complete: true},
		}
	}
	rows := []record{
		handshake(11, 401), handshake(12, 401),
		{
			Conn: 13, ConnReq: 1, Kind: "http_request", Method: "POST", Target: "/oauth/token", Proto: "HTTP/1.1",
			Headers:        []headerKV{{Name: "content-type", Value: "application/json"}},
			BodyJSON:       json.RawMessage(`{"grant_type":"refresh_token","refresh_token":"synthetic-token","refresh_reason":"unauthorized_recovery","client_id":"synthetic-client"}`),
			NativeResponse: &nativeResponseEvidence{Status: 200, Complete: true},
		},
		{Conn: 14, ConnReq: 1, Kind: "http_request", Method: "GET", Target: "/backend-api/wham/accounts/check", Proto: "HTTP/1.1", Headers: []headerKV{{Name: "host", Value: "localhost"}}},
		handshake(16, 101),
	}
	upstream := &fakeUpstream{}
	message := func(role string, texts ...string) any {
		var content []any
		for _, text := range texts {
			content = append(content, map[string]any{"type": "input_text", "text": text})
		}
		return map[string]any{"type": "message", "role": role, "content": content}
	}
	var tools []any
	for _, name := range []string{"functions", "clock", "collaboration"} {
		tools = append(tools, map[string]any{"type": "namespace", "name": name, "tools": []any{map[string]any{"type": "function", "name": "synthetic"}}})
	}
	input := []any{
		map[string]any{"type": "additional_tools", "role": "developer", "tools": tools},
		message("developer", "synthetic instructions"),
		message("developer", "skills", "permissions", "tools"),
		message("developer", "roles"), message("developer", "mode"),
		message("user", "<environment_context>\nsynthetic\n</environment_context>"),
		message("user", "Reply with ok."),
	}
	if prewarms == 0 {
		input = append(input, map[string]any{"type": "configuration_update", "reasoning": map[string]any{"effort": "xhigh"}})
	}
	previous := ""
	for i := 0; i <= prewarms; i++ {
		body := map[string]any{
			"type": "response.create", "model": fixtureModel, "stream": true, "store": false, "input": input,
			"reasoning": map[string]any{"effort": "xhigh", "context": "all_turns"},
		}
		turn := "synthetic-turn"
		if i < prewarms {
			body["generate"], body["input"], turn = false, []any{}, ""
		} else if previous != "" {
			body["previous_response_id"] = previous
		}
		raw := nativeTestTurnBody(body, turn)
		result := &nativeResponseEvidence{Status: 200, Complete: true}
		for _, event := range upstream.scriptedEvents(raw) {
			result.Events = append(result.Events, mustJSON(event))
			if event["type"] == "response.completed" {
				previous = event["response"].(map[string]any)["id"].(string)
			}
		}
		rows = append(rows, record{
			Conn: 16, Kind: "ws_message", BodyJSON: raw, NativeResponse: result,
			Frame: &frameInfo{Opcode: 1, Masked: true, Compressed: true, Fragments: 1, WireLen: len(raw)},
		})
	}
	for i := range rows {
		rows[i].Seq = i + 1
		if e := rows[i].NativeResponse; e != nil {
			e.RequestSeq, e.Conn, e.RequestObservedAtUnixNano = i+1, rows[i].Conn, int64(i+1)*1e9
		}
	}
	return rows
}

func TestWSUnauthorizedRefreshPermitsEitherPrewarmCountButComparesBoth(t *testing.T) {
	capture := func(count int) map[recordKey]record {
		rows := wsRefreshTestRows(count)
		require.NoError(t, validateWSUnauthorizedRefresh(rows))
		require.NoError(t, validateScenario(wsRefreshTestScenario(), rows))
		out := map[recordKey]record{}
		for _, r := range rows {
			out[recordKey{Conn: r.Conn, Seq: r.Seq}] = r
		}
		return out
	}
	zero, one := capture(0), capture(1)
	require.Zero(t, compareRecords("same unprewarmed", zero, capture(0), false))
	require.Zero(t, compareRecords("same prewarmed", one, capture(1), false))
	require.Positive(t, compareRecords("extra prewarm", zero, one, false))
	require.Positive(t, compareRecords("missing prewarm", one, zero, false))
	twice := wsRefreshTestRows(2)
	require.NoError(t, validateNativeContinuation(twice))
	require.Error(t, validateScenario(wsRefreshTestScenario(), twice))
}

func TestWSUnauthorizedRefreshRejectsUnprovenRecovery(t *testing.T) {
	require.Error(t, validateScenario(wsRefreshTestScenario(), wsRefreshTestRows(0)[1:]), "missing first 401")
	// Each case changes an independently valid trace. Leave native evidence
	// internally consistent for connection changes and reordered requests.
	const retry, token, upgrade, turn = 1, 2, 4, 5
	swap := func(r []record, a, b int) {
		r[a], r[b] = r[b], r[a]
		for _, i := range []int{a, b} {
			r[i].Seq = i + 1
			r[i].NativeResponse.RequestSeq = i + 1
			r[i].NativeResponse.RequestObservedAtUnixNano = int64(i+1) * 1e9
		}
	}
	for name, change := range map[string]func([]record){
		"duplicate refresh": func(r []record) {
			extra := r[token]
			outcome := *extra.NativeResponse
			extra.Seq, extra.Conn = r[3].Seq, r[3].Conn
			outcome.RequestSeq, outcome.Conn, outcome.RequestObservedAtUnixNano = extra.Seq, extra.Conn, 4e9
			extra.NativeResponse = &outcome
			r[3] = extra
		},
		"retry is a 426":      func(r []record) { r[retry].NativeResponse.Status = 426 },
		"no upgrade":          func(r []record) { r[upgrade].NativeResponse.Status = 401 },
		"handshake not bound": func(r []record) { r[upgrade].NativeResponse.RequestSeq-- },
		"truncated rejection": func(r []record) { r[retry].NativeResponse.Complete = false },
		"missing refresh":     func(r []record) { r[token].Target = "/other" },
		"not a refresh": func(r []record) {
			r[token].BodyJSON = json.RawMessage(`{"grant_type":"other","refresh_token":"synthetic"}`)
		},
		"empty refresh token": func(r []record) {
			r[token].BodyJSON = json.RawMessage(`{"grant_type":"refresh_token","refresh_token":""}`)
		},
		"refresh before 401":                  func(r []record) { swap(r, 0, token) },
		"refresh before retry":                func(r []record) { swap(r, retry, token) },
		"refresh after upgrade":               func(r []record) { swap(r, token, upgrade) },
		"missing refresh outcome":             func(r []record) { r[token].NativeResponse = nil },
		"refresh failed":                      func(r []record) { r[token].NativeResponse.Status = 401 },
		"refresh on wrong connection":         func(r []record) { r[token].NativeResponse.Conn++ },
		"refresh write failed":                func(r []record) { r[token].NativeResponse.WriteError = true },
		"truncated refresh":                   func(r []record) { r[token].NativeResponse.Complete = false },
		"turn before upgrade":                 func(r []record) { swap(r, upgrade, turn) },
		"turn on rejected connection":         func(r []record) { r[turn].Conn, r[turn].NativeResponse.Conn = 12, 12 },
		"turn response on another connection": func(r []record) { r[turn].NativeResponse.Conn++ },
		"unmasked":                            func(r []record) { r[turn].Frame.Masked = false },
		"missing frame":                       func(r []record) { r[turn].Frame = nil },
		"binary frame":                        func(r []record) { r[turn].Frame.Opcode = 2 },
		"missing terminal": func(r []record) {
			e := r[turn].NativeResponse
			e.Events = e.Events[:len(e.Events)-1]
		},
		"truncated turn":            func(r []record) { r[turn].NativeResponse.Complete = false },
		"empty successful response": func(r []record) { r[turn].NativeResponse = nativeTestEvidence(r[turn].Seq, 16, "resp_empty", []any{}) },
	} {
		t.Run(name, func(t *testing.T) {
			rows := wsRefreshTestRows(0)
			change(rows)
			require.Error(t, validateScenario(wsRefreshTestScenario(), rows))
		})
	}
}

func TestWSUnauthorizedRefreshRejectsUnboundPrewarm(t *testing.T) {
	for _, fault := range []string{"cross connection", "nonempty input", "missing terminal", "unrelated response"} {
		t.Run(fault, func(t *testing.T) {
			rows := wsRefreshTestRows(1)
			prewarm := &rows[len(rows)-2]
			switch fault {
			case "cross connection":
				prewarm.Conn, prewarm.NativeResponse.Conn = 12, 12
			case "nonempty input":
				var body map[string]any
				require.NoError(t, json.Unmarshal(prewarm.BodyJSON, &body))
				body["input"] = []any{map[string]any{"type": "message", "role": "user", "content": "hidden turn"}}
				prewarm.BodyJSON = mustJSON(body)
			case "missing terminal":
				prewarm.NativeResponse.Events = prewarm.NativeResponse.Events[:1]
			case "unrelated response":
				prewarm.NativeResponse = nativeTestEvidence(prewarm.Seq, 16, "resp_unrelated", []any{})
			}
			require.Error(t, validateScenario(wsRefreshTestScenario(), rows))
		})
	}
}

func TestWSUnauthorizedRefreshRequiresCompleteFirstInput(t *testing.T) {
	for _, name := range []string{"missing input", "history reference", "empty tools", "missing developer", "blank developer", "missing environment", "wrong prompt", "missing configuration", "wrong effort"} {
		t.Run(name, func(t *testing.T) {
			rows := wsRefreshTestRows(0)
			turn := &rows[len(rows)-1]
			var body map[string]any
			require.NoError(t, json.Unmarshal(turn.BodyJSON, &body))
			input := body["input"].([]any)
			text := func(i int) map[string]any {
				return input[i].(map[string]any)["content"].([]any)[0].(map[string]any)
			}
			switch name {
			case "missing input":
				delete(body, "input")
			case "history reference":
				body["previous_response_id"] = "resp_unrelated"
			case "empty tools":
				input[0].(map[string]any)["tools"] = []any{}
			case "missing developer":
				body["input"] = append(input[:2], input[3:]...)
			case "blank developer":
				text(1)["text"] = " "
			case "missing environment":
				text(5)["text"] = ""
			case "wrong prompt":
				text(6)["text"] = "different"
			case "missing configuration":
				body["input"] = input[:7]
			case "wrong effort":
				input[7].(map[string]any)["reasoning"] = map[string]any{"effort": "low"}
			}
			turn.BodyJSON = mustJSON(body)
			turn.Frame.WireLen = len(turn.BodyJSON)
			require.Error(t, validateScenario(wsRefreshTestScenario(), rows))
		})
	}
}

func TestOtherWSScenariosStillRequireOnePrewarm(t *testing.T) {
	for _, sc := range []scenario{
		{Name: "ws_initial", NativeState: true},
		{Name: "ws_tool_loop", NativeState: true, ToolLoop: true},
		{Name: "ws_compaction", NativeState: true, ToolLoop: true, Compaction: true},
	} {
		t.Run(sc.Name, func(t *testing.T) {
			rows := nativeTestLifecycle(false)
			if sc.Compaction {
				var body map[string]any
				require.NoError(t, json.Unmarshal(rows[2].BodyJSON, &body))
				body["input"] = append(body["input"].([]any), map[string]any{"type": "compaction_trigger"})
				rows[2].BodyJSON = mustJSON(body)
				checkpoint := map[string]any{"type": "compaction", "id": "cmp_synthetic", "encrypted_content": "opaque", "internal_chat_message_metadata_passthrough": map[string]any{"turn_id": "turn-original"}}
				rows[2].NativeResponse = nativeTestEvidence(3, 9, "resp_compact", []any{checkpoint})
				full := map[string]any{"model": "gpt-6-astra", "stream": true, "input": []any{checkpoint}}
				rows = append(rows, record{Seq: 4, Conn: 9, Kind: "ws_message", BodyJSON: nativeTestTurnBody(full, "turn-original"), NativeResponse: nativeTestEvidence(4, 9, "resp_end", []any{})})
			} else if !sc.ToolLoop {
				rows = wsRefreshTestRows(1)[5:]
			}
			require.NoError(t, validateScenario(sc, rows))
			// Remove the reference too, keeping the rest of the lifecycle
			// valid so rejection is attributable to the prewarm requirement.
			cold := rows[1:]
			var first map[string]any
			require.NoError(t, json.Unmarshal(cold[0].BodyJSON, &first))
			delete(first, "previous_response_id")
			cold[0].BodyJSON = mustJSON(first)
			require.NoError(t, validateNativeContinuation(cold))
			require.Error(t, validateScenario(sc, cold))
		})
	}
}
