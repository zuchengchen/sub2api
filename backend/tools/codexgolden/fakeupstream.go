//go:build linux

package main

import (
	"bufio"
	"bytes"
	"compress/flate"
	"crypto/sha1"
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/klauspost/compress/zstd"
)

// scenario controls how the fake upstream answers.
type scenario struct {
	NativeState bool // require encrypted reasoning to survive the scripted tool continuation
	Name        string
	// RejectWebSocket answers every upgrade with 426 so Codex falls back to
	// HTTP SSE for the rest of the session.
	RejectWebSocket bool
	// ToolLoop makes the first real turn return an exec_command function call
	// so the recording includes the in-turn follow-up request.
	ToolLoop bool
	// UnauthorizedUntilRefresh answers 401 to Responses requests until Codex
	// has refreshed its token against POST /oauth/token, so the recording
	// includes the unauthorized-recovery refresh request.
	UnauthorizedUntilRefresh bool
	// Compaction forces the CLI's auto-compaction threshold after a tool turn.
	Compaction bool
}

// headerKV preserves the exact wire name casing and order.
type headerKV struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// record is one client→server unit observed on the wire.
type record struct {
	requestObservedAtUnixNano int64
	NativeResponse            *nativeResponseEvidence `json:"native_response,omitempty"`
	H2                        *h2Observation          `json:"h2,omitempty"`
	Hop                       string                  `json:"hop,omitempty"`
	TLS                       *clientHello            `json:"tls,omitempty"`
	Seq                       int                     `json:"seq"`
	Conn                      int                     `json:"conn"`
	ConnReq                   int                     `json:"conn_request_index"`
	Kind                      string                  `json:"kind"` // http_request | ws_handshake | ws_message
	Method                    string                  `json:"method,omitempty"`
	Target                    string                  `json:"target,omitempty"`
	Proto                     string                  `json:"proto,omitempty"`
	Headers                   []headerKV              `json:"headers,omitempty"`
	BodyEncoding              string                  `json:"body_encoding,omitempty"`
	BodyWireLen               int                     `json:"body_wire_len,omitempty"`
	BodyJSON                  json.RawMessage         `json:"body_json,omitempty"`
	BodyText                  string                  `json:"body_text,omitempty"`
	Frame                     *frameInfo              `json:"frame,omitempty"`
}

type frameInfo struct {
	Opcode     int  `json:"opcode"`
	Fragments  int  `json:"fragments"`
	Masked     bool `json:"masked"`
	Compressed bool `json:"compressed"`
	WireLen    int  `json:"wire_len"`
}

// upstreamOptions configures what the fake ChatGPT backend answers beyond the
// scripted Responses turns.
type upstreamOptions struct {
	// WorkspaceOrigin is returned as workspace_backend_origin from
	// /wham/accounts/check. Codex rewrites the Responses provider origin to it
	// (must be https).
	WorkspaceOrigin string
	// ModelsJSON is served for GET /codex/models (404 when empty, so Codex
	// falls back to its bundled catalog).
	ModelsJSON []byte
	// Hold the first model response until both independent CLI startup reads
	// arrive. The default provider deliberately does not serialize these reads.
	// Timeout is a fixture failure, never an extra synthesized request.
	ModelsBarrier bool
	// TLS terminates TLS on the listener when set.
	TLS *tls.Config
	// OnHello observes every TLS ClientHello before the handshake.
	OnHello func(*clientHello)
	// ProductPeer runs after the upstream TLS handshake and before any
	// application bytes are accepted. Direct reference and CLI bootstrap
	// connections never participate in the candidate tunnel witness.
	ProductPeer func(id int, conn net.Conn, sni string) error
	// Candidate captures route only the real CLI's core requests through the
	// local gateway. Upstream connections (different SNI) are always recorded.
	RouteRequest func(net.Conn, *bufio.Reader, string, string, string, []headerKV) (handled, done bool)
}

