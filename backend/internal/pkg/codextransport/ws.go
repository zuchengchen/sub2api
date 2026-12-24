package codextransport

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
)

// Upgrade includes a bounded error body so the existing recovery policy can
// distinguish an HTTP rejection from an interrupted or malformed handshake.
type Upgrade struct {
	Status     int
	Headers    http.Header
	Body       []byte
	Incomplete bool
}

type frame struct {
	typ  websocket.MessageType
	data []byte
}

type WS struct {
	c        *net.UnixConn
	live     bool
	closed   chan struct{}
	once     sync.Once
	write    chan struct{}
	pending  atomic.Bool
	ack      chan struct{}
	incoming chan frame
	pings    atomic.Int64
	readDone chan struct{}
	readErr  error // published by closing readDone and incoming
}

func OpenWS(ctx context.Context, req Request) (*WS, Upgrade, error) {
	req.Op = "ws"
	req.Method = http.MethodGet
	start := time.Now()
	c, h, err := send(ctx, req, nil)
	stats.ws.observe(start, err)
	if err != nil {
		return nil, Upgrade{}, err
	}
	r := Upgrade{Status: h.Status, Headers: h.header()}
	if h.Status != http.StatusSwitchingProtocols {
		s := newStream(ctx, c)
		defer s.Close()
		_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
		const capBytes = 64 << 10
		r.Body, err = io.ReadAll(io.LimitReader(s, capBytes+1))
		r.Incomplete = err != nil || len(r.Body) > capBytes
		if len(r.Body) > capBytes {
			r.Body = r.Body[:capBytes]
		}
		if r.Incomplete {
			if err == nil {
				err = errProtocol
			}
			return nil, r, NoReplay(err)
		}
		return nil, r, errors.New("Codex WebSocket upgrade rejected")
	}
	ws := &WS{c: c, live: !req.Compress, closed: make(chan struct{}), write: make(chan struct{}, 1), ack: make(chan struct{}, 1), incoming: make(chan frame, 1), readDone: make(chan struct{})}
	stats.inflight.Add(1)
	go ws.receive()
	return ws, r, nil
}

// Exactly one reader dispatches both receipts and data. A receipt certifies
// rustls/Tungstenite's successful write, not just a write to the local socket.
func (w *WS) receive() {
	defer close(w.incoming)
	defer w.CloseNow()
	// Publish a peer close before waking a pending write. Local cancellation
	// may close w.closed earlier, while this reader is still running.
	defer close(w.readDone)
	for {
		tag, data, err := readFrame(w.c, maxMessage)
		if err != nil {
			w.readErr = err
			return
		}
		switch tag {
		case 'T', 'B':
			typ := websocket.MessageText
			if tag == 'B' {
				typ = websocket.MessageBinary
			}
			select {
			case w.incoming <- frame{typ, data}:
			case <-w.closed:
				return
			}
		case 'W':
			if len(data) != 0 || !w.pending.CompareAndSwap(true, false) {
				w.readErr = errProtocol
				return
			}
			w.ack <- struct{}{}
		case 'P', 'A':
			if len(data) > 125 {
				w.readErr = errProtocol
				return
			}
			if tag == 'P' {
				w.pings.Add(1)
			}
		case 'C':
			if len(data) > 125 || len(data) == 1 {
				w.readErr = errProtocol
				return
			}
			e := websocket.CloseError{Code: websocket.StatusNoStatusRcvd}
			if len(data) >= 2 {
				e.Code = websocket.StatusCode(binary.BigEndian.Uint16(data))
				e.Reason = string(data[2:])
			}
			w.readErr = NoReplay(e)
			return
		case 'E':
			w.readErr = remoteError(data, false)
			return
		default:
			w.readErr = errProtocol
			return
		}
	}
}

func (w *WS) ReadFrame(ctx context.Context) (websocket.MessageType, []byte, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	select {
	case <-ctx.Done():
		return 0, nil, ctx.Err()
	case f, ok := <-w.incoming:
		if ok {
			return f.typ, f.data, nil
		}
		if w.readErr != nil {
			return 0, nil, w.readErr
		}
		return 0, nil, net.ErrClosed
	}
}
func (w *WS) ReadMessage(ctx context.Context) ([]byte, error) {
	_, data, err := w.ReadFrame(ctx)
	return data, err
}

// A peer may close instead of acknowledging a business frame. Preserve the
// typed close or cancellation without ever treating it as proof of non-delivery.
func (w *WS) interrupted(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return NoReplay(err)
	}
	select {
	case <-w.readDone:
		if w.readErr != nil {
			return NoReplay(w.readErr)
		}
	default:
	}
	return errInterrupted
}

func (w *WS) send(ctx context.Context, kind byte, data []byte) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if len(data) > maxBody {
		return &transportError{code: "message too large"}
	}
	select {
	case w.write <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	case <-w.closed:
		return net.ErrClosed
	}
	defer func() { <-w.write }()
	if err := ctx.Err(); err != nil {
		return err
	}
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
	}
	stop := context.AfterFunc(ctx, func() { _ = w.CloseNow() })
	defer stop()
	receipt := kind == 'T' || kind == 'B'
	if receipt {
		w.pending.Store(true)
	}
	if err := writeFrame(w.c, kind, data); err != nil {
		_ = w.CloseNow()
		return w.interrupted(ctx)
	}
	if !receipt {
		return nil
	}
	select {
	case <-w.ack:
		return nil
	case <-ctx.Done():
		_ = w.CloseNow()
	case <-w.closed:
	}
	// Receipt delivery and closure can become ready together. A queued W
	// proves a flushed upstream write even if cancellation won the select.
	select {
	case <-w.ack:
		return nil
	default:
		return w.interrupted(ctx)
	}
}
func (w *WS) WriteFrame(ctx context.Context, typ websocket.MessageType, b []byte) error {
	switch typ {
	case websocket.MessageText:
		return w.send(ctx, 'T', b)
	case websocket.MessageBinary:
		return w.send(ctx, 'B', b)
	default:
		return errProtocol
	}
}
func (w *WS) WriteJSON(ctx context.Context, v any) error {
	var b []byte
	switch x := v.(type) {
	case []byte:
		b = x
	case json.RawMessage:
		b = x
	case string:
		b = []byte(x)
	default:
		var err error
		b, err = json.Marshal(v)
		if err != nil {
			return err
		}
	}
	return w.send(ctx, 'T', b)
}
func (w *WS) UpstreamPingCount() int64          { return w.pings.Load() }
func (*WS) RequiresReaderLoop() bool            { return true }
func (*WS) SupportsIdlePingWithoutReader() bool { return false }
func (w *WS) Ping(ctx context.Context) error    { return w.send(ctx, 'P', nil) }
func (w *WS) CloseNow() error {
	w.once.Do(func() {
		close(w.closed)
		_ = w.c.Close()
		stats.inflight.Add(-1)
	})
	return nil
}
func (w *WS) Close() error {
	if w.live {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if w.send(ctx, 'C', []byte{3, 232}) == nil {
			select {
			case <-w.closed:
			case <-ctx.Done():
			}
		}
	}
	return w.CloseNow()
}
