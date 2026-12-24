//go:build ignore

// Build with the explicit sources in macos/build.sh. This direct-only
// recorder uses the same fake backend and scenario assertions as Linux.
// The gateway itself is intentionally not linked into the reference binary.
package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"
)

func gatewayMain([]string) int                { panic("gateway not available in direct recorder") }
func validateGatewayIngressMode(string) error { return errors.New("no gateway in direct recorder") }
func readGatewayModeEvidence(string, string, captureMetadata) error {
	return errors.New("no gateway in direct recorder")
}

const expectedModelsHash = "46a084eb29fd60c0c70794695f30cf0a427f02622e5c5888001bd010de64d8cb"

var directCases = []scenario{
	{Name: "ws_initial", NativeState: true},
	{Name: "ws_tool_loop", NativeState: true, ToolLoop: true},
	{Name: "http_fallback_tool_loop", NativeState: true, RejectWebSocket: true, ToolLoop: true},
	{Name: "http_unauthorized_refresh", NativeState: true, RejectWebSocket: true, UnauthorizedUntilRefresh: true},
	{Name: "ws_unauthorized_refresh", NativeState: true, UnauthorizedUntilRefresh: true},
	{Name: "ws_compaction", NativeState: true, ToolLoop: true, Compaction: true},
}

func directHash(data []byte) string { return fmt.Sprintf("%x", sha256.Sum256(data)) }
func directDigest(v any) string     { return directHash(mustJSON(v)) }

// Account for every recorded row, including driver traffic that does not
// enter the gateway. Only closed-set names may leave the disposable runner.
// Preserve the original order. Core bodies, headers, TLS and replies retain
// their independent, stricter checks in directProjection and compare_case.
func directRoute(r record) (string, error) {
	if r.Kind == "ws_message" {
		return "ws_frame", nil
	}
	path, _, _ := strings.Cut(r.Target, "?")
	if r.Kind == "ws_handshake" && r.Method == "GET" && path == "/backend-api/codex/responses" {
		return "ws_upgrade", nil
	}
	if r.Kind != "http_request" {
		return "", errors.New("unclassified direct operation")
	}
	switch r.Method + " " + path {
	case "GET /backend-api/codex/models":
		return "models", nil
	case "POST /backend-api/codex/responses":
		return "responses", nil
	case "POST /oauth/token":
		return "refresh", nil
	case "POST " + statsigPath:
		// The complete transcript was validated by statsigInventory before
		// assigning names. Do not accept a query, fragment or a sender hop.
		if r.Target == statsigPath && r.Hop == "" {
			return "statsig_bootstrap", nil
		}
	case "GET /backend-api/wham/accounts/check":
		return "account_check", nil
	case "GET /backend-api/wham/settings/user":
		return "user_settings", nil
	case "GET /backend-api/ps/plugins/installed":
		return "plugins_installed", nil
	case "GET /backend-api/ps/plugins/suggested/codex":
		return "plugins_suggested", nil
	case "GET /backend-api/plugins/featured":
		return "plugins_featured", nil
	case "POST /backend-api/codex/analytics-events/events":
		return "analytics", nil
	case "POST /backend-api/ps/mcp":
		if v, err := nativeJSON(r.BodyJSON); err == nil {
			if body, ok := v.(map[string]any); ok && body["method"] == "initialize" && body["jsonrpc"] == "2.0" {
				return "mcp_initialize", nil
			}
		}
	}
	return "", errors.New("unclassified direct operation")
}

// These are projections of files already written by recordScenario. No new
// probes, timers or CLI options. Never export an error string or a session ID.
type directBinding struct {
	Seq        int    `json:"seq"`
	Connection int    `json:"connection"`
	Index      int    `json:"index"`
	Protocol   string `json:"protocol"`
	StreamID   uint32 `json:"stream_id"`
}

type directUsage struct {
	Input  int64 `json:"input_tokens"`
	Output int64 `json:"output_tokens"`
	Total  int64 `json:"total_tokens"`
}

var errDirectEnd = errors.New("missing or inconsistent direct completion evidence")

// Require exactly the serialized schema, including false and zero fields.
// Native JSON rejects duplicate keys. The typed round trip also rejects
// unknown fields, null scalars, noncanonical connection keys and omissions.
func directReadEnds(root *os.Root, name string) (map[int]*h2ReadEnd, error) {
	raw, err := root.ReadFile(name + "-h2-connection-ends.json")
	if err != nil {
		return nil, errDirectEnd
	}
	original, err := nativeJSON(raw)
	var ends map[int]*h2ReadEnd
	if err != nil || json.Unmarshal(raw, &ends) != nil || ends == nil || customCARecording() != (len(ends) != 0) {
		return nil, errDirectEnd
	}
	typed, err := nativeJSON(mustJSON(ends))
	if err != nil || !reflect.DeepEqual(original, typed) {
		return nil, errDirectEnd
	}
	return ends, nil
}