type fakeUpstream struct {
	refreshClaim        *wsRefreshClaim
	h2NativeWrites      map[nativeH2Key]bool
	ln                  net.Listener
	scenario            scenario
	opts                upstreamOptions
	mu                  sync.Mutex
	records             []record
	captureErrors       []error
	h2ReadEnds          map[int]*h2ReadEnd
	wsCaptures          map[int]*wsConnectionEvidence
	connHops            map[int]string
	connHellos          map[int]*clientHello
	seq                 int
	connSeq             atomic.Int64
	respSeq             atomic.Int64
	upgrade426Mu        sync.Mutex
	upgrade426Responses int64
	toolSent            atomic.Bool
	wg                  sync.WaitGroup
	// refreshedAccess is the access token issued by /oauth/token.
	refreshedAccess     atomic.Value
	modelsArrived       atomic.Int32
	modelsReady         chan struct{}
	modelsBarrierFailed atomic.Bool
}

// The peer can finish handling a 426 before Write returns here. Publish the
// successful write and its evidence together to the ingress snapshots. Keep
// this mutex separate from mu, which must stay available during network I/O.
func (f *fakeUpstream) writeUpgrade426(c net.Conn, seq, conn int) error {
	const rejection = "HTTP/1.1 426 Upgrade Required\r\ncontent-length: 0\r\n\r\n"
	f.upgrade426Mu.Lock()
	defer f.upgrade426Mu.Unlock()
	err := writeFixtureBytes(c, []byte(rejection))
	f.nativeEvidence(seq, conn, http.StatusUpgradeRequired, nil, err == nil, err)
	if err == nil {
		f.upgrade426Responses++
	}
	return err
}

func (f *fakeUpstream) upgrade426Count() int64 {
	f.upgrade426Mu.Lock()
	defer f.upgrade426Mu.Unlock()
	return f.upgrade426Responses
}

func newFakeUpstream(sc scenario, opts upstreamOptions) (*fakeUpstream, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	f := &fakeUpstream{refreshClaim: newWSRefreshClaim(sc), ln: ln, scenario: sc, opts: opts, connHops: make(map[int]string), connHellos: make(map[int]*clientHello), modelsReady: make(chan struct{})}
	go f.serve()
	return f, nil
}

func (f *fakeUpstream) port() int { return tcpPort(f.ln.Addr()) }

// tcpPort returns the port of a TCP listener address, or 0 for other address
// types (every listener here is opened with net.Listen("tcp", ...)).
func tcpPort(addr net.Addr) int {
	tcp, ok := addr.(*net.TCPAddr)
	if !ok {
		return 0
	}
	return tcp.Port
}

func (f *fakeUpstream) close() []record {
	_ = f.ln.Close()
	done := make(chan struct{})
	go func() { f.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]record(nil), f.records...)
}

func (f *fakeUpstream) add(r record) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.seq++
	r.Seq = f.seq
	r.requestObservedAtUnixNano = time.Now().UnixNano()
	r.Hop = f.connHops[r.Conn]
	if hello := f.connHellos[r.Conn]; hello != nil {
		shape := *hello
		shape.Raw = ""
		r.TLS = &shape
	}
	f.records = append(f.records, r)
	return r.Seq
}

