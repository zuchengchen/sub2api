// Package codextransport is the local, authenticated client of codex-transport.
// One connection carries precisely one HTTP exchange or one WebSocket. There
// is no implicit reconnect: EOF after handoff is an indeterminate delivery.
package codextransport

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/http/httpguts"
)

const (
	Version       = "0.180.0"
	ipcVersion    = 1
	maxHeaders    = 128 << 10
	maxBody       = 128 << 20
	maxChunk      = 64 << 10
	maxMessage    = 16 << 20
	defaultSocket = "/run/sub2api-codex/transport.sock"
)

type Request struct {
	V         int         `json:"v"`
	Op        string      `json:"op"`
	URL       string      `json:"url"`
	Method    string      `json:"method"`
	Headers   [][2]string `json:"headers"`
	Proxy     string      `json:"proxy"`
	TimeoutMS int64       `json:"timeout_ms"`
	BodyLen   int         `json:"body_len"`
	Compress  bool        `json:"compress"`
	Scope     string      `json:"scope"`
}

type Resources struct {
	ActiveHTTP    *uint64 `json:"active_http,omitempty"`
	ActiveWS      *uint64 `json:"active_ws,omitempty"`
	Queued        *uint64 `json:"queued,omitempty"`
	ResidentBytes *uint64 `json:"resident_bytes,omitempty"`
	FDCount       *uint64 `json:"fd_count,omitempty"`
}

type response struct {
	Resources
	V        int         `json:"v"`
	Status   int         `json:"status"`
	Headers  [][2]string `json:"headers"`
	Protocol string      `json:"protocol"`
	Version  string      `json:"version"`
	Build    string      `json:"build"`
}

type transportError struct {
	code           string
	verifiedUnsent bool
}

func (e *transportError) Error() string { return "Codex transport: " + e.code }

type responseKey struct{}

// MarkResponse is scoped to this exact response, never to the incoming
// client request or the next account's attempt.
func MarkResponse(req *http.Request) *http.Request {
	return req.WithContext(context.WithValue(req.Context(), responseKey{}, true))
}

func IsResponse(resp *http.Response) bool {
	return resp != nil && resp.Request != nil && resp.Request.Context().Value(responseKey{}) == true
}

// NoReplay preserves a typed close, cancellation or deadline for callers
// that inspect it, and also carries the delivery uncertainty through wraps.
func NoReplay(err error) error {
	if err == nil || IsTransportError(err) {
		return err
	}
	return errors.Join(errInterrupted, err)
}

func IsTransportError(err error) bool {
	var e *transportError
	return errors.As(err, &e)
}

func safeToFallback(err error) bool {
	// A joined error can also contain a delivery failure. Require one
	// unambiguous chain ending at an authenticated pre-send failure.
	for err != nil {
		if e, ok := err.(*transportError); ok {
			return e.verifiedUnsent
		}
		err = errors.Unwrap(err)
	}
	return false
}

var (
	errProtocol    = &transportError{code: "invalid IPC response"}
	errUnavailable = &transportError{code: "local service unavailable", verifiedUnsent: true}
	errPeer        = &transportError{code: "untrusted local service"}
	errInterrupted = &transportError{code: "delivery indeterminate"}
)

// Every control object is flat. encoding/json alone accepts last-value-wins
// duplicate fields and case aliases, unsafe for decisions such as "unsent".
func decodeObject(data []byte, target any) bool {
	dec := json.NewDecoder(bytes.NewReader(data))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return false
	}
	seen := make(map[string]bool)
	for dec.More() {
		token, err := dec.Token()
		name, ok := token.(string)
		if err != nil || !ok || name != strings.ToLower(name) || seen[name] {
			return false
		}
		seen[name] = true
		var field json.RawMessage
		if dec.Decode(&field) != nil || bytes.Equal(field, []byte("null")) {
			return false
		}
	}
	dec = json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	return dec.Decode(target) == nil && dec.Decode(new(any)) == io.EOF
}

var validBuild = regexp.MustCompile(`^(codex-transport/[0-9]+[.][0-9]+[.][0-9]+|czc-v[0-9]{4}[.][0-9]{2}[.][0-9]{2}[.][0-9]+@[0-9a-f]{40})$`)

