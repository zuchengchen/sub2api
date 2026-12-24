//go:build linux

package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/Wei-Shaw/sub2api/internal/pkg/codextransport"
)

const rustTurnProxy = "http://127.0.0.1:4321"

func rustTurnQuery() codextransport.Request {
	return codextransport.Request{V: 1, Op: "http", Method: "POST", URL: "https://chatgpt.com" + rustTurnTarget,
		Proxy: rustTurnProxy, BodyLen: 2, Headers: [][2]string{{"version", codextransport.Version}},
		TimeoutMS: 5000, Scope: "turn-h1-v1:" + strings.Repeat("ab", 32)}
}

func rustTurnHead() rustHead {
	return rustHead{V: 1, Status: 200, Version: codextransport.Version, Protocol: "HTTP/1.1", Build: "codex-transport/0.1.0",
		Headers: [][2]string{{"content-type", "text/event-stream; charset=utf-8"}}}
}

func rustTurnEvents() []json.RawMessage {
	return []json.RawMessage{
		json.RawMessage("{\"type\":\"response.created\",\"response\":{\"id\":\"r_test\"}}"),
		json.RawMessage("{\"type\":\"response.completed\",\"response\":{\"id\":\"r_test\",\"status\":\"completed\",\"output\":[]}}"),
	}
}

func rustTurnSSE() []byte {
	events := rustTurnEvents()
	return []byte("event: response.created\ndata: " + string(events[0]) + "\n\nevent: response.completed\ndata: " + string(events[1]) + "\n\n")
}

func rustTurnSend(t *testing.T, w io.Writer, tag byte, body []byte) {
	t.Helper()
	require.NoError(t, rustSendFrame(w, tag, body))
}

func TestRustTurnRelayEOFAndK(t *testing.T) {
	// A local synthetic worker exercises both half-closes. Executable
	// attestation and distinct-process checks have their own tests.
	t.Setenv("CODEXGOLDEN_CUSTOM_CA", "")
	dir, err := os.MkdirTemp("", "cg-k-")
	require.NoError(t, err)
	defer os.RemoveAll(dir)
	sock := filepath.Join(dir, "worker")
	worker, err := net.ListenUnix("unix", &net.UnixAddr{Name: sock, Net: "unix"})
	require.NoError(t, err)
	defer worker.Close()
	deadline := time.Now().Add(5 * time.Second)
	require.NoError(t, worker.SetDeadline(deadline))
	peer, err := attestProcess(os.Getpid(), "")
	require.NoError(t, err)
	path := filepath.Join(dir, "relay")
	relay, err := newRustIPCRelay(path, sock, rustTurnProxy, peer)
	require.NoError(t, err)
	defer relay.listener.Close()
	gateway, err := net.DialUnix("unix", nil, &net.UnixAddr{Name: path, Net: "unix"})
	require.NoError(t, err)
	defer gateway.Close()
	require.NoError(t, gateway.SetDeadline(deadline))
	server, err := worker.AcceptUnix()
	require.NoError(t, err)
	defer server.Close()
	require.NoError(t, server.SetDeadline(deadline))
	send := func(from, to *net.UnixConn, tag byte, body []byte) {
		t.Helper()
		rustTurnSend(t, from, tag, body)
		got, payload, err := rustReadFrame(to, rustBodyLimit)
		require.NoError(t, err)
		require.Equal(t, tag, got)
		require.True(t, bytes.Equal(payload, body))
	}
	q := rustTurnQuery()
	send(gateway, server, 'Q', mustJSON(q))
	send(gateway, server, 'B', []byte("{}"))
	send(server, gateway, 'H', mustJSON(rustTurnHead()))
	stream := rustTurnSSE()
	send(server, gateway, 'D', stream[:8])
	send(server, gateway, 'D', stream[8:])
	send(server, gateway, 'F', nil)
	require.NoError(t, server.CloseWrite())
	var b [1]byte
	_, err = gateway.Read(b[:])
	require.ErrorIs(t, err, io.EOF)
	rustTurnSend(t, gateway, 'K', nil)
	require.NoError(t, gateway.CloseWrite())
	ack, err := io.ReadAll(server)
	require.NoError(t, err)
	require.Equal(t, []byte{'K', 0, 0, 0, 0}, ack)
	exchanges, err := relay.close()
	require.NoError(t, err)
	require.Len(t, exchanges, 1)
	e := exchanges[0]
	require.True(t, e.TurnConfirmed)
	require.Equal(t, fixtureSHA([]byte(q.Scope)), e.TurnScope)
	require.NotContains(t, string(mustJSON(e)), q.Scope)
	require.Equal(t, rustMessageHash(stream), e.Response)
}