// Frames describe client -> fixture only. In particular a request DATA
// END_STREAM is not receipt of the response END_STREAM. Preserve every
// RST_STREAM, GOAWAY and clean_peer_close value for independent review.
func directPhysicalOrder(end *h2ReadEnd) (map[uint32]int, error) {
	if end == nil || end.FrameDirection != "client_to_fixture" || end.FrameTraceVersion != h2FrameTraceVersion ||
		end.FrameTraceLimit != maxH2FrameTraceFrames || end.FrameTraceOverflow || end.Frames == nil ||
		end.CompletedFrames != len(end.Frames) || len(end.Frames) > end.FrameTraceLimit ||
		end.PartialBytes != 0 || len(end.PendingStreams) != 0 ||
		(end.Phase != "frame" && (end.Phase != "preface" || len(end.Frames) != 0)) {
		return nil, errDirectEnd
	}
	order := make(map[uint32]int)
	pending := make(map[uint32]bool)
	var latest, continuation uint32
	for i, f := range end.Frames {
		id := f.StreamID
		if f.Index != i+1 || id >= 1<<31 || f.Length >= 1<<24 || f.Type > 9 ||
			f.TypeName != h2FrameTypeName(f.Type) || (f.ErrorCode != nil) != (f.Type == 3 || f.Type == 7) ||
			(f.LastStreamID != nil) != (f.Type == 7) || (f.WindowIncrement != nil) != (f.Type == 8) ||
			(continuation != 0 && (f.Type != 9 || continuation != id)) {
			return nil, errDirectEnd
		}
		switch f.Type {
		case 0, 1: // DATA or HEADERS (including trailers)
			if f.Type == 1 && order[id] == 0 {
				if id <= latest || id%2 == 0 {
					return nil, errDirectEnd
				}
				latest = id
				order[id] = len(order) + 1
				pending[id] = true
			}
			if !pending[id] {
				return nil, errDirectEnd
			}
			if f.Type == 1 && f.Flags&4 == 0 {
				continuation = id
			}
			if f.Flags&1 != 0 {
				delete(pending, id)
			}
		case 2:
			if id == 0 || f.Length != 5 {
				return nil, errDirectEnd
			}
		case 3:
			if f.Length != 4 || order[id] == 0 {
				return nil, errDirectEnd
			}
			delete(pending, id)
		case 4:
			if id != 0 || f.Length%6 != 0 || (f.Flags&1 != 0 && f.Length != 0) {
				return nil, errDirectEnd
			}
		case 5: // A client cannot send PUSH_PROMISE.
			return nil, errDirectEnd
		case 6:
			if id != 0 || f.Length != 8 {
				return nil, errDirectEnd
			}
		case 7:
			if id != 0 || f.Length < 8 || *f.LastStreamID >= 1<<31 {
				return nil, errDirectEnd
			}
		case 8:
			if f.Length != 4 || *f.WindowIncrement == 0 || *f.WindowIncrement >= 1<<31 {
				return nil, errDirectEnd
			}
		case 9:
			if continuation == 0 {
				return nil, errDirectEnd
			}
			if f.Flags&4 != 0 {
				continuation = 0
			}
		}
	}
	if continuation != 0 || len(pending) != 0 {
		return nil, errDirectEnd
	}
	return order, nil
}

func directBindings(rows []record, ends map[int]*h2ReadEnd) ([]directBinding, error) {
	streams := make(map[int]map[uint32]int)
	for id, end := range ends {
		order, err := directPhysicalOrder(end)
		if id <= 0 || err != nil {
			return nil, errDirectEnd
		}
		streams[id] = order
	}
	http1 := make(map[int]int)
	var bindings []directBinding
	for _, r := range rows {
		if r.Kind == "ws_message" {
			continue
		}
		b := directBinding{Seq: r.Seq, Connection: r.Conn, Index: r.ConnReq, Protocol: r.Proto}
		switch r.Proto {
		case "HTTP/1.1":
			http1[r.Conn]++
			if r.H2 != nil || ends[r.Conn] != nil || r.ConnReq != http1[r.Conn] {
				return nil, errDirectEnd
			}
		case "HTTP/2.0":
			if r.H2 == nil || r.ConnReq <= 0 || streams[r.Conn][r.H2.StreamID] != r.ConnReq {
				return nil, errDirectEnd
			}
			b.StreamID = r.H2.StreamID
			// Frame lengths include padding. Never infer a padded payload
			// length from a trace which deliberately contains no DATA bytes.
			var data int64
			padded := false
			for _, f := range ends[r.Conn].Frames {
				if f.StreamID == b.StreamID && f.Type == 0 {
					data += int64(f.Length)
					padded = padded || f.Flags&8 != 0
				}
			}
			if !padded && data != int64(r.BodyWireLen) {
				return nil, errDirectEnd
			}
			delete(streams[r.Conn], b.StreamID)
		default:
			return nil, errDirectEnd
		}
		bindings = append(bindings, b)
	}
	for _, order := range streams {
		if len(order) != 0 {
			return nil, errDirectEnd
		}
	}
	return bindings, nil
}

// This private comparison never serializes the request identities, response
// identifiers, assistant text, the rollout file, or its filesystem path.
type directTurn struct {
	Turn, Root, Session, Thread string
}

func directIdentity(item map[string]any) directTurn {
	var turn directTurn
	turn.Turn, _ = item["turn_id"].(string)
	turn.Root, _ = item["root_turn_id"].(string)
	turn.Session, _ = item["session_id"].(string)
	turn.Thread, _ = item["thread_id"].(string)
	return turn
}

func directTokens(item map[string]any) (directUsage, bool) {
	usage, _ := item["usage"].(map[string]any)
	var value directUsage
	for key, dst := range map[string]*int64{
		"input_tokens": &value.Input, "output_tokens": &value.Output, "total_tokens": &value.Total,
	} {
		number, _ := usage[key].(json.Number)
		n, err := number.Int64()
		if err != nil || n < 0 {
			return directUsage{}, false
		}
		*dst = n
	}
	return value, value.Total > 0 && value.Input+value.Output == value.Total
}

