package codexwire

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

var errTurnDeliveryUncertain = errors.New("codexwire: turn delivery uncertain")

// IsTurnDeliveryUncertain includes short writes, resets before headers and
// body read failures. It preserves the underlying error for cancellation and
// timeout handling. The gateway must not replay these attempts.
func IsTurnDeliveryUncertain(err error) bool {
	return errors.Is(err, errTurnDeliveryUncertain)
}

// DoTurn leases a single HTTP/1.1 connection for one approved Responses POST.
// The repository owns destination, trust and credential admission. The key is
// a lowercase SHA-256 digest of its private owner, session, turn and connection
// settings. It must be recomputed after any credential or routing change.
// Only call the returned function on an accepted response.completed, before
// Close, without first cancelling the attempt. Calling it is not a release.
//
// A clean Close transfers ownership only if the context is still live. The
// caller never waits for an SSE terminator: when the last chunk is separate,
// one bounded worker may confirm an empty tail. A positive byte count, error,
// invalid framing, cancellation before transfer or absent EOF retires the
// socket. The transport never retries after starting a Write.
func (p *H1Pool) DoTurn(ctx context.Context, method, rawURL string, ordered []HeaderKV, body []byte, proxyURL, key string, opts HTTP1Options) (*http.Response, func(), error) {
	turn := &h1TurnBody{ctx: ctx}
	resp, err := p.do(ctx, method, rawURL, ordered, body, proxyURL, key, opts, turn)
	if err != nil {
		return nil, nil, err
	}
	return resp, func() { turn.completed.Store(true) }, nil
}

func h1TurnPartition(key, method string, u *url.URL, ordered []HeaderKV, proxyURL string, opts HTTP1Options) (string, error) {
	invalid := errors.New("codexwire: invalid turn scope")
	if method != http.MethodPost || u.User != nil || u.EscapedPath() != "/backend-api/codex/responses" ||
		u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || len(key) != 2*sha256.Size || strings.ToLower(key) != key {
		return "", invalid
	}
	if _, err := hex.DecodeString(key); err != nil {
		return "", invalid
	}
	h := sha256.New()
	field := func(v string) {
		var n [8]byte
		binary.BigEndian.PutUint64(n[:], uint64(len(v)))
		h.Write(n[:])
		h.Write([]byte(v))
	}
	field(key)
	field(u.Scheme)
	field(u.Host)
	field(proxyURL)
	if opts.TLSProfile != nil {
		field(opts.TLSProfile.Name)
		field(opts.TLSProfile.RootCAID)
	} else {
		field("")
		field("")
	}
	// Defense in depth against a stale credential snapshot. Do not key on
	// per-request ids or the routing token returned by a previous response.
	for _, pair := range ordered {
		name := strings.ToLower(pair.Name)
		switch name {
		case "connection", "proxy-connection", "upgrade", "expect", "host", "content-length", "transfer-encoding", "trailer":
			return "", invalid
		case "authorization", "chatgpt-account-id", "cookie", "session-id", "thread-id", "x-codex-installation-id", "originator", "user-agent", "version":
			field(name)
			field(pair.Value)
		}
	}
	// Auxiliary partitions always contain a pipe. This key cannot alias one
	// and contains no plaintext proxy URL, session or authorization material.
	return "turn:" + hex.EncodeToString(h.Sum(nil)), nil
}

type h1TurnBody struct {
	ctx             context.Context
	pooled          *h1PooledBody
	raw, visible    *http.Response
	readMu          sync.Mutex
	readAny, closed bool
	completed       atomic.Bool
	once            sync.Once
	err             error
}

func (t *h1TurnBody) bind(raw *http.Response, b *h1PooledBody) *http.Response {
	connection := strings.Join(raw.Header.Values("Connection"), ",")
	b.reusable = b.reusable && (connection == "" || strings.EqualFold(connection, "keep-alive")) &&
		raw.StatusCode == http.StatusOK && raw.ProtoMinor == 1 &&
		len(raw.Trailer) == 0 && len(raw.Header.Values("Upgrade")) == 0 && len(raw.Header.Values("Content-Encoding")) == 0
	// net/http may write undeclared trailers into the original response
	// during the final read. Never mutate a caller's response after Close.
	visible := *raw
	visible.Trailer = raw.Trailer.Clone()
	visible.Body = t
	t.pooled, t.raw, t.visible = b, raw, &visible
	return &visible
}

func (t *h1TurnBody) Read(p []byte) (int, error) {
	t.readMu.Lock()
	defer t.readMu.Unlock()
	if t.closed {
		return 0, http.ErrBodyReadAfterClose
	}
	n, err := t.pooled.Read(p)
	if n > 0 {
		t.readAny = true
		if t.completed.Load() {
			t.pooled.reusable = false
		}
	}
	if err == io.EOF {
		t.visible.Trailer = t.raw.Trailer.Clone()
	} else if err != nil {
		err = errors.Join(errTurnDeliveryUncertain, err)
	}
	return n, err
}

func (t *h1TurnBody) Close() error {
	t.once.Do(func() {
		b := t.pooled
		approved := t.completed.Load()
		if !t.readMu.TryLock() {
			// Do not wait on a Read from a peer that has stopped sending.
			approved = false
			b.pool.discard(b.conn)
			t.readMu.Lock()
		}
		defer t.readMu.Unlock()
		t.closed = true
		b.stopCancel()
		b.reusable = b.reusable && approved && t.ctx.Err() == nil && t.readAny && !b.failed.Load() && len(t.raw.Trailer) == 0
		if b.reusable && !b.eof.Load() && len(t.raw.TransferEncoding) == 1 && t.finishChunked() {
			return
		}
		if err := b.Close(); err != nil {
			t.err = errors.Join(errTurnDeliveryUncertain, err)
		}
	})
	return t.err
}

// A separate final TLS record may hold just the terminator. Close transfers
// the exclusive lease to this bounded check. No caller Read may race it and
// the old request's cleanup can no longer affect this or a subsequent lease.
func (t *h1TurnBody) finishChunked() bool {
	b := t.pooled
	p := b.pool
	p.mu.Lock()
	_, known := p.all[b.conn]
	if !known || p.closed || p.finishing >= p.opts.MaxIdleConns {
		p.mu.Unlock()
		return false
	}
	p.finishing++
	p.mu.Unlock()
	deadline := time.Now().Add(100 * time.Millisecond)
	go func() {
		defer func() {
			_ = b.Close()
			p.mu.Lock()
			p.finishing--
			p.mu.Unlock()
		}()
		b.reusable = false
		if b.conn.nc.SetReadDeadline(deadline) != nil {
			return
		}
		var extra [1]byte
		n, err := b.Read(extra[:])
		b.reusable = n == 0 && err == io.EOF && len(t.raw.Trailer) == 0 && time.Now().Before(deadline) && b.conn.nc.SetReadDeadline(time.Time{}) == nil
	}()
	return true
}
