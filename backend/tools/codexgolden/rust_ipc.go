//go:build linux

package main

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/codextransport"
)

const rustControlLimit = 128 << 10
const rustBodyLimit = 32 << 20 // limit of the isolated HTTP/2 fixture
const rustFrameLimit = 4096

func rustDecode(data []byte, v any) error {
	obj, err := nativeJSON(data)
	if err != nil {
		return errors.New("invalid or duplicate evidence field")
	}
	fields, ok := obj.(map[string]any)
	if !ok {
		return errors.New("missing control object")
	}
	for key := range fields {
		if key != strings.ToLower(key) {
			return errors.New("unexpected case alias in control object")
		}
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return errors.New("unexpected evidence schema")
	}
	return nil
}

func rustReadFrame(r io.Reader, limit uint32) (byte, []byte, error) {
	var h [5]byte
	if _, err := io.ReadFull(r, h[:]); err != nil {
		return 0, nil, err
	}
	n := binary.BigEndian.Uint32(h[1:])
	if h[0] == 'Q' || h[0] == 'H' || h[0] == 'E' {
		limit = min(limit, rustControlLimit)
	}
	if n > limit {
		return 0, nil, errors.New("oversized IPC evidence")
	}
	data := make([]byte, n)
	if _, err := io.ReadFull(r, data); err != nil {
		return 0, nil, io.ErrUnexpectedEOF
	}
	return h[0], data, nil
}

func rustSendFrame(w io.Writer, tag byte, b []byte) error {
	var h [5]byte
	h[0] = tag
	binary.BigEndian.PutUint32(h[1:], uint32(len(b)))
	for _, part := range [][]byte{h[:], b} {
		if len(part) == 0 {
			continue
		}
		if n, err := w.Write(part); err != nil || n != len(part) {
			return io.ErrShortWrite
		}
	}
	return nil
}

type rustHead struct {
	codextransport.Resources
	V        int         `json:"v"`
	Status   int         `json:"status"`
	Headers  [][2]string `json:"headers"`
	Protocol string      `json:"protocol"`
	Version  string      `json:"version"`
	Build    string      `json:"build"`
}

func rustCheckHealth(socket *net.UnixConn) error {
	if err := rustSendFrame(socket, 'Q', []byte(`{"op":"health","v":1}`)); err != nil {
		return err
	}
	tag, body, err := rustReadFrame(socket, rustControlLimit)
	var head rustHead
	if err != nil || tag != 'H' || rustDecode(body, &head) != nil || head.V != 1 || head.Status != 200 ||
		head.Protocol != "ipc/1" || head.Version != codextransport.Version || head.Build == "" {
		return errors.New("unverified Rust health handshake")
	}
	return nil
}

// Keep only hashes and lengths. Never spool the credential-bearing Q/H
// envelopes, SSE contents, response bodies, proxy URL, or CLI input.
type rustMessage struct {
	Bytes int    `json:"bytes"`
	SHA   string `json:"sha256"`
}

func rustMessageHash(body []byte) rustMessage { return rustMessage{len(body), fixtureSHA(body)} }
func rustJSONHash(body []byte) (rustMessage, error) {
	if len(body) == 0 {
		return rustMessageHash(nil), nil
	}
	if _, err := nativeJSON(body); err != nil {
		return rustMessage{}, errors.New("invalid IPC application JSON")
	}
	// Use the exact same escaping and whitespace as writeJSONL's RawMessage.
	encoded, err := json.Marshal(json.RawMessage(body))
	if err != nil {
		return rustMessage{}, err
	}
	return rustMessageHash(encoded), nil
}