func directAnswer(item map[string]any) string {
	content, _ := item["content"].([]any)
	if item["role"] != "assistant" || item["type"] != "message" || len(content) != 1 {
		return ""
	}
	part, _ := content[0].(map[string]any)
	if part["type"] != "output_text" {
		return ""
	}
	text, _ := part["text"].(string)
	return text
}

func directTerminal(root *os.Root, name string, rows []record) (map[string]any, error) {
	// Match every business receipt in order. No billing event is expected
	// for a rejected attempt or a synthetic generate=false warmup.
	var identity directTurn
	var ids []string
	var expected []directUsage
	var answer string
	for _, r := range rows {
		route, err := directRoute(r)
		if err != nil {
			return nil, errDirectEnd
		}
		if route != "responses" && route != "ws_frame" {
			continue
		}
		raw, err := nativeJSON(r.BodyJSON)
		body, _ := raw.(map[string]any)
		if err != nil || body == nil || r.NativeResponse == nil {
			return nil, errDirectEnd
		}
		if body["generate"] == false {
			if route != "ws_frame" || r.NativeResponse.Status != 200 {
				return nil, errDirectEnd
			}
			continue
		}
		meta, _ := body["client_metadata"].(map[string]any)
		current := directIdentity(meta)
		if current.Turn == "" || current.Root == "" || current.Session == "" || current.Thread == "" {
			return nil, errDirectEnd
		}
		if identity == (directTurn{}) {
			identity = current
		}
		if current != identity {
			return nil, errDirectEnd
		}
		events := r.NativeResponse.Events
		if r.NativeResponse.Status == 401 {
			if len(events) != 0 {
				return nil, errDirectEnd
			}
			continue
		}
		state, err := nativeEvidenceState(r)
		if err != nil || len(events) == 0 || state.id == "" || len(state.output) == 0 {
			return nil, errDirectEnd
		}
		value, err := nativeJSON(events[len(events)-1])
		event, _ := value.(map[string]any)
		response, _ := event["response"].(map[string]any)
		usage, valid := directTokens(response)
		if err != nil || event["type"] != "response.completed" || response["id"] != state.id || !valid {
			return nil, errDirectEnd
		}
		ids = append(ids, state.id)
		expected = append(expected, usage)
		last, _ := state.output[len(state.output)-1].(map[string]any)
		answer = directAnswer(last)
	}
	if answer == "" || len(ids) == 0 {
		return nil, errDirectEnd
	}

	// The fixed CLI writes one rollout per disposable scenario. Use the
	// provider's token_usage_record. In a compaction event the UI token_count
	// can instead reflect the size of the newly compacted context.
	dir := name + "-sandbox/home/.codex/sessions"
	var filename string
	err := fs.WalkDir(root.FS(), dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry == nil || entry.Type()&fs.ModeSymlink != 0 {
			return errDirectEnd
		}
		if !entry.IsDir() && strings.HasSuffix(path, ".jsonl") {
			if !entry.Type().IsRegular() || filename != "" {
				return errDirectEnd
			}
			filename = path
		}
		return nil
	})
	if err != nil || filename == "" {
		return nil, errDirectEnd
	}
	data, err := root.ReadFile(filename)
	if err != nil || len(data) == 0 || data[len(data)-1] != '\n' {
		return nil, errDirectEnd
	}
	lines := bytes.Split(data[:len(data)-1], []byte("\n"))
	started, completed, assistants, matched := 0, 0, 0, 0
	for i, line := range lines {
		value, err := nativeJSON(line)
		item, _ := value.(map[string]any)
		p, _ := item["payload"].(map[string]any)
		if err != nil || p == nil {
			return nil, errDirectEnd
		}
		switch item["type"] {
		case "event_msg":
			switch p["type"] {
			case "task_started", "task_complete":
				if p["turn_id"] != identity.Turn || p["root_turn_id"] != identity.Root {
					return nil, errDirectEnd
				}
				if p["type"] == "task_started" {
					started++
				} else {
					if started != 1 || i != len(lines)-1 || p["last_agent_message"] != answer {
						return nil, errDirectEnd
					}
					completed++
				}
			case "error", "turn_aborted", "task_aborted":
				return nil, errDirectEnd
			}
		case "response_item":
			if p["role"] == "assistant" {
				if started != 1 || directAnswer(p) != answer {
					return nil, errDirectEnd
				}
				assistants++
			}
		case "token_usage_record":
			usage, valid := directTokens(p)
			if started != 1 || matched >= len(ids) || directIdentity(p) != identity ||
				p["response_id"] != ids[matched] || !valid || usage != expected[matched] {
				return nil, errDirectEnd
			}
			matched++
		}
	}
	if started != 1 || completed != 1 || assistants != 1 || matched != len(ids) {
		return nil, errDirectEnd
	}
	return map[string]any{
		"contract": 1, "task_started": started, "task_complete": completed, "assistant_messages": assistants,
		"same_turn": true, "answer_matches": true, "usage_matches": true, "usage": expected,
	}, nil
}

