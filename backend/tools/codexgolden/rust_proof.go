//go:build linux

package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/codextransport"
)

type rustProof struct {
	Contract   string                `json:"contract"`
	Scenario   string                `json:"scenario"`
	Mode       string                `json:"candidate_ingress_mode"`
	Trust      string                `json:"tls_mode"`
	Worker     int                   `json:"worker_pid"`
	Gateway    int                   `json:"gateway_pid"`
	Executable string                `json:"worker_sha256"`
	Started    int64                 `json:"started_ns"`
	Completed  int64                 `json:"drained_ns"`
	Sockets    []rustSocketEvidence  `json:"tunnels"`
	Exchanges  []rustIPCExchange     `json:"ipc"`
	Before     codextransport.Status `json:"before"`
	After      codextransport.Status `json:"after"`
}

func newRustProof(p *rustProcess, name, mode string, after codextransport.Status, sockets []rustSocketEvidence, exchanges []rustIPCExchange) rustProof {
	return rustProof{Contract: "rust_worker_v1", Scenario: name, Mode: mode, Trust: recorderTLSMode(), Worker: p.witness.peer.pid, Gateway: os.Getpid(), Executable: p.witness.peer.digest,
		Started: p.started, Completed: time.Now().UTC().UnixNano(), Sockets: sockets, Exchanges: exchanges, Before: p.before, After: after}
}

func saveRustProof(out string, p rustProof) error {
	f, err := os.OpenFile(filepath.Join(out, p.Scenario+"-rust.json"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	err = json.NewEncoder(f).Encode(p)
	return errors.Join(err, f.Close())
}

func transportProofHashes(out string, names []string, transport string) (map[string]string, error) {
	result := map[string]string{}
	for _, key := range append([]string{"native"}, names...) {
		sum, err := fixtureFileSHA(filepath.Join(out, key+"-"+transport+".json"))
		if err != nil {
			return nil, err
		}
		result[key] = sum
	}
	return result, nil
}

func readRustProof(dir, name string, meta captureMetadata) (rustProof, error) {
	var p rustProof
	data, err := os.ReadFile(filepath.Join(dir, name+"-rust.json"))
	if err != nil {
		return p, err
	}
	if len(data) > 4<<20 || fixtureSHA(data) != meta.RustEvidenceHashes[name] || rustDecode(data, &p) != nil {
		return p, errors.New("missing/incomplete Rust evidence")
	}
	// The recorder's schema is closed. Reject absent zero-valued fields,
	// aliases, nulls, and alternate encodings even where encoding/json accepts them.
	if !bytes.Equal(data, append(mustJSON(p), '\n')) || p.Scenario != name || p.Mode != meta.GatewayMode || p.Trust != meta.TLSMode ||
		p.Executable != meta.RustBinaryHash || p.Before.Build != meta.RustBuild || "codex-cli "+p.Before.Version != meta.Version {
		return p, errors.New("wrong Rust proof identity")
	}
	return p, nil
}

func validateRecordedRust(dir, name string, meta captureMetadata) error {
	if len(meta.RustEvidenceHashes) != len(fullScenarioNames)+1 {
		return errors.New("incomplete Rust proof set")
	}
	native, err := readRustProof(dir, "native", meta)
	if err != nil {
		return err
	}
	if err = native.validateNative(); err != nil {
		return err
	}
	p, err := readRustProof(dir, name, meta)
	if err != nil {
		return err
	}
	if p.Gateway != native.Gateway || p.Worker == native.Worker || p.Started < native.Completed {
		return errors.New("stale Rust capture or wrong process")
	}
	raw, err := readRecordMap(filepath.Join(dir, "raw", name+".jsonl"))
	if err != nil {
		return err
	}
	rows := make([]record, 0, len(raw))
	for _, r := range raw {
		rows = append(rows, r)
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].Seq < rows[j].Seq })
	return p.validateScenario(rows, meta.ModelsHash)
}

func loopbackProofEndpoint(addr string) bool {
	host, port, err := net.SplitHostPort(addr)
	if err != nil || host != "127.0.0.1" {
		return false
	}
	number, err := strconv.Atoi(port)
	return err == nil && number > 0 && number <= 65535 && strconv.Itoa(number) == port
}