type rustIPCExchange struct {
	Index     int           `json:"index"`
	Worker    int           `json:"worker_pid"`
	Gateway   int           `json:"gateway_pid"`
	Proxy     string        `json:"loopback_proxy"`
	Method    string        `json:"method"`
	Op        string        `json:"operation"`
	Authority string        `json:"authority"`
	Target    string        `json:"target"`
	Headers   string        `json:"headers_sha256"`
	Encoding  string        `json:"encoding"`
	WireBytes int           `json:"wire_bytes"`
	Body      rustMessage   `json:"request"`
	Status    int           `json:"status"`
	Protocol  string        `json:"protocol"`
	Build     string        `json:"build"`
	Version   string        `json:"version"`
	Response  rustMessage   `json:"response"`
	Chunks    int           `json:"chunks"`
	Finished  bool          `json:"finished"`
	Outgoing  []rustMessage `json:"ws_requests,omitempty"`
	Incoming  []rustMessage `json:"ws_events,omitempty"`
	Writes    int           `json:"ws_write_receipts"`

	TurnScope     string `json:"turn_scope_sha256,omitempty"`
	TurnConfirmed bool   `json:"turn_confirmed,omitempty"`
	turnReply     bool   // Response goroutine only. Never persist headers or SSE data.
}

func rustHeaderHash(fields [][2]string) string {
	// Transport controls are independently checked on the actual wire. Compare
	// application headers including authorization between IPC and that wire.
	list := make([][2]string, 0, len(fields))
	for _, kv := range fields {
		name := strings.ToLower(kv[0])
		if strings.HasPrefix(name, ":") || strings.HasPrefix(name, "sec-websocket-") {
			continue
		}
		switch name {
		case "host", "connection", "upgrade", "content-length", "transfer-encoding":
			continue
		}
		list = append(list, [2]string{name, kv[1]})
	}
	sort.SliceStable(list, func(i, j int) bool { return list[i][0] < list[j][0] })
	return fixtureSHA(mustJSON(list))
}

func (e *rustIPCExchange) query(data []byte, proxy string) error {
	var q codextransport.Request
	if rustDecode(data, &q) != nil || q.V != 1 || q.Headers == nil || q.TimeoutMS <= 0 || q.BodyLen < 0 || q.BodyLen > rustBodyLimit ||
		strings.TrimSuffix(q.Proxy, "/") != proxy {
		return errors.New("unverified worker query or proxy")
	}
	uri, err := url.Parse(q.URL)
	if err != nil || uri.User != nil || uri.Fragment != "" || uri.RawPath != "" || !gatewayCoreTarget(uri.RequestURI()) {
		return errors.New("unexpected IPC route")
	}
	if q.Op == "http" && uri.Scheme == "https" {
		if q.Method != "GET" && q.Method != "POST" {
			return errors.New("unexpected HTTP method")
		}
	} else if q.Op != "ws" || q.Method != "GET" || uri.Scheme != "wss" || q.BodyLen != 0 || !q.Compress {
		return errors.New("unexpected WS open")
	}
	expected := "chatgpt.com"
	if uri.Path == "/oauth/token" {
		expected = "auth.openai.com"
	}
	if uri.Host != expected && uri.Host != expected+":443" {
		return errors.New("unexpected IPC authority")
	}
	e.Op, e.Method, e.Authority, e.Target = q.Op, q.Method, expected+":443", uri.RequestURI()
	e.TurnScope = rustTurnScope(q)
	e.Headers, e.WireBytes, e.Proxy = rustHeaderHash(q.Headers), q.BodyLen, strings.TrimPrefix(proxy, "http://")
	for _, kv := range q.Headers {
		if strings.EqualFold(kv[0], "content-encoding") {
			e.Encoding = strings.ToLower(kv[1])
		}
	}
	return nil
}