// Only names and input shapes observed in the two pinned 0.180.0 direct
// references may be exported. Do not include rejected values in diagnostics.
func directWireFieldsAllowed(headers []headerKV, encoding string) bool {
	if encoding != "" && encoding != "zstd" {
		return false
	}
	for _, h := range headers {
		// HTTP names are ASCII case-insensitive. Reject non-ASCII before folding.
		for _, ch := range h.Name {
			if ch > 127 {
				return false
			}
		}
		switch strings.ToLower(h.Name) {
		case ":authority", ":method", ":path", ":scheme", "accept", "accept-encoding", "authorization",
			"chatgpt-account-id", "connection", "content-encoding", "content-length", "content-type",
			"host", "openai-beta", "originator", "sec-websocket-extensions", "sec-websocket-key",
			"sec-websocket-version", "session-id", "thread-id", "upgrade", "user-agent", "version",
			"x-client-request-id", "x-codex-beta-features", "x-codex-exclude",
			"x-codex-exclude-stream-fields", "x-codex-routing-hint", "x-codex-turn-metadata",
			"x-codex-turn-state", "x-codex-window-id", "x-openai-internal-codex-responses-lite":
		default:
			return false
		}
	}
	return true
}

func directPayloadFieldsAllowed(body map[string]any) bool {
	for key := range body {
		switch key {
		case "client_metadata", "generate", "include", "input", "model", "parallel_tool_calls",
			"previous_response_id", "prompt_cache_key", "reasoning", "store", "stream", "text",
			"tool_choice", "type":
		default:
			return false
		}
	}
	items, ok := body["input"].([]any)
	if !ok {
		return false
	}
	for _, item := range items {
		object, _ := item.(map[string]any)
		kind, _ := object["type"].(string)
		role := object["role"]
		switch kind {
		case "message":
			if role != "user" && role != "developer" {
				return false
			}
		case "additional_tools":
			if role != "developer" {
				return false
			}
		case "compaction", "compaction_trigger", "custom_tool_call", "custom_tool_call_output",
			"reasoning":
			if role != nil {
				return false
			}
		default:
			return false
		}
	}
	return true
}