func (f *fakeUpstream) serve() {
	for {
		c, err := f.ln.Accept()
		if err != nil {
			return
		}
		f.wg.Add(1)
		go func() {
			defer f.wg.Done()
			defer func() { _ = c.Close() }()
			conn := net.Conn(c)
			front := false
			var capturedHello *clientHello
			if f.opts.TLS != nil {
				pc, hello, err := peekClientHello(c)
				if err != nil {
					return
				}
				if hello != nil && f.opts.OnHello != nil {
					f.opts.OnHello(hello)
				}
				capturedHello = hello
				front = hello != nil && hello.ServerName == "localhost" && f.opts.RouteRequest != nil
				tc := tls.Server(pc, f.opts.TLS)
				_ = tc.SetDeadline(time.Now().Add(10 * time.Second))
				if err := tc.Handshake(); err != nil {
					return
				}
				_ = tc.SetDeadline(time.Time{})
				conn = tc
			}
			id := int(f.connSeq.Add(1))
			if f.opts.ProductPeer != nil && !front {
				if capturedHello == nil || f.opts.RouteRequest == nil {
					f.captureError(errors.New("missing product connection metadata"))
					return
				}
				if err := f.opts.ProductPeer(id, conn, capturedHello.ServerName); err != nil {
					f.captureError(err)
					return
				}
			}
			f.mu.Lock()
			f.connHellos[id] = capturedHello
			if f.opts.RouteRequest != nil {
				f.connHops[id] = "gateway_upstream"
				if front {
					f.connHops[id] = "cli_bootstrap"
				}
			}
			f.mu.Unlock()
			if tc, ok := conn.(*tls.Conn); ok && tc.ConnectionState().NegotiatedProtocol == "h2" {
				f.serveH2(conn, id, front)
			} else {
				f.handleConn(conn, id, front)
			}
		}()
	}
}

// coreHellos projects actual socket ClientHellos onto the same product-owned
// endpoints as the gateway comparison. Bootstrap TLS is retained separately.
func (f *fakeUpstream) coreHellos() []map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	set := newHelloSet()
	seen := make(map[int]bool)
	for _, rec := range f.records {
		if !seen[rec.Conn] && (gatewayCoreTarget(rec.Target) || rec.Kind == "ws_message") {
			if hello := f.connHellos[rec.Conn]; hello != nil {
				set.add(hello)
				seen[rec.Conn] = true
			}
		}
	}
	return set.export()
}

// prefixConn replays already-read bytes before reading from the socket.
type prefixConn struct {
	net.Conn
	r io.Reader
}

func (p *prefixConn) Read(b []byte) (int, error) { return p.r.Read(b) }

// peekClientHello reads the first TLS record, parses it, and returns a conn
// that replays it so the real handshake can proceed.
func peekClientHello(c net.Conn) (net.Conn, *clientHello, error) {
	_ = c.SetReadDeadline(time.Now().Add(10 * time.Second))
	br := bufio.NewReader(c)
	rec, err := readTLSRecord(br)
	_ = c.SetReadDeadline(time.Time{})
	if err != nil {
		return nil, nil, err
	}
	hello, _ := parseClientHello(rec)
	// br may hold bytes past the record; keep reading through it.
	return &prefixConn{Conn: c, r: io.MultiReader(bytes.NewReader(rec), br)}, hello, nil
}

