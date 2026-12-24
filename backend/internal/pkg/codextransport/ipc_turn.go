package codextransport

import (
	"context"
	"io"
	"mime"
	"net"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/http/httpguts"
)

var turnH1Scope = regexp.MustCompile(`^turn-h1-v1:[0-9a-f]{64}$`)

func turnEligible(req Request, h response, headers http.Header) bool {
	if req.Op != "http" || req.Method != http.MethodPost ||
		req.URL != "https://chatgpt.com/backend-api/codex/responses" ||
		!turnH1Scope.MatchString(req.Scope) ||
		h.Status != http.StatusOK || h.Protocol != "HTTP/1.1" ||
		len(headers.Values("Content-Encoding")) != 0 ||
		len(headers.Values("Trailer")) != 0 || len(headers.Values("Upgrade")) != 0 ||
		len(headers.Values("Connection")) > 1 || (len(headers.Values("Connection")) == 1 && !strings.EqualFold(headers.Get("Connection"), "keep-alive")) {
		return false
	}
	for _, kv := range req.Headers {
		if strings.EqualFold(kv[0], "Connection") && httpguts.HeaderValuesContainsToken([]string{kv[1]}, "close") {
			return false
		}
	}
	types := headers.Values("Content-Type")
	if len(types) != 1 {
		return false
	}
	media, _, err := mime.ParseMediaType(types[0])
	return err == nil && media == "text/event-stream"
}

func httpStream(ctx context.Context, c *net.UnixConn, req Request, h response, headers http.Header) io.ReadCloser {
	s := newStream(ctx, c)
	if !turnEligible(req, h, headers) {
		return s
	}
	return &turnStream{data: s}
}

// TurnCompletion returns a one-response signal for the owner of the original
// body, before wrapping or decompression. Call it only after observing the
// provider's response.completed and delivering it successfully, before Close.
func TurnCompletion(resp *http.Response) func() {
	if resp == nil {
		return nil
	}
	s, ok := resp.Body.(*turnStream)
	if !ok || s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.invalid || s.data.ctx.Err() != nil {
		return nil
	}
	return s.confirm
}

// One reader owns the IPC stream. Close never waits on socket I/O. It may
// transfer exclusive ownership to finish only when no Read is active.
type turnStream struct {
	data      *stream
	mu        sync.Mutex
	reading   bool
	closed    bool
	delivered bool
	confirmed bool
	invalid   bool
}

func (s *turnStream) confirm() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.closed && s.delivered && !s.invalid && s.data.ctx.Err() == nil {
		s.confirmed = true
	}
}

func (s *turnStream) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	s.mu.Lock()
	if s.reading {
		s.invalid = true
		s.mu.Unlock()
		return 0, errInterrupted
	}
	if s.closed {
		err := s.data.terminal
		s.mu.Unlock()
		if err == nil {
			err = errInterrupted
		}
		return 0, err
	}
	s.reading = true
	s.mu.Unlock()

	n, err := s.data.read(p, true)
	s.mu.Lock()
	s.reading = false
	if n > 0 {
		s.delivered = true
		if s.confirmed {
			s.invalid = true
		}
	}
	if err != nil && err != io.EOF {
		s.invalid = true
	}
	s.mu.Unlock()
	return n, err
}

func (s *turnStream) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	d := s.data
	// Stop the cancellation callback before taking the final context sample.
	// Once Close succeeds the caller may immediately cancel its child context.
	if s.reading || s.invalid || !s.confirmed || len(d.buf) != 0 ||
		!d.stop() || d.ctx.Err() != nil {
		s.mu.Unlock()
		return d.Close()
	}
	haveFinish := d.terminal == io.EOF
	s.mu.Unlock()
	go finishTurn(d, haveFinish, time.Now().Add(100*time.Millisecond))
	return nil
}

// The worker half-closes its write side after F and waits for a single empty
// K. Consume at most the five-byte F header and a one-byte EOF probe. A failed
// pool handoff never changes the result of the completed business exchange.
func finishTurn(s *stream, haveFinish bool, deadline time.Time) {
	defer func() { _ = s.Close() }()
	if s.conn.SetDeadline(deadline) != nil {
		return
	}
	if !haveFinish {
		kind, _, err := readFrame(s.conn, 0)
		if err != nil || kind != 'F' {
			return
		}
	}
	var extra [1]byte
	if n, err := s.conn.Read(extra[:]); n != 0 || err != io.EOF || !time.Now().Before(deadline) {
		return
	}
	_ = writeFrame(s.conn, 'K', nil)
}