// Only the synthetic protocol's shape and digests leave the runner. In
// particular, never serialize request values, tokens, device IDs or file paths.
// Hash the entire normalized body and each item so any platform differences
// remain attributable and testable without publishing the input itself.
func directProjection(sc scenario, rows []record, sidecar string) (map[string]any, error) {
	if err := validateLiveFixtureModel(rows); err != nil {
		return nil, err
	}
	if err := validateScenario(sc, rows); err != nil {
		return nil, err
	}
	raw, err := os.ReadFile(sidecar)
	if err != nil {
		return nil, err
	}
	if _, err := nativeJSON(raw); err != nil {
		return nil, err
	}
	var frames map[int]*wsConnectionEvidence
	if err := json.Unmarshal(raw, &frames); err != nil || frames == nil {
		return nil, errors.New("missing WS lifecycle")
	}
	if _, err := statsigInventory(rows, runtime.GOOS, recorderTLSMode(), false, sc.UnauthorizedUntilRefresh); err != nil {
		return nil, err
	}
	all := map[recordKey]record{}
	trace := make([]string, 0, len(rows))
	keys := map[string]bool{}
	for i, r := range rows {
		if r.Seq != i+1 {
			return nil, errors.New("record sequence")
		}
		if err := validateRecord(r); err != nil {
			return nil, err
		}
		route, err := directRoute(r)
		if err != nil {
			return nil, fmt.Errorf("unclassified request at sequence %d", i+1)
		}
		trace = append(trace, route)
		if !gatewayCoreTarget(r.Target) && r.Kind != "ws_message" {
			continue
		}
		if strings.Contains(r.Target, "?") && !strings.HasPrefix(r.Target, "/backend-api/codex/models?") {
			return nil, errors.New("unexpected query")
		}
		if r.Kind == "ws_message" && (r.Frame.Opcode != 1 || !r.Frame.Compressed || !r.Frame.Masked) {
			return nil, errors.New("invalid WS frame properties")
		}
		if r.TLS == nil || r.TLS.ServerName != "<UPSTREAM>" || len(r.TLS.CipherSuites) == 0 || len(r.TLS.Extensions) == 0 {
			return nil, errors.New("TLS association")
		}
		if r.Kind == "http_request" {
			if customCARecording() {
				if r.Proto != "HTTP/2.0" || r.H2 == nil {
					return nil, errors.New("missing H2")
				}
				key := fmt.Sprintf("%d/%d", r.Conn, r.H2.StreamID)
				if keys[key] {
					return nil, errors.New("repeated H2 stream")
				}
				keys[key] = true
			} else if r.Proto != "HTTP/1.1" {
				return nil, errors.New("unexpected system HTTP protocol")
			}
		}
		if r.Kind == "ws_handshake" && r.Proto != "HTTP/1.1" {
			return nil, errors.New("invalid upgrade protocol")
		}
		all[recordKey{r.Conn, r.Seq}] = r
	}
	events, err := validateWSLifecycle(frames, all)
	if err != nil {
		return nil, err
	}
	var requests []map[string]any
	var states []string
	var modelReads, prompt, terminal int
	var transport []map[string]any
	seen := map[int]bool{}
	norm := &referenceNormalizer{}
	for _, r := range rows {
		if _, ok := all[recordKey{r.Conn, r.Seq}]; !ok {
			continue
		}
		if !seen[r.Conn] {
			seen[r.Conn] = true
			// classifyLane is a Linux-specific heuristic, unsafe to label Apple TLS.
			// Publish only observed, non-secret numeric negotiation attributes.
			hello := *r.TLS
			hello.Raw = ""
			hello.ServerName = ""
			hello.Lane = ""
			for _, a := range hello.ALPN {
				if a != "h2" && a != "http/1.1" {
					return nil, errors.New("unexpected ALPN")
				}
			}
			transport = append(transport, map[string]any{"connection": r.Conn, "client_hello": hello})
		}
		path, _, _ := strings.Cut(r.Target, "?")
		if !directWireFieldsAllowed(r.Headers, r.BodyEncoding) {
			return nil, errors.New("unexpected direct transport field")
		}
		row := map[string]any{"connection": r.Conn, "index": r.ConnReq, "kind": r.Kind, "method": r.Method, "path": path, "protocol": r.Proto, "encoding": r.BodyEncoding}
		if err := directHeaders(norm, row, r); err != nil {
			return nil, err
		}
		if r.Frame != nil {
			row["frame"] = r.Frame
		}
		if r.H2 != nil {
			row["h2"] = r.H2
		}
		if path == "/backend-api/codex/models" {
			if r.Method != "GET" || r.Target != "/backend-api/codex/models?client_version=0.180.0" {
				return nil, errors.New("models version")
			}
			modelReads++
		} else {
			e := r.NativeResponse
			if e == nil || !e.Complete || e.WriteError || e.RequestSeq != r.Seq || e.Conn != r.Conn || e.RequestObservedAtUnixNano <= 0 {
				return nil, errors.New("response evidence")
			}
			row["status"] = e.Status
			row["events_sha256"] = directDigest(e.Events)
			switch {
			case r.Kind == "ws_handshake":
				states = append(states, fmt.Sprintf("upgrade_%d", e.Status))
			case path == "/oauth/token":
				v, err := nativeJSON(r.BodyJSON)
				grant, _ := v.(map[string]any)
				if err != nil || r.Method != "POST" || grant["grant_type"] != "refresh_token" || grant["refresh_token"] != "rt-golden" || e.Status != 200 {
					return nil, errors.New("refresh")
				}
				row["grant_sha256"] = directDigest(grant)
				states = append(states, "refresh")
			default:
				v, err := nativeJSON(r.BodyJSON)
				body, _ := v.(map[string]any)
				if err != nil || body == nil {
					return nil, errors.New("invalid JSON")
				}
				if !directPayloadFieldsAllowed(body) {
					return nil, errors.New("unexpected direct payload field")
				}
				b := norm.value(rootReferencePath("body"), body).(map[string]any)
				input, ok := b["input"].([]any)
				if !ok {
					return nil, errors.New("missing input")
				}
				calendar, err := directContext(input)
				if err != nil {
					return nil, err
				}
				if calendar != "" {
					row["calendar_sha256"] = calendar
				}
				row["body_order_sha256"] = directDigest(bodyTopLevelKeys(r.BodyJSON))
				row["body_sha256"] = directDigest(b)
				bodyHashes := map[string]string{}
				for key, v := range b {
					bodyHashes[key] = directDigest(v)
				}
				row["fields_sha256"] = bodyHashes
				inputs := make([]map[string]any, 0, len(input))
				for _, item := range input {
					object, ok := item.(map[string]any)
					if !ok {
						return nil, errors.New("input shape")
					}
					if object["role"] == "user" {
						items, _ := object["content"].([]any)
						if len(items) == 1 {
							block, _ := items[0].(map[string]any)
							if block["text"] == "Reply with ok." {
								prompt++
							}
						}
					}
					inputs = append(inputs, map[string]any{"type": object["type"], "role": object["role"], "sha256": directDigest(object)})
				}
				row["input"] = inputs
				row["continuation"] = b["previous_response_id"] != nil
				if e.Status == 401 {
					states = append(states, "unauthorized")
				} else {
					state, err := nativeEvidenceState(r)
					if err != nil || state.id == "" {
						return nil, errors.New("missing durable response")
					}
					if b["generate"] == false {
						states = append(states, "prewarm")
					} else {
						if len(state.output) == 0 {
							return nil, errors.New("empty output")
						}
						last, _ := state.output[len(state.output)-1].(map[string]any)
						switch last["type"] {
						case "custom_tool_call", "function_call":
							states = append(states, "tool")
						case "compaction":
							states = append(states, "compact")
						case "message":
							if last["role"] != "assistant" {
								return nil, errors.New("assistant role")
							}
							states = append(states, "completed")
							terminal++
						default:
							return nil, errors.New("invalid terminal item")
						}
					}
				}
			}
		}
		requests = append(requests, row)
	}
	if modelReads != 2 || prompt == 0 || terminal != 1 || !directStatesOK(sc.Name, states) {
		return nil, fmt.Errorf("unexpected %s lifecycle, models=%d prompt=%d terminal=%d states=%v", sc.Name, modelReads, prompt, terminal, states)
	}
	root, err := os.OpenRoot(filepath.Dir(sidecar))
	if err != nil {
		return nil, errDirectEnd
	}
	defer root.Close()
	ends, err := directReadEnds(root, sc.Name)
	if err != nil {
		return nil, err
	}
	bindings, err := directBindings(rows, ends)
	if err != nil {
		return nil, err
	}
	cli, err := directTerminal(root, sc.Name, rows)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"scenario": sc.Name, "record_count": len(rows), "record_order": trace, "records_sha256": directDigest(rows),
		"ws_evidence_sha256": directHash(raw), "ws_lifecycle_sha256": directDigest(events),
		"states": states, "requests": requests, "tls": transport, "model_reads": modelReads,
		"h2_connection_ends": ends, "request_bindings": bindings, "cli_terminal": cli,
	}, nil
}

