//go:build linux

package main

import (
	"bytes"
	"encoding/json"
	"io"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/pkg/codextransport"
)

func TestRustProofRejectsErrorAfterCompletion(t *testing.T) {
	var frames bytes.Buffer
	add := func(tag byte, body string) {
		t.Helper()
		if err := rustSendFrame(&frames, tag, []byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	add('H', `{"v":1,"status":101,"version":"`+codextransport.Version+`","protocol":"HTTP/1.1","build":"codex-transport/0.1.0"}`)
	add('W', "")
	add('T', `{"type":"response.completed","note":"E"}`)
	ok := bytes.Clone(frames.Bytes())
	var good rustIPCExchange
	var dst bytes.Buffer
	if err := good.forwardResults(bytes.NewReader(ok), &dst); err != nil || !bytes.Equal(dst.Bytes(), ok) {
		t.Fatal("clean IPC shutdown did not preserve the exchange", err)
	}
	add('E', `{"code":"sensitive-test-value","unsent":false}`)
	var bad rustIPCExchange
	dst.Reset()
	err := bad.forwardResults(&frames, &dst)
	if err == nil || !strings.Contains(err.Error(), "error frame after 3") ||
		strings.Contains(err.Error(), "sensitive-test-value") || !bytes.Equal(dst.Bytes(), ok) {
		t.Fatal("late error was accepted, leaked or forwarded")
	}
}

func TestRustProofControlAndTruncation(t *testing.T) {
	good := []byte(`{
 "v":1,"status":200,"headers":[["x-note","0 errors\n--- FAIL: test"]],"version":"0.177.3",
 "protocol":"HTTP/1.1","build":"codex-transport/0.1.0"}`)
	var h rustHead
	if err := rustDecode(good, &h); err != nil || h.Status != 200 || h.Headers[0][1] != "0 errors\n--- FAIL: test" {
		t.Fatal("rejected valid multiline control")
	}
	for _, input := range [][]byte{good[:len(good)-1], append(bytes.Clone(good), good...), []byte(`{"v":1,"\u0076":1}`), []byte(`{"v":1,"unknown":1}`), []byte("{\"v\":1,\\\n\"v\":1}")} {
		if rustDecode(input, &h) == nil {
			t.Fatal("accepted corrupt or duplicate control")
		}
	}
	var wire bytes.Buffer
	if err := rustSendFrame(&wire, 'H', good); err != nil {
		t.Fatal(err)
	}
	for i := 1; i < wire.Len(); i++ {
		if _, _, err := rustReadFrame(bytes.NewReader(wire.Bytes()[:i]), rustControlLimit); err != io.ErrUnexpectedEOF {
			t.Fatalf("partial frame %d accepted: %v", i, err)
		}
	}
	if _, _, err := rustReadFrame(bytes.NewReader(wire.Bytes()), uint32(len(good)-1)); err == nil {
		t.Fatal("accepted oversized frame")
	}
	tag, payload, err := rustReadFrame(&wire, rustControlLimit)
	if err != nil || tag != 'H' || !bytes.Equal(payload, good) {
		t.Fatal("frame changed")
	}
}

func TestRustProofQueryBoundToProxyAndDestination(t *testing.T) {
	const proxy = "http://127.0.0.1:4321"
	q := codextransport.Request{V: 1, Op: "ws", Method: "GET", URL: "wss://chatgpt.com/backend-api/codex/responses",
		Headers: [][2]string{{"version", "0.177.3"}, {"x-note", "not a credential"}}, Proxy: proxy, Compress: true, TimeoutMS: 5000}
	var e rustIPCExchange
	if err := e.query(mustJSON(q), proxy); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(mustJSON(e)), "not a credential") {
		t.Fatal("leaked header into receipt")
	}
	for _, edit := range []func(*codextransport.Request){
		func(x *codextransport.Request) { x.Proxy = "http://127.0.0.1:4322" },
		func(x *codextransport.Request) { x.URL = "wss://another.invalid/backend-api/codex/responses" },
		func(x *codextransport.Request) { x.URL = "wss://chatgpt.com/backend-api/codex/responses#fragment" },
		func(x *codextransport.Request) { x.V = 2 },
		func(x *codextransport.Request) { x.BodyLen = 1 },
		func(x *codextransport.Request) { x.Compress = false },
	} {
		bad := q
		edit(&bad)
		if e.query(mustJSON(bad), proxy) == nil {
			t.Fatal("accepted different target or transport")
		}
	}
}

func TestRustProofComparedSSEIsByteExact(t *testing.T) {
	event := json.RawMessage(`{"type":"response.completed","text":"a\n\ndata: duplicate"}`)
	row := record{Seq: 3, Conn: 2, Kind: "http_request", Target: "/backend-api/codex/responses", NativeResponse: &nativeResponseEvidence{RequestSeq: 3, Conn: 2, Complete: true, Status: 200, Events: []json.RawMessage{event}}}
	data := []byte("event: response.completed\ndata: " + string(event) + "\n\n")
	e := rustIPCExchange{Status: 200, Finished: true, Chunks: 3, Response: rustMessageHash(data)}
	if err := validateRustResponses(row, e, nil, ""); err != nil {
		t.Fatal(err)
	}
	for _, bad := range [][]byte{data[:len(data)-1], append(bytes.Clone(data), data...), bytes.Replace(data, []byte("event: "), []byte("data: "), 1)} {
		changed := e
		changed.Response = rustMessageHash(bad)
		if validateRustResponses(row, changed, nil, "") == nil {
			t.Fatal("accepted missing or duplicate SSE")
		}
	}
	e.Finished = false
	if validateRustResponses(row, e, nil, "") == nil {
		t.Fatal("accepted transfer without F")
	}
}

func TestRustProofRequiresBoundWorkerAndBothNativeChannels(t *testing.T) {
	var zero uint64
	before := codextransport.Status{Mode: "all", Version: codextransport.Version, Protocol: codextransport.Version, Build: "codex-transport/0.1.0", Healthy: true}
	before.ActiveHTTP, before.ActiveWS, before.Queued = &zero, &zero, &zero
	after := before
	after.HTTP.RustAttempts, after.HTTP.TransportErrors = 1, 1
	after.WS.RustAttempts, after.WS.TransportErrors = 1, 1
	worker := strings.Repeat("b", 64)
	first := rustSocketEvidence{WorkerPID: 88, Executable: worker, Socket: "810", ProxySource: "127.0.0.1:4211", Proxy: "127.0.0.1:4212", UpstreamSource: "127.0.0.1:4213", Upstream: "127.0.0.1:4214", Authority: "chatgpt.com:443", Connection: 1}
	second := first
	second.Connection, second.Socket, second.UpstreamSource, second.ProxySource = 2, "811", "127.0.0.1:4215", "127.0.0.1:4216"
	p := rustProof{Contract: "rust_worker_v1", Scenario: "native", Mode: "passthrough", Trust: "system_roots_namespace",
		Worker: 88, Gateway: 99, Executable: worker, Started: 1, Completed: 2, Sockets: []rustSocketEvidence{first, second}, Before: before, After: after}
	if err := p.validateNative(); err != nil {
		t.Fatal(err)
	}
	for _, edit := range []func(*rustProof){
		func(q *rustProof) { q.Worker = q.Gateway },
		func(q *rustProof) { q.After.HTTP.GoAttempts++ },
		func(q *rustProof) { q.After.WS.RustAttempts = 0 },
		func(q *rustProof) { q.After.Fallback++ },
		func(q *rustProof) { q.Sockets = q.Sockets[:1] },
		func(q *rustProof) { q.Sockets[1].Socket = first.Socket },
		func(q *rustProof) { q.Sockets[1].Upstream = "192.0.2.1:443" },
	} {
		q := p
		q.Sockets = append([]rustSocketEvidence{}, p.Sockets...)
		edit(&q)
		if q.validateNative() == nil {
			t.Fatal("accepted missing or bypassed native probe")
		}
	}
}

func TestRustProofWSRequiresReceiptsAndOrderedEvents(t *testing.T) {
	row := record{Kind: "ws_handshake", Conn: 8, Seq: 7}
	created := json.RawMessage(`{"type":"response.created","response":{"id":"res_test"}}`)
	completed := json.RawMessage(`{"type":"response.completed","response":{"id":"res_test","status":"completed","output":[]}}`)
	request := json.RawMessage(`{"type":"response.create","generate":false,"input":[]}`)
	turn := record{Seq: 8, Conn: 8, Kind: "ws_message", BodyJSON: request, Frame: &frameInfo{Opcode: 1, Masked: true, Fragments: 1, WireLen: 100},
		NativeResponse: &nativeResponseEvidence{Conn: 8, RequestSeq: 8, Complete: true, Status: 200, Events: []json.RawMessage{created, completed}}}
	e := rustIPCExchange{Status: 101, Writes: 1, Outgoing: []rustMessage{rustMessageHash(request)}, Incoming: []rustMessage{rustMessageHash(created), rustMessageHash(completed)}}
	if err := validateRustResponses(row, e, []record{turn}, ""); err != nil {
		t.Fatal(err)
	}
	for _, edit := range []func(*rustIPCExchange){
		func(x *rustIPCExchange) { x.Writes = 0 },
		func(x *rustIPCExchange) { x.Writes = 2 },
		func(x *rustIPCExchange) { x.Outgoing = nil },
		func(x *rustIPCExchange) { x.Incoming = x.Incoming[:1] },
		func(x *rustIPCExchange) { x.Incoming = []rustMessage{x.Incoming[1], x.Incoming[0]} },
		func(x *rustIPCExchange) { x.Incoming = append(x.Incoming, x.Incoming[1]) },
	} {
		bad := e
		edit(&bad)
		if validateRustResponses(row, bad, []record{turn}, "") == nil {
			t.Fatal("accepted missing, duplicate or reordered WS evidence")
		}
	}
}