func remoteError(payload []byte, initial bool) error {
	var result struct {
		Code   string `json:"code"`
		Unsent bool   `json:"unsent"`
	}
	if !decodeObject(payload, &result) {
		return errProtocol
	}
	switch result.Code {
	case "connect", "timeout_before_send":
		return &transportError{code: result.Code, verifiedUnsent: initial && result.Unsent}
	case "overloaded", "tls", "timeout", "policy", "upstream", "invalid_request", "proxy",
		"http", "http_body", "websocket", "ws_rejection_incomplete", "protocol", "ipc", "unsupported_ipc":
		return &transportError{code: result.Code}
	default:
		return errInterrupted
	}
}

// Scope does not expose account IDs, session identifiers or credentials over
// the control plane. Never use it to authorize access or to select an account.
func Scope(account int64, headers http.Header) string {
	h := sha256.New()
	fmt.Fprintf(h, "%d\x00", account)
	for _, k := range []string{"authorization", "chatgpt-account-id", "session-id", "thread-id"} {
		io.WriteString(h, headers.Get(k))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

func socketPath() string {
	if s := os.Getenv("SUB2API_CODEX_RUST_SOCKET"); s != "" {
		return s
	}
	return defaultSocket
}

func localDial(ctx context.Context) (*net.UnixConn, error) {
	path := socketPath()
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return nil, errPeer
	}
	for _, p := range []string{filepath.Dir(path), path} {
		st, err := os.Lstat(p)
		if errors.Is(err, os.ErrNotExist) {
			return nil, errUnavailable
		}
		if err != nil || st.Mode().Perm()&0077 != 0 || st.Mode()&os.ModeSymlink != 0 ||
			(p == path && st.Mode()&os.ModeSocket == 0) || (p != path && !st.IsDir()) {
			return nil, errPeer
		}
	}
	dialer := net.Dialer{Timeout: time.Second}
	c, err := dialer.DialContext(ctx, "unix", path)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errUnavailable
	}
	u := c.(*net.UnixConn)
	if !sameUser(u) {
		_ = u.Close()
		return nil, errPeer
	}
	return u, nil
}

func writeFrame(w io.Writer, kind byte, b []byte) error {
	var h [5]byte
	h[0] = kind
	binary.BigEndian.PutUint32(h[1:], uint32(len(b)))
	if n, err := w.Write(h[:]); err != nil || n != len(h) {
		return errInterrupted
	}
	if len(b) > 0 {
		if n, err := w.Write(b); err != nil || n != len(b) {
			return errInterrupted
		}
	}
	return nil
}

func readFrame(r io.Reader, limit uint32) (byte, []byte, error) {
	var h [5]byte
	if _, err := io.ReadFull(r, h[:]); err != nil {
		return 0, nil, errInterrupted
	}
	size := binary.BigEndian.Uint32(h[1:])
	if size > limit {
		return 0, nil, errProtocol
	}
	payload := make([]byte, size)
	if _, err := io.ReadFull(r, payload); err != nil {
		return 0, nil, errInterrupted
	}
	return h[0], payload, nil
}