func directStatesOK(name string, states []string) bool {
	want := map[string][]string{
		"ws_initial":                {"upgrade_101", "prewarm", "completed"},
		"ws_tool_loop":              {"upgrade_101", "prewarm", "tool", "completed"},
		"http_fallback_tool_loop":   {"upgrade_426", "tool", "completed"},
		"http_unauthorized_refresh": {"upgrade_426", "unauthorized", "unauthorized", "refresh", "completed"},
		"ws_unauthorized_refresh":   {"upgrade_401", "upgrade_401", "refresh", "upgrade_101", "completed"},
		"ws_compaction":             {"upgrade_101", "prewarm", "tool", "compact", "completed"},
	}
	if name == "ws_unauthorized_refresh" && len(states) == 6 {
		want[name] = []string{"upgrade_401", "upgrade_401", "refresh", "upgrade_101", "prewarm", "completed"}
	}
	return len(states) > 0 && reflect.DeepEqual(want[name], states)
}

func TestDirectStates(t *testing.T) {
	for _, sc := range directCases {
		if directStatesOK(sc.Name, []string{"completed"}) {
			t.Fatal("accepted incomplete", sc.Name)
		}
	}
	valid := []string{"upgrade_401", "upgrade_401", "refresh", "upgrade_101", "completed"}
	if !directStatesOK("ws_unauthorized_refresh", valid) || directStatesOK("ws_initial", valid) ||
		directStatesOK("ws_unauthorized_refresh", append(valid, "completed")) {
		t.Fatal("refresh isolation")
	}
}

func writeReport(t *testing.T, cases []map[string]any) {
	t.Helper()
	if len(cases) != len(fullScenarioNames) {
		t.Fatal("incomplete cases")
	}
	report := map[string]any{"version": "0.180.0", "arch": runtime.GOARCH, "os": runtime.GOOS, "models_sha256": expectedModelsHash, "trust": recorderTLSMode(), "cases": cases}
	if runtime.GOOS == "linux" {
		raw, err := os.ReadFile(filepath.Join(os.Getenv("FIXTURE_REFERENCE"), "meta.json"))
		if err != nil {
			t.Fatal(err)
		}
		report["meta_sha256"] = directHash(raw)
	}
	writeProjection(t, report)
}

func writeProjection(t *testing.T, report any) {
	t.Helper()
	out := os.Getenv("FIXTURE_REPORT")
	f, err := os.OpenFile(out, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if err = json.NewEncoder(f).Encode(report); err != nil {
		t.Fatal(err)
	}
	if err = f.Close(); err != nil {
		t.Fatal(err)
	}
}

// Each launch inherits only the recorder's explicit CLI environment. The
// launcher obtains the actual two loopback ports from the current sandbox,
// applies the network policy, then execs the untouched official binary.
// --version receives no IP permissions at all.
func TestMain(m *testing.M) {
	if runtime.GOOS == "darwin" && len(os.Args) > 1 && (os.Args[1] == "exec" || os.Args[1] == "--version") {
		if err := launchDirectCLI(); err != nil {
			os.Exit(111)
		}
		os.Exit(112)
	}
	os.Exit(m.Run())
}

func launchDirectCLI() error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	cli := filepath.Join(filepath.Dir(exe), "package", "bin", "codex")
	profile := "(version 1)\n(allow default)\n(deny network-outbound)\n(allow network-outbound (remote unix-socket))\n"
	if os.Args[1] == "exec" {
		home := os.Getenv("CODEX_HOME")
		config, err := os.ReadFile(filepath.Join(home, "config.toml"))
		if err != nil {
			return err
		}
		listen := regexp.MustCompile(`(?m)^openai_base_url = "https://localhost:([1-9][0-9]{0,4})/backend-api/codex"$`).FindSubmatch(config)
		proxy := regexp.MustCompile(`^http://127[.]0[.]0[.]1:([1-9][0-9]{0,4})$`).FindStringSubmatch(os.Getenv("HTTP_PROXY"))
		if len(listen) != 2 || len(proxy) != 2 || string(listen[1]) == proxy[1] {
			return errors.New("invalid synthetic port")
		}
		for _, port := range []string{string(listen[1]), proxy[1]} {
			profile += fmt.Sprintf("(allow network-outbound (remote ip \"localhost:%s\"))\n", port)
		}
		// Hash the applied profile without publishing ephemeral ports.
		if err := os.WriteFile(filepath.Join(home, "policy.sha256"), []byte(directHash([]byte(profile))), 0600); err != nil {
			return err
		}
	}
	sb := "/usr/bin/sandbox-exec"
	return syscall.Exec(sb, append([]string{sb, "-p", profile, cli}, os.Args[1:]...), os.Environ())
}