// The two directions are independent. One goroutine writes only the request
// fields, the other only the response fields. Validate after both reach EOF.
func (e *rustIPCExchange) forwardQueries(from io.Reader, to io.Writer, proxy string, ready *atomic.Bool) error {
	var sent int
	for n := 0; n < rustFrameLimit; n++ {
		limit := uint32(rustBodyLimit)
		if n == 2 && e.Op == "http" {
			limit = 0 // EOF, or one empty K only.
		}
		tag, data, err := rustReadFrame(from, limit)
		if err == io.EOF && (e.Op == "http" && n == 2 || e.Op == "ws" && n > 0) {
			return nil
		}
		if err != nil {
			cause := "read error"
			switch {
			case errors.Is(err, syscall.ECONNRESET):
				cause = "peer reset"
			case errors.Is(err, io.ErrUnexpectedEOF):
				cause = "truncated frame"
			case errors.Is(err, io.EOF):
				cause = "early EOF"
			case errors.Is(err, os.ErrDeadlineExceeded):
				cause = "deadline"
			}
			return fmt.Errorf("incomplete gateway IPC request #%d (%s, %d complete frames): %s", e.Index, e.Op, n, cause)
		}
		sent += len(data)
		if sent > rustBodyLimit {
			return errors.New("excess request evidence")
		}
		switch {
		case n == 0 && tag == 'Q':
			if err = e.query(data, proxy); err != nil {
				return err
			}
		case n == 1 && e.Op == "http" && tag == 'B' && len(data) == e.WireBytes:
			decoded := data
			if e.Encoding == "zstd" {
				decoded, err = zstdDecode(data)
				if err != nil || len(decoded) > rustBodyLimit {
					return errors.New("invalid zstd request")
				}
			}
			e.Body, err = rustJSONHash(decoded)
			if err != nil {
				return err
			}
		case n == 2 && e.Op == "http" && tag == 'K' && len(data) == 0 && e.TurnScope != "" && ready.Load():
			// Never strip an invalid suffix. The worker also needs the EOF
			// after K, so validate both before forwarding the receipt.
			var extra [1]byte
			if count, end := from.Read(extra[:]); count != 0 || end != io.EOF {
				return errors.New("extra or truncated IPC turn confirmation")
			}
			if err = rustSendFrame(to, tag, data); err != nil {
				return err
			}
			e.TurnConfirmed = true
			return nil
		case n > 0 && e.Op == "ws" && tag == 'T':
			msg, err := rustJSONHash(data)
			if err != nil {
				return err
			}
			e.Outgoing = append(e.Outgoing, msg)
		case n > 0 && e.Op == "ws" && (tag == 'C' || tag == 'A' || tag == 'P') && len(data) <= 125:
			// Control frames are checked separately by the upstream WS observer.
		default:
			return errors.New("unexpected gateway IPC frame")
		}
		if err = rustSendFrame(to, tag, data); err != nil {
			return err
		}
	}
	return errors.New("too many IPC request frames")
}

func (e *rustIPCExchange) forwardResults(from io.Reader, to io.Writer) error {
	var stream bytes.Buffer
	var received int
	for n := 0; n < rustFrameLimit; n++ {
		tag, data, err := rustReadFrame(from, 16<<20)
		if err == io.EOF && n > 0 && (e.Status == 101 || e.Finished) {
			return nil
		}
		if err != nil || e.Finished {
			return errors.New("truncated or repeated IPC response")
		}
		received += len(data)
		if received > rustBodyLimit {
			return errors.New("excess response evidence")
		}
		switch {
		case n == 0 && tag == 'H':
			var h rustHead
			if rustDecode(data, &h) != nil || h.V != 1 || h.Version != codextransport.Version || h.Build == "" ||
				h.Status < 100 || h.Status > 599 {
				return errors.New("unverified worker response")
			}
			e.Status, e.Protocol, e.Build, e.Version = h.Status, h.Protocol, h.Build, h.Version
			e.turnReply = rustTurnHeaders(h)
		case n > 0 && e.Status != 101 && tag == 'D' && len(data) > 0 && len(data) <= 64<<10:
			stream.Write(data)
			e.Chunks++
		case n > 0 && e.Status != 101 && tag == 'F' && len(data) == 0:
			e.Finished = true
			e.Response = rustMessageHash(stream.Bytes())
			e.turnReply = e.turnReply && rustTurnTerminal(stream.Bytes())
		case n > 0 && e.Status == 101 && tag == 'W' && len(data) == 0:
			e.Writes++
		case n > 0 && e.Status == 101 && tag == 'T':
			msg, err := rustJSONHash(data)
			if err != nil {
				return err
			}
			e.Incoming = append(e.Incoming, msg)
		case n > 0 && e.Status == 101 && (tag == 'C' || tag == 'A' || tag == 'P') && len(data) <= 125:
		case tag == 'E':
			// Never echo the worker's payload into a recording or treat an
			// error after response.completed as an ordinary WS shutdown.
			return fmt.Errorf("Rust IPC error frame after %d response frames (status %d)", n, e.Status)
		default:
			return fmt.Errorf("unexpected Rust IPC response frame %d", tag)
		}
		if err = rustSendFrame(to, tag, data); err != nil {
			return err
		}
	}
	return errors.New("too many IPC response frames")
}