func TestRustTurnRelayRejectsInvalidReceiptAndPreservesLegacy(t *testing.T) {
	t.Setenv("CODEXGOLDEN_CUSTOM_CA", "")
	ack := []byte{'K', 0, 0, 0, 0}
	check := func(q codextransport.Request, tail []byte, allowed, success bool) {
		t.Helper()
		var wire, forwarded bytes.Buffer
		rustTurnSend(t, &wire, 'Q', mustJSON(q))
		rustTurnSend(t, &wire, 'B', []byte("{}"))
		before := bytes.Clone(wire.Bytes())
		wire.Write(tail)
		var ready atomic.Bool
		ready.Store(allowed)
		var e rustIPCExchange
		err := e.forwardQueries(&wire, &forwarded, rustTurnProxy, &ready)
		if success {
			require.NoError(t, err)
			require.Equal(t, append(before, tail...), forwarded.Bytes())
		} else {
			require.Error(t, err)
			require.Equal(t, before, forwarded.Bytes(), "invalid K reached worker")
		}
		require.Equal(t, success && len(tail) > 0, e.TurnConfirmed)
		if q.Scope == "" {
			require.NotContains(t, string(mustJSON(e)), "turn_")
		}
	}
	q := rustTurnQuery()
	check(q, nil, false, true)
	check(q, ack, true, true)
	check(q, ack, false, false)
	for _, tail := range [][]byte{
		ack[:4], []byte("K\000\000\000\001x"), []byte("F\000\000\000\000"),
		append(bytes.Clone(ack), ack...), append(bytes.Clone(ack), 0),
	} {
		check(q, tail, true, false)
	}
	for _, mutate := range []func(*codextransport.Request){
		func(q *codextransport.Request) { q.Scope = "" },
		func(q *codextransport.Request) { q.Scope += "0" },
		func(q *codextransport.Request) { q.Scope = strings.ToUpper(q.Scope) },
		func(q *codextransport.Request) { q.Scope = "turn-h1-v1:" + strings.Repeat("g", 64) },
		func(q *codextransport.Request) { q.URL += "?query=1" },
		func(q *codextransport.Request) { q.Method = "GET" },
		func(q *codextransport.Request) { q.Headers = append(q.Headers, [2]string{"Connection", "close"}) },
	} {
		bad := rustTurnQuery()
		mutate(&bad)
		check(bad, ack, true, false)
	}
	legacy := rustTurnQuery()
	legacy.Scope = ""
	check(legacy, nil, false, true)
	t.Setenv("CODEXGOLDEN_CUSTOM_CA", "1")
	check(q, ack, true, false)
}