func TestMacReference(t *testing.T) {
	if runtime.GOOS != "darwin" || os.Getuid() == 0 || os.Getenv("FIXTURE_DISPOSABLE_CI") != "1" {
		t.Fatal("requires non-root macOS")
	}
	var err error
	modelsJSON, err = os.ReadFile(os.Getenv("FIXTURE_MODELS"))
	if err != nil || directHash(modelsJSON) != expectedModelsHash {
		t.Fatal("bad model catalog")
	}
	cli, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	version, err := codexVersion(cli)
	if err != nil || version != "codex-cli 0.180.0" {
		t.Fatal("bad version")
	}
	keepDir = t.TempDir()
	var cases []map[string]any
	for _, sc := range directCases {
		rows, _, leaks, err := recordScenario(cli, "", sc, 90*time.Second)
		if err != nil || len(leaks) != 0 {
			t.Fatalf("scenario %s failed: %v", sc.Name, err)
		}
		item, err := directProjection(sc, rows, filepath.Join(keepDir, sc.Name+"-ws-connections.json"))
		if err != nil {
			t.Fatalf("scenario %s evidence: %v", sc.Name, err)
		}
		policy, err := os.ReadFile(filepath.Join(keepDir, sc.Name+"-sandbox", "home", ".codex", "policy.sha256"))
		if err != nil || !regexp.MustCompile(`^[a-f0-9]{64}$`).Match(policy) {
			t.Fatal("missing per-launch policy")
		}
		item["policy_sha256"] = string(policy)
		cases = append(cases, item)
	}
	writeReport(t, cases)
}

// Produce the same redacted shape from each local official direct reference.
// Run only alongside the full Linux integrity and gateway acceptance checks.
func TestLinuxProjection(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Fatal("requires Linux")
	}
	dir := os.Getenv("FIXTURE_REFERENCE")
	if dir == "" {
		t.Fatal("missing reference")
	}
	meta, err := readCaptureMetadata(dir)
	if err != nil || meta.BinaryHash != "046cfe6da4cb02263537141873d63f8a7b457062aabc4a47d99a08c37ccec51b" || meta.Version != "codex-cli 0.180.0" || meta.SourceBuildReceiptHash != "" || meta.ModelsHash != expectedModelsHash || meta.Commit != "cc8ab2ea5654c15673ca3095fee461c88429a0c3" || meta.TLSMode != recorderTLSMode() || meta.Recorder != "backend/tools/codexgolden" {
		t.Fatalf("wrong Linux receipt: %v", err)
	}
	var cases []map[string]any
	for _, sc := range directCases {
		item, err := projectDirectCase(dir, sc)
		if err != nil {
			t.Fatal(sc.Name, err)
		}
		cases = append(cases, item)
	}
	writeReport(t, cases)
}

func projectDirectCase(dir string, sc scenario) (map[string]any, error) {
	path := filepath.Join(dir, sc.Name+".jsonl")
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	// Match writeJSONL. Do not sort a damaged transcript back into order.
	if len(data) == 0 || data[len(data)-1] != '\n' {
		return nil, errors.New("missing JSONL terminator")
	}
	var rows []record
	for i, line := range bytes.Split(data[:len(data)-1], []byte("\n")) {
		if len(line) == 0 || len(line) >= 16<<20 {
			return nil, errors.New("invalid record size")
		}
		if _, err := nativeJSON(line); err != nil {
			return nil, err
		}
		var r record
		if err := json.Unmarshal(line, &r); err != nil {
			return nil, err
		}
		if r.Seq != i+1 {
			return nil, fmt.Errorf("invalid record sequence at line %d", i+1)
		}
		rows = append(rows, r)
	}
	return directProjection(sc, rows, filepath.Join(dir, "raw", sc.Name+"-ws-connections.json"))
}

// Offline calibration cannot create a reference receipt, even when it uses
// genuine synthetic evidence. A single scenario never passes the full gate.
func TestCalibrationProjection(t *testing.T) {
	dir := os.Getenv("FIXTURE_CALIBRATION_REFERENCE")
	if runtime.GOOS != "linux" || dir == "" {
		t.Fatal("requires Linux calibration input")
	}
	sc := directCases[0]
	item, err := projectDirectCase(dir, sc)
	if err != nil {
		t.Fatal(err)
	}
	writeProjection(t, map[string]any{"calibration_only": true, "sample": item})
}

// The enclosing synthetic prompt must match before allowing calendar fields
// in the immediately preceding generated context. No path, permission block,
// tool output, role, order, or user-supplied text is relaxed here.
var directCalendar = regexp.MustCompile("(?m)^  <current_date>([0-9]{4}-[0-9]{2}-[0-9]{2})</current_date>\n  <timezone>([a-zA-Z0-9_+./-]{1,80})</timezone>$")

func directContext(input []any) (string, error) {
	userText := func(item any) map[string]any {
		object, _ := item.(map[string]any)
		if object["type"] != "message" || object["role"] != "user" {
			return nil
		}
		blocks, _ := object["content"].([]any)
		if len(blocks) != 1 {
			return nil
		}
		block, _ := blocks[0].(map[string]any)
		if block["type"] != "input_text" {
			return nil
		}
		return block
	}
	var calendar string
	for i := 1; i < len(input); i++ {
		if userText(input[i])["text"] != "Reply with ok." {
			continue
		}
		block := userText(input[i-1])
		text, _ := block["text"].(string)
		if !strings.HasPrefix(text, "<environment_context>\n") || !strings.HasSuffix(text, "\n</environment_context>") {
			continue
		}
		match := directCalendar.FindAllStringSubmatch(text, -1)
		if len(match) != 1 || calendar != "" {
			return "", errors.New("ambiguous calendar")
		}
		if _, err := time.Parse(time.DateOnly, match[0][1]); err != nil {
			return "", err
		}
		calendar = directHash([]byte(match[0][0]))
		block["text"] = strings.Replace(text, match[0][0], "  <current_date><DATE></current_date>\n  <timezone><ZONE></timezone>", 1)
	}
	return calendar, nil
}