func (p rustProof) validateBase() error {
	if p.Contract != "rust_worker_v1" || p.Worker <= 0 || p.Gateway <= 0 || p.Worker == p.Gateway ||
		p.Started <= 0 || p.Completed <= p.Started || len(p.Executable) != 64 || p.Before.Build != p.After.Build ||
		validateGatewayIngressMode(p.Mode) != nil || p.Trust != "custom_ca_rustls_h2" && p.Trust != "system_roots_namespace" {
		return errors.New("invalid Rust provenance")
	}
	version := p.Before.Version
	if version != codextransport.Version && "codex-cli "+version != rustReleaseCLI {
		return errors.New("unknown Rust proof version")
	}
	for _, s := range []codextransport.Status{p.Before, p.After} {
		if s.Mode != "all" || !s.Healthy || s.Build == "" || s.Protocol != version || s.Version != version || s.Degraded ||
			s.InFlight != 0 || s.ActiveHTTP == nil || *s.ActiveHTTP != 0 || s.ActiveWS == nil || *s.ActiveWS != 0 || s.Queued == nil || *s.Queued != 0 {
			return errors.New("incomplete worker health or drain")
		}
	}
	a, b := p.After, p.Before
	if a.Fallback != b.Fallback || a.StreamErrors != b.StreamErrors || a.SocketUnavailable != b.SocketUnavailable || a.BeforeSend != b.BeforeSend ||
		a.HTTP.GoAttempts != b.HTTP.GoAttempts || a.WS.GoAttempts != b.WS.GoAttempts || a.WS.GoWrites != b.WS.GoWrites {
		return errors.New("candidate used Go, fell back, or failed during transfer")
	}
	return validateTunnelOwners(p.Sockets, p.Worker, p.Executable)
}

func validateTunnelOwners(tunnels []rustSocketEvidence, pid int, digest string) error {
	seen := map[int]bool{}
	inodes := map[string]bool{}
	endpoints := map[string]bool{}
	for _, s := range tunnels {
		inode, err := strconv.ParseUint(s.Socket, 10, 64)
		if err != nil || inode == 0 || strconv.FormatUint(inode, 10) != s.Socket || s.WorkerPID != pid || s.Executable != digest || s.Connection <= 0 ||
			seen[s.Connection] || inodes[s.Socket] || endpoints[s.UpstreamSource] ||
			!loopbackProofEndpoint(s.Proxy) || !loopbackProofEndpoint(s.ProxySource) || !loopbackProofEndpoint(s.UpstreamSource) || !loopbackProofEndpoint(s.Upstream) ||
			s.Authority != "chatgpt.com:443" && s.Authority != "auth.openai.com:443" {
			return errors.New("invalid or duplicate process tunnel")
		}
		seen[s.Connection], inodes[s.Socket], endpoints[s.UpstreamSource] = true, true, true
	}
	return nil
}

func (p rustProof) validateNative() error {
	if err := p.validateBase(); err != nil {
		return err
	}
	a, b := p.After, p.Before
	if p.Scenario != "native" || len(p.Exchanges) != 0 || len(p.Sockets) != 2 || p.Sockets[0].Connection+p.Sockets[1].Connection != 3 ||
		a.HTTP.RustAttempts != b.HTTP.RustAttempts+1 || a.WS.RustAttempts != b.WS.RustAttempts+1 ||
		a.HTTP.TransportErrors != b.HTTP.TransportErrors+1 || a.WS.TransportErrors != b.WS.TransportErrors+1 ||
		a.HTTP.RustResponses != b.HTTP.RustResponses || a.WS.RustResponses != b.WS.RustResponses {
		return errors.New("native TLS probe requires distinct, intentionally interrupted Rust HTTP and WS handshakes")
	}
	return nil
}