func (f *fakeUpstream) handleConn(c net.Conn, connID int, front bool) {
	f.handleObservedConn(c, connID, front, nil)
}
func (f *fakeUpstream) handleObservedConn(c net.Conn, connID int, front bool, observation *h2Observation) {
	br := bufio.NewReader(c)
	for reqIdx := 1; ; reqIdx++ {
		_ = c.SetReadDeadline(time.Now().Add(120 * time.Second))
		method, target, proto, headers, err := readRequestHead(br)
		if err != nil {
			return
		}
		if front && f.opts.RouteRequest != nil {
			handled, done := f.opts.RouteRequest(c, br, method, target, proto, headers)
			if done {
				return
			}
			if handled {
				continue
			}
		}
		get := func(name string) string {
			for _, h := range headers {
				if strings.EqualFold(h.Name, name) {
					return h.Value
				}
			}
			return ""
		}
		if strings.EqualFold(get("upgrade"), "websocket") {
			requestSeq := f.add(record{Conn: connID, ConnReq: reqIdx, Kind: "ws_handshake", Method: method, Target: target, Proto: proto, Headers: headers})
			if f.scenario.RejectWebSocket {
				if err := f.writeUpgrade426(c, requestSeq, connID); err != nil {
					f.captureError(fmt.Errorf("incomplete synthetic 426 response: %w", err))
					return
				}
				continue
			}
			if f.scenario.UnauthorizedUntilRefresh && !f.authorizedAfterRefresh(get("authorization")) {
				err := writeJSONResponse(c, 401, []byte(`{"error":{"message":"token expired","type":"invalid_request_error","code":"token_expired"}}`))
				f.nativeEvidence(requestSeq, connID, 401, nil, err == nil, err)
				if err != nil {
					f.captureError(fmt.Errorf("incomplete synthetic 401 upgrade response: %w", err))
					return
				}
				continue
			}
			if f.refreshClaim != nil {
				if err := f.refreshClaim.beforeUpgrade(requestSeq, connID, 5*time.Second); err != nil {
					f.captureError(err)
					return
				}
			}
			f.serveWebSocket(c, br, connID, get("sec-websocket-key"), get("sec-websocket-extensions"), requestSeq)
			return
		}
		body, wireLen, err := readBody(br, get("content-length"), get("transfer-encoding"))
		if err != nil {
			return
		}
		rec := record{Conn: connID, ConnReq: reqIdx, Kind: "http_request", Method: method, Target: target, Proto: proto, Headers: headers, BodyWireLen: wireLen}
		enc := strings.ToLower(strings.TrimSpace(get("content-encoding")))
		rec.BodyEncoding = enc
		if enc == "zstd" && len(body) > 0 {
			if dec, derr := zstdDecode(body); derr == nil {
				body = dec
			}
		}
		setBody(&rec, body)
		if observation != nil {
			rec.Proto = "HTTP/2.0"
			rec.Headers = observation.Headers
			rec.ConnReq = observation.RequestIndex
			rec.H2 = observation
		}
		requestSeq := f.add(rec)

		path := target
		if i := strings.IndexByte(path, '?'); i >= 0 {
			path = path[:i]
		}
		switch {
		case method == "POST" && strings.HasSuffix(path, "/oauth/token"):
			access := fakeJWT(map[string]any{"exp": 4102444800, "golden_refreshed": true, "https://api.openai.com/auth": goldenAuthClaims()})
			f.refreshedAccess.Store(access)
			tok, _ := json.Marshal(map[string]any{
				"id_token":      fakeJWT(map[string]any{"email": "golden@example.com", "exp": 4102444800, "https://api.openai.com/auth": goldenAuthClaims()}),
				"access_token":  access,
				"refresh_token": "rt-golden-2",
			})
			// Retain the response status and delivery evidence, never token bytes.
			err := writeJSONResponse(c, 200, tok)
			f.nativeEvidence(requestSeq, connID, 200, nil, err == nil, err)
			if err != nil {
				f.captureError(fmt.Errorf("incomplete synthetic refresh response: %w", err))
				return
			}
		case method == "POST" && strings.HasSuffix(path, "/responses") && f.scenario.UnauthorizedUntilRefresh && !f.authorizedAfterRefresh(get("authorization")):
			err := writeJSONResponse(c, 401, []byte(`{"error":{"message":"token expired","type":"invalid_request_error","code":"token_expired"}}`))
			f.nativeEvidence(requestSeq, connID, 401, nil, err == nil, err)
		case method == "POST" && strings.HasSuffix(path, "/responses"):
			f.writeSSE(c, requestSeq, connID, f.scriptedEvents(body))
		case method == "GET" && strings.HasSuffix(path, "/wham/accounts/check"):
			writeJSONResponse(c, 200, f.accountsCheck())
		case method == "GET" && strings.HasSuffix(path, "/codex/models") && len(f.opts.ModelsJSON) > 0:
			if f.opts.ModelsBarrier {
				if f.modelsArrived.Add(1) == 2 {
					close(f.modelsReady)
				}
				select {
				case <-f.modelsReady:
				case <-time.After(2 * time.Second):
					f.modelsBarrierFailed.Store(true)
				}
			}
			writeJSONResponse(c, 200, f.opts.ModelsJSON)
		default:
			writeJSONResponse(c, 404, []byte("{}"))
		}
	}
}

func (f *fakeUpstream) captureError(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.captureErrors = append(f.captureErrors, err)
}