var directUA = regexp.MustCompile(`^(codex_exec/0[.]180[.]0 )\(([^();]+); ([a-zA-Z0-9_]+)\)( xterm-256color(?: \(codex_exec; 0[.]180[.]0\))?)$`)

func directHeaders(norm *referenceNormalizer, row map[string]any, r record) error {
	headers := make([]headerKV, 0, len(r.Headers))
	names := make([]string, 0, len(r.Headers))
	for _, h := range r.Headers {
		name := strings.ToLower(h.Name)
		names = append(names, name)
		switch name {
		case "user-agent":
			parts := directUA.FindStringSubmatch(h.Value)
			if len(parts) != 5 || row["client_version"] != nil {
				return errors.New("client version or shape")
			}
			mac := strings.HasPrefix(parts[2], "Mac OS ") || strings.HasPrefix(parts[2], "macOS ")
			if (runtime.GOOS == "darwin") != mac {
				return errors.New("client platform")
			}
			if runtime.GOARCH == "arm64" && parts[3] != "arm64" && parts[3] != "aarch64" || runtime.GOARCH == "amd64" && parts[3] != "x86_64" {
				return errors.New("client architecture")
			}
			row["client_version"] = "0.180.0"
			row["client_ua_sha256"] = directHash([]byte(h.Value))
			row["macos_client"] = mac
			h.Value = parts[1] + "(<OS>; <ARCH>)" + parts[4]
		case "version":
			if h.Value != "0.180.0" || row["version"] != nil {
				return errors.New("version")
			}
			row["version"] = "0.180.0"
		}
		h.Value = norm.value(rootReferencePath("header").child(name), h.Value).(string)
		headers = append(headers, h)
	}
	if r.Kind != "ws_message" && r.Target != "/oauth/token" && (row["client_version"] == nil || row["version"] == nil) {
		return errors.New("missing product version")
	}
	row["header_names"] = names
	row["headers_sha256"] = directDigest(headers)
	return nil
}

func checkDirectExportGuards(t *testing.T) {
	t.Helper()
	if !directWireFieldsAllowed([]headerKV{{Name: "Host"}}, "zstd") ||
		directWireFieldsAllowed([]headerKV{{Name: "host"}, {Name: "x-unseen"}}, "") ||
		directWireFieldsAllowed([]headerKV{{Name: "sec-websoc\u212aet-key"}}, "") ||
		directWireFieldsAllowed(nil, "unknown") {
		t.Fatal("direct transport export guard")
	}
	valid := func(kind, role any) bool {
		item := map[string]any{"type": kind, "role": role}
		return directPayloadFieldsAllowed(map[string]any{"input": []any{item}})
	}
	if !valid("message", "user") || !valid("additional_tools", "developer") || !valid("reasoning", nil) ||
		valid("unknown", nil) || valid("message", "unknown") || valid("message", nil) ||
		valid("additional_tools", "user") || valid("reasoning", "developer") || valid(nil, nil) ||
		valid([]any{"message"}, "user") || valid("message", map[string]any{}) ||
		directPayloadFieldsAllowed(map[string]any{"input": []any{}, "unknown": nil}) {
		t.Fatal("direct payload export guard")
	}
}

func TestDirectContext(t *testing.T) {
	checkDirectExportGuards(t)
	context := "<environment_context>\n  <current_date>2026-12-23</current_date>\n  <timezone>Etc/UTC</timezone>\n  <permission>no-write</permission>\n</environment_context>"
	block := func(role, text string) any {
		return map[string]any{"role": role, "type": "message", "content": []any{map[string]any{"type": "input_text", "text": text}}}
	}
	prompt := block("user", "Reply with ok.")
	for _, input := range [][]any{
		{block("user", context)},
		{block("developer", context), prompt},
		{block("user", context), block("user", "Reply with ok.\n")},
		{block("user", "prefix\n"+context), prompt},
		{map[string]any{"type": "function_call_output", "output": context}, prompt},
	} {
		before := directDigest(input)
		if got, err := directContext(input); err != nil || got != "" || directDigest(input) != before {
			t.Fatal("lookalike changed")
		}
	}
	for _, text := range []string{strings.Replace(context, "2026-12-23", "2026-11-31", 1), context + "\n" + context} {
		if _, err := directContext([]any{block("user", text), prompt}); err == nil {
			t.Fatal("accepted malformed calendar")
		}
	}
	var hash string
	for i, text := range []string{context, strings.Replace(context, "2026-12-23", "2026-12-24", 1), strings.Replace(context, "no-write", "write", 1)} {
		input := []any{block("user", text), prompt}
		d, err := directContext(input)
		if err != nil || d == "" {
			t.Fatal("missing calendar")
		}
		switch i {
		case 0:
			hash = directDigest(input)
		case 1:
			if directDigest(input) != hash {
				t.Fatal("date did not normalize")
			}
		case 2:
			if directDigest(input) == hash {
				t.Fatal("permission change masked")
			}
		}
	}
}