func send(ctx context.Context, req Request, body []byte) (*net.UnixConn, response, error) {
	var head response
	if len(body) > maxBody {
		return nil, head, &transportError{code: "request too large"}
	}
	req.V = ipcVersion
	req.BodyLen = len(body)
	if req.Headers == nil {
		req.Headers = [][2]string{}
	}
	if req.TimeoutMS <= 0 {
		req.TimeoutMS = 300000
	}
	if req.TimeoutMS > 3600000 {
		req.TimeoutMS = 3600000
	}
	payload, err := json.Marshal(req)
	if err != nil || len(payload) > maxHeaders {
		return nil, head, errProtocol
	}
	c, err := localDial(ctx)
	if err != nil {
		return nil, head, err
	}
	keep := false
	stop := context.AfterFunc(ctx, func() { _ = c.Close() })
	defer func() {
		stop()
		if !keep {
			_ = c.Close()
		}
	}()
	_ = c.SetDeadline(time.Now().Add(time.Duration(req.TimeoutMS)*time.Millisecond + time.Second))
	err = writeFrame(c, 'Q', payload)
	if err == nil && req.Op == "http" {
		err = writeFrame(c, 'B', body)
	}
	if err != nil {
		return nil, head, err
	}
	kind, buf, err := readFrame(c, maxHeaders)
	if ctx.Err() != nil {
		return nil, head, errors.Join(errInterrupted, ctx.Err())
	}
	if err != nil {
		return nil, head, err
	}
	if kind == 'E' {
		return nil, head, remoteError(buf, true)
	}
	if kind != 'H' || !decodeObject(buf, &head) || head.V != ipcVersion || head.Version != Version || len(head.Build) > 128 || !validBuild.MatchString(head.Build) ||
		head.Status < 100 || head.Status > 599 {
		return nil, response{}, errProtocol
	}
	if req.Op == "health" {
		if head.Status != 200 || head.Protocol != "ipc/1" {
			return nil, response{}, errProtocol
		}
		return nil, head, nil
	}
	if head.Protocol != "HTTP/1.1" && head.Protocol != "HTTP/2.0" || head.Status < 200 && (req.Op != "ws" || head.Status != 101) {
		return nil, response{}, errProtocol
	}
	for _, kv := range head.Headers {
		if !httpguts.ValidHeaderFieldName(kv[0]) || !httpguts.ValidHeaderFieldValue(kv[1]) {
			return nil, response{}, errProtocol
		}
	}
	if !stop() {
		return nil, response{}, errors.Join(errInterrupted, ctx.Err())
	}
	_ = c.SetDeadline(time.Time{})
	keep = true
	return c, head, nil
}

func (r response) header() http.Header {
	h := make(http.Header, len(r.Headers))
	for _, kv := range r.Headers {
		h.Add(kv[0], kv[1])
	}
	return h
}

type stream struct {
	conn     *net.UnixConn
	buf      []byte
	ctx      context.Context
	stop     func() bool
	once     sync.Once
	terminal error
}

func (s *stream) Close() error {
	s.once.Do(func() {
		s.stop()
		_ = s.conn.Close()
		stats.inflight.Add(-1)
	})
	return nil
}

func (s *stream) Read(b []byte) (int, error) {
	return s.read(b, false)
}

func (s *stream) read(b []byte, holdFinish bool) (int, error) {
	if len(b) == 0 {
		return 0, nil
	}
	if s.terminal != nil {
		return 0, s.terminal
	}
	for len(s.buf) == 0 {
		kind, data, err := readFrame(s.conn, maxChunk)
		switch {
		case s.ctx.Err() != nil:
			err = NoReplay(s.ctx.Err())
		case err != nil:
		case kind == 'D' && len(data) > 0:
			s.buf = data
		case kind == 'F' && len(data) == 0:
			err = io.EOF
		case kind == 'E':
			err = remoteError(data, false)
		default:
			err = errProtocol
		}
		if err != nil {
			s.terminal = err
			if !errors.Is(err, io.EOF) && s.ctx.Err() == nil {
				stats.streamErrors.Add(1)
			}
			if !holdFinish || err != io.EOF {
				_ = s.Close()
			}
			return 0, err
		}
	}
	n := copy(b, s.buf)
	s.buf = s.buf[n:]
	return n, nil
}

func newStream(ctx context.Context, c *net.UnixConn) *stream {
	stats.inflight.Add(1)
	s := &stream{conn: c, ctx: ctx}
	s.stop = context.AfterFunc(ctx, func() { _ = c.Close() })
	return s
}

// OpenHTTP returns the original transport status, including non-2xx responses.
// A response is complete only on the explicit end frame, never on socket EOF.
func OpenHTTP(ctx context.Context, req Request, body []byte) (*http.Response, error) {
	req.Op = "http"
	started := time.Now()
	c, h, err := send(ctx, req, body)
	stats.http.observe(started, err)
	if err != nil {
		return nil, err
	}
	major, minor, _ := http.ParseHTTPVersion(h.Protocol)
	hdr := h.header()
	n := int64(-1)
	if t := hdr.Get("Content-Length"); t != "" {
		if length, e := strconv.ParseInt(strings.TrimSpace(t), 10, 64); e == nil {
			n = length
		}
	}
	return &http.Response{
		StatusCode: h.Status, Status: fmt.Sprintf("%d %s", h.Status, http.StatusText(h.Status)),
		Header: hdr, Body: httpStream(ctx, c, req, h, hdr), ContentLength: n,
		Proto: h.Protocol, ProtoMajor: major, ProtoMinor: minor,
	}, nil
}