func (f *fakeUpstream) validateModelsBarrier() error {
	f.mu.Lock()
	err := errors.Join(f.captureErrors...)
	for _, row := range f.records {
		if row.Kind == "ws_handshake" {
			err = errors.Join(err, validateWSHandshakeOutcome(row))
			if row.NativeResponse != nil && row.NativeResponse.Status == 101 && f.wsCaptures[row.Conn] == nil {
				err = errors.Join(err, fmt.Errorf("successful WebSocket connection %d lacks lifecycle evidence", row.Conn))
			}
		}
	}
	for id, capture := range f.wsCaptures {
		if capture.End == "" {
			err = errors.Join(err, fmt.Errorf("WebSocket connection %d has incomplete close evidence", id))
		}
	}
	f.mu.Unlock()
	if err != nil {
		return err
	}
	if f.opts.ModelsBarrier && (f.modelsArrived.Load() != 2 || f.modelsBarrierFailed.Load()) {
		return fmt.Errorf("models startup barrier failed: arrivals=%d timed_out=%v", f.modelsArrived.Load(), f.modelsBarrierFailed.Load())
	}
	return nil
}

// Preserve the association before aggregation so every handshake can be tied
// to the raw requests on that socket, including auxiliary/bootstrap traffic.
func (f *fakeUpstream) tlsConnections() map[int]*clientHello {
	f.mu.Lock()
	defer f.mu.Unlock()
	result := make(map[int]*clientHello, len(f.connHellos))
	for id, hello := range f.connHellos {
		result[id] = hello
	}
	return result
}

// Retain close-boundary decisions beside raw socket evidence, including idle
// negotiated HTTP/2 connections that never carried a request.
func (f *fakeUpstream) h2ConnectionEnds() map[int]*h2ReadEnd {
	f.mu.Lock()
	defer f.mu.Unlock()
	result := map[int]*h2ReadEnd{}
	for id, end := range f.h2ReadEnds {
		value := *end
		value.PendingStreams = append([]uint32(nil), end.PendingStreams...)
		value.Frames = make([]h2FrameSummary, len(end.Frames))
		for i, frame := range end.Frames {
			value.Frames[i] = frame.clone()
		}
		result[id] = &value
	}
	return result
}

func (f *fakeUpstream) authorizedAfterRefresh(authorization string) bool {
	access, _ := f.refreshedAccess.Load().(string)
	return access != "" && authorization == "Bearer "+access
}

func writeJSONResponse(c net.Conn, status int, body []byte) error {
	text := map[int]string{200: "OK", 401: "Unauthorized", 404: "Not Found"}[status]
	head := []byte(fmt.Sprintf("HTTP/1.1 %d %s\r\ncontent-type: application/json\r\ncontent-length: %d\r\n\r\n", status, text, len(body)))
	if err := writeFixtureBytes(c, head); err != nil {
		return err
	}
	return writeFixtureBytes(c, body)
}

// accountsCheck answers workspace discovery for the synthetic account so the
// Codex turn can start (see app-server workspace_routing.rs).
func (f *fakeUpstream) accountsCheck() []byte {
	origin := f.opts.WorkspaceOrigin
	if origin == "" {
		origin = "NO_CONSTRAINT"
	}
	body, _ := json.Marshal(map[string]any{
		"accounts": []any{map[string]any{
			"id":                       "acct-golden",
			"plan_type":                "plus",
			"workspace_backend_origin": origin,
			"account_routing_override": "NO_CONSTRAINT",
			"name":                     nil,
			"structure":                "personal",
		}},
		"account_ordering":   []string{"acct-golden"},
		"default_account_id": "acct-golden",
	})
	return body
}

func setBody(rec *record, body []byte) {
	if len(body) == 0 {
		return
	}
	if json.Valid(body) {
		rec.BodyJSON = append(json.RawMessage(nil), body...)
		return
	}
	rec.BodyText = string(body)
}