func TestRustTurnReceiptRequiresCompleteEventStream(t *testing.T) {
	stream := rustTurnSSE()
	require.True(t, rustTurnTerminal(stream))
	for _, invalid := range [][]byte{
		stream[:len(stream)-1],
		append(bytes.Clone(stream), stream...),
		bytes.Replace(stream, []byte("completed"), []byte("failed"), 1),
		bytes.Replace(stream, []byte("completed\""), []byte("incomplete\""), 1),
	} {
		require.False(t, rustTurnTerminal(invalid))
	}
	require.True(t, rustTurnHeaders(rustTurnHead()))
	for _, mutate := range []func(*rustHead){
		func(h *rustHead) { h.Status = 401 },
		func(h *rustHead) { h.Headers = append(h.Headers, [2]string{"Trailer", "X-Tail"}) },
		func(h *rustHead) { h.Headers = append(h.Headers, [2]string{"Upgrade", "h2c"}) },
		func(h *rustHead) { h.Protocol = "HTTP/2.0" },
		func(h *rustHead) { h.Headers = nil },
		func(h *rustHead) { h.Headers[0][1] = "application/json" },
		func(h *rustHead) { h.Headers = append(h.Headers, h.Headers[0]) },
		func(h *rustHead) { h.Headers = append(h.Headers, [2]string{"Content-Encoding", "identity"}) },
		func(h *rustHead) { h.Headers = append(h.Headers, [2]string{"Connection", "close"}) },
	} {
		h := rustTurnHead()
		mutate(&h)
		require.False(t, rustTurnHeaders(h))
	}
}