type rustIPCRelay struct {
	listener      *net.UnixListener
	worker, proxy string
	peer          *rustPeer
	wg            sync.WaitGroup
	mu            sync.Mutex
	records       []rustIPCExchange
	failed        error
	next          int
}

func newRustIPCRelay(path, worker, proxy string, peer *rustPeer) (*rustIPCRelay, error) {
	addr, err := url.Parse(proxy)
	if err != nil || addr.Scheme != "http" || addr.Hostname() != "127.0.0.1" || addr.Port() == "" || addr.User != nil || addr.Path != "" {
		return nil, errors.New("unexpected recording proxy")
	}
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return nil, err
	}
	if err = os.Chmod(path, 0600); err != nil {
		_ = ln.Close()
		return nil, err
	}
	r := &rustIPCRelay{listener: ln, worker: worker, proxy: proxy, peer: peer}
	r.wg.Add(1)
	go r.accept()
	return r, nil
}

func (r *rustIPCRelay) fail(err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.failed == nil {
		r.failed = err
	}
}

func (r *rustIPCRelay) accept() {
	defer r.wg.Done()
	for {
		c, err := r.listener.AcceptUnix()
		if errors.Is(err, net.ErrClosed) {
			return
		}
		if err != nil {
			r.fail(err)
			return
		}
		r.next++
		if r.next > 64 {
			_ = c.Close()
			r.fail(errors.New("excess fixture sessions"))
			return
		}
		r.wg.Add(1)
		go r.observe(c, r.next)
	}
}

func (r *rustIPCRelay) observe(gateway *net.UnixConn, index int) {
	defer r.wg.Done()
	defer gateway.Close()
	if err := rustSocketOwner(gateway, os.Getpid()); err != nil {
		r.fail(err)
		return
	}
	upstream, err := net.DialUnix("unix", nil, &net.UnixAddr{Name: r.worker, Net: "unix"})
	if err != nil {
		r.fail(err)
		return
	}
	defer upstream.Close()
	if rustSocketOwner(upstream, r.peer.pid) != nil || !r.peer.alive() {
		r.fail(errors.New("worker peer replaced"))
		return
	}
	deadline := time.Now().Add(95 * time.Second)
	_ = gateway.SetDeadline(deadline)
	_ = upstream.SetDeadline(deadline)
	e := rustIPCExchange{Index: index, Worker: r.peer.pid, Gateway: os.Getpid()}
	complete := make(chan error, 2)
	var ready atomic.Bool
	go func() {
		err := e.forwardQueries(gateway, upstream, r.proxy, &ready)
		if closeErr := upstream.CloseWrite(); err == nil && e.TurnConfirmed {
			err = closeErr
		}
		complete <- err
	}()
	go func() {
		err := e.forwardResults(upstream, gateway)
		// Publish only after a clean worker EOF, before releasing Go's EOF
		// probe. Neither goroutine reads the other direction's mutable fields.
		if err == nil && e.Finished && e.turnReply && e.Chunks > 0 {
			ready.Store(true)
		}
		_ = gateway.CloseWrite()
		complete <- err
	}()
	if err := <-complete; err != nil {
		r.fail(err)
		_ = upstream.Close()
		_ = gateway.Close()
	}
	if err := <-complete; err != nil {
		r.fail(err)
	}
	r.mu.Lock()
	r.records = append(r.records, e)
	r.mu.Unlock()
}

func (r *rustIPCRelay) close() ([]rustIPCExchange, error) {
	_ = r.listener.Close()
	done := make(chan struct{})
	go func() { r.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		return nil, errors.New("IPC observer did not drain")
	}
	if r.failed != nil {
		return nil, r.failed
	}
	sort.Slice(r.records, func(i, j int) bool { return r.records[i].Index < r.records[j].Index })
	return r.records, nil
}