func rustResponseDigest(row record, models string) (rustMessage, error) {
	if strings.HasPrefix(row.Target, "/backend-api/codex/models?") {
		// The caller separately checks nonzero length and the pinned catalog digest.
		return rustMessage{SHA: models}, nil
	}
	outcome := row.NativeResponse
	if outcome == nil || !outcome.Complete || outcome.WriteError || outcome.RequestSeq != row.Seq || outcome.Conn != row.Conn {
		return rustMessage{}, errors.New("missing upstream response evidence")
	}
	switch outcome.Status {
	case 426:
		return rustMessageHash(nil), nil
	case 401:
		return rustMessageHash([]byte(`{"error":{"message":"token expired","type":"invalid_request_error","code":"token_expired"}}`)), nil
	case 200:
		if row.Target == "/oauth/token" {
			token := mustJSON(map[string]any{
				"id_token":      fakeJWT(map[string]any{"email": "golden@example.com", "exp": 4102444800, "https://api.openai.com/auth": goldenAuthClaims()}),
				"access_token":  fakeJWT(map[string]any{"exp": 4102444800, "golden_refreshed": true, "https://api.openai.com/auth": goldenAuthClaims()}),
				"refresh_token": "rt-golden-2",
			})
			return rustMessageHash(token), nil
		}
		if len(outcome.Events) == 0 {
			return rustMessage{}, errors.New("empty SSE delivery")
		}
		// The mock writes exactly these event bytes for both HTTP modes. Compare
		// the entire IPC body independent of the transport's chunk boundaries.
		var stream bytes.Buffer
		for _, raw := range outcome.Events {
			var ev struct {
				Type string `json:"type"`
			}
			if json.Unmarshal(raw, &ev) != nil || ev.Type == "" {
				return rustMessage{}, errors.New("invalid SSE event")
			}
			fmt.Fprintf(&stream, "event: %s\ndata: %s\n\n", ev.Type, raw)
		}
		return rustMessageHash(stream.Bytes()), nil
	}
	return rustMessage{}, errors.New("unexpected fixture status")
}

func rustWireHeaders(row record) string {
	fields := make([][2]string, 0, len(row.Headers))
	for _, h := range row.Headers {
		fields = append(fields, [2]string{h.Name, h.Value})
	}
	return rustHeaderHash(fields)
}

func validateRustResponses(row record, e rustIPCExchange, messages []record, models string) error {
	if e.Status == 101 {
		if row.Kind != "ws_handshake" || e.Finished || e.Chunks != 0 || e.Response != (rustMessage{}) || len(messages) == 0 ||
			len(e.Outgoing) != len(messages) || e.Writes != len(messages) {
			return errors.New("missing WS write acknowledgments or messages")
		}
		var expected []rustMessage
		for i, m := range messages {
			msg, err := rustJSONHash(m.BodyJSON)
			if err != nil || msg != e.Outgoing[i] || m.Seq <= row.Seq || m.Frame == nil || m.Frame.Opcode != 1 {
				return errors.New("IPC request differs from WS message")
			}
			if _, err = nativeEvidenceState(m); err != nil {
				return err
			}
			for _, raw := range m.NativeResponse.Events {
				event, err := rustJSONHash(raw)
				if err != nil {
					return err
				}
				expected = append(expected, event)
			}
		}
		if !reflect.DeepEqual(e.Incoming, expected) {
			return errors.New("missing, repeated or reordered Rust WS results")
		}
		return nil
	}
	if !e.Finished || e.Writes != 0 || len(messages) != 0 || len(e.Outgoing) != 0 || len(e.Incoming) != 0 || e.Chunks < 0 ||
		(e.Chunks == 0) != (e.Response.Bytes == 0) || e.Response.Bytes < 0 || e.Chunks > e.Response.Bytes ||
		e.Response.Bytes > e.Chunks*(64<<10) {
		return errors.New("incomplete Rust HTTP result")
	}
	expected, err := rustResponseDigest(row, models)
	if err != nil {
		return err
	}
	if strings.HasPrefix(row.Target, "/backend-api/codex/models?") {
		if e.Response.Bytes <= 0 {
			return errors.New("empty Rust model response")
		}
		expected.Bytes = e.Response.Bytes
	}
	if e.Response != expected {
		return errors.New("Rust response body disagrees with delivered upstream bytes")
	}
	return nil
}