// One 426 tunnel and one H1 tunnel for two POSTs. Each POST still needs a
// distinct IPC exchange and its own raw delivered response on that socket.
func TestRustProofTurnTwoPOSTsOneWitnessedConnection(t *testing.T) {
	var zero uint64
	before := codextransport.Status{Mode: "all", Version: codextransport.Version, Protocol: codextransport.Version, Healthy: true, Build: rustTurnHead().Build}
	before.ActiveHTTP, before.ActiveWS, before.Queued = &zero, &zero, &zero
	p := rustProof{Contract: "rust_worker_v1", Scenario: "http_fallback_tool_loop", Mode: "passthrough", Trust: "system_roots_namespace",
		Worker: 88, Gateway: 99, Executable: strings.Repeat("b", 64), Started: 1, Completed: 2, Before: before, After: before}
	p.After.HTTP.RustAttempts, p.After.HTTP.RustResponses = 2, 2
	p.After.WS.RustAttempts, p.After.WS.RustResponses = 1, 1
	first := rustSocketEvidence{WorkerPID: p.Worker, Executable: p.Executable, Socket: "810", ProxySource: "127.0.0.1:4211",
		Proxy: "127.0.0.1:4212", UpstreamSource: "127.0.0.1:4213", Upstream: "127.0.0.1:4214", Authority: "chatgpt.com:443", Connection: 1}
	second := first
	second.Connection, second.Socket, second.UpstreamSource, second.ProxySource = 2, "811", "127.0.0.1:4215", "127.0.0.1:4216"
	p.Sockets = []rustSocketEvidence{first, second}
	var rows []record
	for i := 1; i <= 3; i++ {
		r := record{Hop: "gateway_upstream", Seq: i, Proto: "HTTP/1.1", Target: rustTurnTarget, Conn: 2, ConnReq: i - 1, Kind: "http_request", Method: "POST",
			TLS: &clientHello{Lane: "rustls", ServerName: "chatgpt.com"}}
		e := rustIPCExchange{Index: i, Worker: p.Worker, Gateway: p.Gateway, Build: before.Build, Version: before.Version, Authority: first.Authority,
			Proxy: first.Proxy, Protocol: r.Proto, Target: r.Target, Headers: rustWireHeaders(r), Finished: true, Status: 200, Op: "http"}
		if i == 1 {
			r.Kind, r.Method, r.Conn, r.ConnReq = "ws_handshake", "GET", 1, 1
			e.Status, e.Op = 426, "ws"
		} else {
			r.BodyJSON = mustJSON(map[string]any{"input": i})
			r.BodyWireLen = len(r.BodyJSON)
			e.Body, e.WireBytes, e.Chunks = rustMessageHash(r.BodyJSON), r.BodyWireLen, 2
			e.TurnScope = fixtureSHA([]byte(rustTurnQuery().Scope))
			e.TurnConfirmed = i == 2
		}
		e.Method = r.Method
		r.NativeResponse = &nativeResponseEvidence{RequestSeq: i, Conn: r.Conn, Status: e.Status, Complete: true}
		if i > 1 {
			r.NativeResponse.Events = rustTurnEvents()
		}
		var err error
		e.Response, err = rustResponseDigest(r, "")
		require.NoError(t, err)
		p.Exchanges = append(p.Exchanges, e)
		rows = append(rows, r)
	}
	require.NoError(t, p.validateScenario(rows, ""))
	t.Run("redacted failure counters", func(t *testing.T) {
		for _, tc := range []struct {
			field string
			value func(*codextransport.Status) *uint64
		}{
			{"blocked", func(s *codextransport.Status) *uint64 { return &s.Blocked }},
			{"http_errors", func(s *codextransport.Status) *uint64 { return &s.HTTP.TransportErrors }},
			{"ws_errors", func(s *codextransport.Status) *uint64 { return &s.WS.TransportErrors }},
		} {
			q := p
			*tc.value(&q.Before) = 7
			*tc.value(&q.After) = 7
			require.NoError(t, q.validateScenario(rows, ""))
			*tc.value(&q.After) = 8
			want := "missing Rust requests or unexpected transport errors: ipc=3 blocked=0->0 http_attempts=0->2 http_responses=0->2 http_errors=0->0 ws_attempts=0->1 ws_responses=0->1 ws_errors=0->0"
			require.EqualError(t, q.validateScenario(rows, ""), strings.Replace(want, tc.field+"=0->0", tc.field+"=7->8", 1))
		}
	})
	for _, mutate := range []func(*rustProof, []record){
		func(q *rustProof, _ []record) { q.Exchanges[1].TurnConfirmed = false },
		func(q *rustProof, _ []record) { q.Exchanges[1].TurnScope = "" },
		func(q *rustProof, _ []record) { q.Exchanges[2].TurnScope = strings.Repeat("f", 64) },
		func(q *rustProof, _ []record) { q.Exchanges[0].TurnConfirmed = true },
		func(q *rustProof, _ []record) { q.Trust = "custom_ca_rustls_h2" },
		func(q *rustProof, _ []record) { q.Exchanges[1].Response.SHA = strings.Repeat("f", 64) },
		func(q *rustProof, _ []record) { q.Exchanges = q.Exchanges[:2] },
		func(q *rustProof, _ []record) {
			q.Exchanges[1], q.Exchanges[2] = q.Exchanges[2], q.Exchanges[1]
			q.Exchanges[1].Index, q.Exchanges[2].Index = 2, 3
		},
		func(q *rustProof, _ []record) { q.After.HTTP.RustAttempts-- },
		func(_ *rustProof, r []record) { r[2].ConnReq = 1 },
		func(_ *rustProof, r []record) { r[2].ConnReq = 3 },
		func(_ *rustProof, r []record) { r[2].Conn = 3 },
	} {
		q := p
		q.Exchanges = append([]rustIPCExchange{}, p.Exchanges...)
		sample := append([]record{}, rows...)
		mutate(&q, sample)
		require.Error(t, q.validateScenario(sample, ""))
	}
	// The Go lane uses the very same physical-socket count and per-request totals.
	off := codextransport.Status{Mode: "off", Version: before.Version}
	g := goProof{Contract: "go_gateway_v1", Scenario: p.Scenario, Mode: p.Mode, Trust: p.Trust, Gateway: p.Worker, Executable: p.Executable,
		Raw: strings.Repeat("a", 64), Started: 1, Completed: 2, Sockets: p.Sockets, Before: off, After: off}
	for i := range rows {
		rows[i].TLS.Lane = "openssl"
	}
	g.After.HTTP.GoAttempts, g.After.WS.GoAttempts = 2, 1
	require.NoError(t, g.validate(rows))
	g.After.HTTP.GoAttempts--
	require.Error(t, g.validate(rows))
}