func readRequestHead(br *bufio.Reader) (method, target, proto string, headers []headerKV, err error) {
	line, err := br.ReadString('\n')
	if err != nil {
		return "", "", "", nil, err
	}
	parts := strings.SplitN(strings.TrimRight(line, "\r\n"), " ", 3)
	if len(parts) != 3 {
		return "", "", "", nil, fmt.Errorf("bad request line %q", line)
	}
	method, target, proto = parts[0], parts[1], parts[2]
	for {
		l, rerr := br.ReadString('\n')
		if rerr != nil {
			return "", "", "", nil, rerr
		}
		l = strings.TrimRight(l, "\r\n")
		if l == "" {
			break
		}
		name, value, ok := strings.Cut(l, ":")
		if !ok {
			continue
		}
		headers = append(headers, headerKV{Name: name, Value: strings.TrimSpace(value)})
	}
	return method, target, proto, headers, nil
}

func readBody(br *bufio.Reader, contentLength, transferEncoding string) ([]byte, int, error) {
	if strings.Contains(strings.ToLower(transferEncoding), "chunked") {
		var out bytes.Buffer
		wire := 0
		for {
			line, err := br.ReadString('\n')
			if err != nil {
				return nil, 0, err
			}
			wire += len(line)
			sizeStr, _, _ := strings.Cut(strings.TrimRight(line, "\r\n"), ";")
			size, err := strconv.ParseInt(strings.TrimSpace(sizeStr), 16, 64)
			if err != nil {
				return nil, 0, err
			}
			if size == 0 {
				// trailers until blank line
				for {
					t, terr := br.ReadString('\n')
					if terr != nil {
						return nil, 0, terr
					}
					wire += len(t)
					if strings.TrimRight(t, "\r\n") == "" {
						break
					}
				}
				return out.Bytes(), wire, nil
			}
			if _, err := io.CopyN(&out, br, size); err != nil {
				return nil, 0, err
			}
			crlf := make([]byte, 2)
			if _, err := io.ReadFull(br, crlf); err != nil {
				return nil, 0, err
			}
			wire += int(size) + 2
		}
	}
	n, _ := strconv.Atoi(strings.TrimSpace(contentLength))
	if n <= 0 {
		return nil, 0, nil
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(br, buf); err != nil {
		return nil, 0, err
	}
	return buf, n, nil
}

func zstdDecode(b []byte) ([]byte, error) {
	d, err := zstd.NewReader(nil)
	if err != nil {
		return nil, err
	}
	defer d.Close()
	return d.DecodeAll(b, nil)
}

// scriptedEvents returns the Responses events for one request body.
func (f *fakeUpstream) scriptedEvents(body []byte) []map[string]any {
	var req struct {
		Generate *bool            `json:"generate"`
		Input    []map[string]any `json:"input"`
	}
	_ = json.Unmarshal(body, &req)
	id := fmt.Sprintf("resp_golden_%03d", f.respSeq.Add(1))
	created := map[string]any{"type": "response.created", "response": map[string]any{"id": id}}
	usage := map[string]any{
		"input_tokens": 10, "input_tokens_details": map[string]any{"cached_tokens": 0},
		"output_tokens": 2, "output_tokens_details": map[string]any{"reasoning_tokens": 0},
		"total_tokens": 12,
	}
	completed := map[string]any{"type": "response.completed", "response": map[string]any{"id": id, "status": "completed", "output": []any{}, "usage": usage}}
	if req.Generate != nil && !*req.Generate {
		return []map[string]any{created, completed}
	}
	compaction := false
	for _, item := range req.Input {
		if item["type"] == "compaction_trigger" {
			compaction = true
		}
	}
	if compaction {
		item := map[string]any{"type": "compaction", "id": "cmp_golden_" + id, "encrypted_content": "golden-compaction"}
		completed["response"].(map[string]any)["output"] = []any{item}
		return []map[string]any{created,
			{"type": "response.output_item.added", "output_index": 0, "item": item},
			{"type": "response.output_item.done", "output_index": 0, "item": item},
			completed}
	}
	reasoning := map[string]any{"type": "reasoning", "id": "rs_golden_" + id, "summary": []any{}, "encrypted_content": "golden-reasoning-" + id}
	hasToolOutput := false
	for _, item := range req.Input {
		if t, _ := item["type"].(string); t == "function_call_output" || t == "custom_tool_call_output" {
			hasToolOutput = true
		}
	}
	if f.scenario.ToolLoop && !hasToolOutput && f.toolSent.CompareAndSwap(false, true) {
		call, ok := goldenDeclaredToolCall(body, id)
		if !ok {
			return []map[string]any{created, {"type": "response.failed", "response": map[string]any{"id": id, "status": "failed", "error": map[string]any{"code": "fixture_tool_not_declared", "message": "the fixture requires declared exec_command or code-mode exec"}}}}
		}
		completed["response"].(map[string]any)["output"] = []any{reasoning, call}
		return []map[string]any{created,
			{"type": "response.output_item.added", "output_index": 0, "item": reasoning},
			{"type": "response.output_item.done", "output_index": 0, "item": reasoning},
			{"type": "response.output_item.added", "output_index": 1, "item": call},
			{"type": "response.output_item.done", "output_index": 1, "item": call},
			completed}
	}
	msg := map[string]any{
		"type": "message", "id": "msg_golden_" + id, "role": "assistant", "status": "completed", "phase": "final_answer", "encrypted_content": "golden-message-" + id,
		"content": []any{map[string]any{"type": "output_text", "text": "ok", "annotations": []any{}}},
	}
	completed["response"].(map[string]any)["output"] = []any{reasoning, msg}
	return []map[string]any{created,
		{"type": "response.output_item.added", "output_index": 0, "item": reasoning},
		{"type": "response.output_item.done", "output_index": 0, "item": reasoning},
		{"type": "response.output_item.added", "output_index": 1, "item": msg},
		{"type": "response.output_text.delta", "output_index": 1, "content_index": 0, "delta": "ok"},
		{"type": "response.output_item.done", "output_index": 1, "item": msg},
		completed}
}

func (f *fakeUpstream) writeSSE(c net.Conn, requestSeq, connID int, events []map[string]any) {
	var sent []json.RawMessage
	err := writeFixtureBytes(c, []byte("HTTP/1.1 200 OK\r\ncontent-type: text/event-stream\r\ntransfer-encoding: chunked\r\nx-codex-turn-state: golden-turn-state\r\n\r\n"))
	if err != nil {
		f.nativeEvidence(requestSeq, connID, 200, sent, false, err)
		return
	}
	for _, ev := range events {
		data, _ := json.Marshal(ev)
		chunk := fmt.Sprintf("event: %s\ndata: %s\n\n", ev["type"], data)
		if err = writeFixtureBytes(c, []byte(fmt.Sprintf("%x\r\n%s\r\n", len(chunk), chunk))); err != nil {
			f.nativeEvidence(requestSeq, connID, 200, sent, false, err)
			return
		}
		sent = append(sent, append(json.RawMessage(nil), data...))
	}
	err = writeFixtureBytes(c, []byte("0\r\n\r\n"))
	f.nativeEvidence(requestSeq, connID, 200, sent, err == nil, err)
}

const wsGUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"

func (f *fakeUpstream) serveWebSocket(c net.Conn, br *bufio.Reader, connID int, key, offeredExt string, requestSeq int) {
	sum := sha1.Sum([]byte(key + wsGUID))
	accept := base64.StdEncoding.EncodeToString(sum[:])
	deflate := strings.Contains(strings.ToLower(offeredExt), "permessage-deflate")
	resp := "HTTP/1.1 101 Switching Protocols\r\nupgrade: websocket\r\nconnection: Upgrade\r\nsec-websocket-accept: " + accept + "\r\nx-codex-turn-state: golden-turn-state\r\n"
	if deflate {
		resp += "sec-websocket-extensions: permessage-deflate\r\n"
	}
	resp += "\r\n"
	err := writeFixtureBytes(c, []byte(resp))
	// Direct frame-reader unit fixtures use requestSeq=0. Every real recorder
	// entry passes its observed handshake sequence and must retain the outcome.
	if requestSeq > 0 {
		f.nativeEvidence(requestSeq, connID, 101, nil, err == nil, err)
	}
	if err != nil {
		f.captureError(fmt.Errorf("incomplete synthetic 101 response: %w", err))
		return
	}
	inflate := &inflater{}
	f.startWSCapture(connID)
	reader := &wsClientMessageReader{br: br, deflate: deflate, onFrame: func(frame wsFrameEvidence) error { return f.observeWSFrame(connID, frame) }}
	end := "returned"
	var endErr error
	defer func() { f.finishWSCapture(connID, end, endErr, reader.info.Fragments) }()
	for {
		_ = c.SetReadDeadline(time.Now().Add(120 * time.Second))
		msg, info, err := reader.Read()
		if err != nil {
			endErr = err
			if errors.Is(err, io.EOF) {
				end = "eof"
				return
			}
			end = "read_error"
			f.captureError(fmt.Errorf("WebSocket capture connection %d: %w", connID, err))
			var protocolErr *wsProtocolError
			if errors.As(err, &protocolErr) {
				end = "protocol_error"
				if writeErr := f.writeWSControl(c, connID, 8, []byte{0x03, 0xea}); writeErr != nil {
					f.captureError(writeErr)
				}
			}
			return
		}
		switch info.Opcode {
		case 0x9: // Answer immediately, including between data fragments.
			if err := f.writeWSControl(c, connID, 0xA, msg); err != nil {
				end = "write_error"
				endErr = err
				f.captureError(err)
				return
			}
			continue
		case 0x8:
			end = "peer_close"
			// RFC 6455 section 5.5.1: echo the received valid close payload.
			if err := f.writeWSControl(c, connID, 0x8, msg); err != nil {
				end = "write_error"
				endErr = err
				f.captureError(err)
			}
			return
		case 0xA:
			continue
		}
		if info.Compressed {
			out, derr := inflate.inflate(msg)
			if derr != nil {
				end = "decompression_error"
				endErr = derr
				f.captureError(derr)
				return
			}
			msg = out
		}
		rec := record{Conn: connID, Kind: "ws_message", Frame: info}
		setBody(&rec, msg)
		requestSeq := f.add(rec)
		var probe struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(msg, &probe) == nil && probe.Type == "response.create" {
			var sent []json.RawMessage
			for _, ev := range f.scriptedEvents(msg) {
				data, _ := json.Marshal(ev)
				if err := writeServerFrame(c, 0x1, data); err != nil {
					end = "write_error"
					endErr = err
					f.nativeEvidence(requestSeq, connID, 200, sent, false, err)
					return
				}
				sent = append(sent, append(json.RawMessage(nil), data...))
			}
			f.nativeEvidence(requestSeq, connID, 200, sent, true, nil)
		}
	}
}

func writeServerFrame(c net.Conn, opcode byte, payload []byte) error {
	var hdr []byte
	hdr = append(hdr, 0x80|opcode)
	switch n := len(payload); {
	case n < 126:
		hdr = append(hdr, byte(n))
	case n <= 0xffff:
		hdr = append(hdr, 126, byte(n>>8), byte(n))
	default:
		hdr = append(hdr, 127)
		hdr = binary.BigEndian.AppendUint64(hdr, uint64(n))
	}
	return writeFixtureBytes(c, append(hdr, payload...))
}

// inflater decodes permessage-deflate messages with client context takeover.
type inflater struct{ window []byte }

func (in *inflater) inflate(payload []byte) ([]byte, error) {
	src := append(append([]byte(nil), payload...), 0x00, 0x00, 0xff, 0xff, 0x01, 0x00, 0x00, 0xff, 0xff)
	r := flate.NewReaderDict(bytes.NewReader(src), in.window)
	out, err := io.ReadAll(r)
	_ = r.Close()
	if err != nil {
		return nil, err
	}
	in.window = append(in.window, out...)
	if len(in.window) > 32<<10 {
		in.window = append([]byte(nil), in.window[len(in.window)-32<<10:]...)
	}
	return out, nil
}