// Match each real request, including both model clients and both failed 401
// attempts, exactly once. Connection reuse is tracked independently by the
// CONNECT witness, actual TLS association, and H2 stream / WS lifecycle checks.
func (p rustProof) validateScenario(rows []record, models string) error {
	if err := p.validateBase(); err != nil {
		return err
	}
	if p.Scenario == "native" || len(p.Exchanges) == 0 || p.After.Blocked != p.Before.Blocked ||
		p.After.HTTP.TransportErrors != p.Before.HTTP.TransportErrors || p.After.WS.TransportErrors != p.Before.WS.TransportErrors {
		// Keep failure evidence numeric. Never include IPC payloads, request
		// identity, worker paths or upstream error text in the test output.
		b, a := p.Before, p.After
		return fmt.Errorf("missing Rust requests or unexpected transport errors: ipc=%d blocked=%d->%d http_attempts=%d->%d http_responses=%d->%d http_errors=%d->%d ws_attempts=%d->%d ws_responses=%d->%d ws_errors=%d->%d",
			len(p.Exchanges), b.Blocked, a.Blocked,
			b.HTTP.RustAttempts, a.HTTP.RustAttempts, b.HTTP.RustResponses, a.HTTP.RustResponses, b.HTTP.TransportErrors, a.HTTP.TransportErrors,
			b.WS.RustAttempts, a.WS.RustAttempts, b.WS.RustResponses, a.WS.RustResponses, b.WS.TransportErrors, a.WS.TransportErrors)
	}
	sockets := map[int]rustSocketEvidence{}
	for _, s := range p.Sockets {
		sockets[s.Connection] = s
	}
	messages := map[int][]record{}
	for _, r := range rows {
		if r.Hop == "gateway_upstream" && r.Kind == "ws_message" {
			messages[r.Conn] = append(messages[r.Conn], r)
		}
	}
	matched := make([]bool, len(p.Exchanges))
	turns := rustTurnHistory{}
	var httpCount, wsCount uint64
	used := map[int]bool{}
	for _, r := range rows {
		if r.Hop != "gateway_upstream" {
			continue
		}
		socket, ok := sockets[r.Conn]
		if !ok || r.TLS == nil || r.TLS.ServerName+":443" != socket.Authority || r.TLS.Lane != "rustls" {
			return errors.New("missing Rust tunnel/TLS association")
		}
		if r.Kind == "ws_message" {
			continue
		}
		used[r.Conn] = true
		model := strings.HasPrefix(r.Target, "/backend-api/codex/models?")
		status := 200
		if !model {
			if r.NativeResponse == nil || !r.NativeResponse.Complete || r.NativeResponse.WriteError ||
				r.NativeResponse.RequestSeq != r.Seq || r.NativeResponse.Conn != r.Conn {
				return errors.New("missing bound delivery")
			}
			status = r.NativeResponse.Status
		}
		var body rustMessage
		op := "ws"
		if r.Kind == "http_request" {
			httpCount++
			op = "http"
			var err error
			body, err = rustJSONHash(r.BodyJSON)
			if err != nil || r.BodyText != "" {
				return errors.New("invalid HTTP body")
			}
		} else if r.Kind == "ws_handshake" {
			wsCount++
		} else {
			return errors.New("unexpected Rust request kind")
		}
		headers := rustWireHeaders(r)
		found := -1
		for i, e := range p.Exchanges {
			if matched[i] || e.Method != r.Method || e.Target != r.Target || e.Op != op || e.Authority != socket.Authority ||
				e.Proxy != socket.Proxy || e.Headers != headers || e.Body != body || e.Status != status || e.Protocol != r.Proto ||
				e.Encoding != r.BodyEncoding || e.WireBytes != r.BodyWireLen {
				continue
			}
			found = i
			break
		}
		if found < 0 {
			return fmt.Errorf("no matching Rust IPC exchange for upstream request %d", r.Seq)
		}
		e := p.Exchanges[found]
		if e.Index != found+1 || e.Gateway != p.Gateway || e.Worker != p.Worker || e.Build != p.Before.Build || e.Version != p.Before.Protocol {
			return errors.New("wrong IPC owner or release")
		}
		if err := validateRustResponses(r, e, messages[r.Conn], models); err != nil {
			return fmt.Errorf("request %d: %w", r.Seq, err)
		}
		if err := turns.observe(p, r, e); err != nil {
			return fmt.Errorf("request %d: %w", r.Seq, err)
		}
		matched[found] = true
	}
	a, b := p.After, p.Before
	if len(used) != len(sockets) || httpCount < 2 || wsCount == 0 || int(httpCount+wsCount) != len(matched) ||
		a.HTTP.RustAttempts != b.HTTP.RustAttempts+httpCount || a.HTTP.RustResponses != b.HTTP.RustResponses+httpCount ||
		a.WS.RustAttempts != b.WS.RustAttempts+wsCount || a.WS.RustResponses != b.WS.RustResponses+wsCount {
		return errors.New("worker counts disagree with IPC and real upstream")
	}
	for conn := range messages {
		if !used[conn] {
			return errors.New("orphan Rust WS frames")
		}
	}
	return nil
}
