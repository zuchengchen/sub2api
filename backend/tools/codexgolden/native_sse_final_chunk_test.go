//go:build linux

package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net"
	"testing"
)

// Exercise only the last chunk. All event bytes have already been written
// successfully and must remain available as evidence even on a failed tail.
type finalChunkConn struct {
	net.Conn
	fixture          *fakeUpstream
	writes, tails, n int
	err              error
	premature        bool
}

func (c *finalChunkConn) Write(p []byte) (int, error) {
	c.writes++
	if !bytes.Equal(p, []byte("0\r\n\r\n")) {
		return len(p), nil
	}
	c.tails++
	c.premature = c.fixture.records[0].NativeResponse != nil
	return c.n, c.err
}

func checkNativeSSEFinalChunk(t *testing.T, n int, err error, h2 bool) {
	t.Helper()
	f := &fakeUpstream{}
	row := record{Conn: 7, Kind: "http_request"}
	if h2 {
		row.H2 = &h2Observation{StreamID: 3}
	}
	seq := f.add(row)
	events := []map[string]any{
		{"type": "response.created"},
		{"type": "response.completed", "text": "0\r\n\r\n"},
	}
	conn := &finalChunkConn{fixture: f, n: n, err: err}
	f.writeSSE(conn, seq, row.Conn, events)
	if conn.writes != len(events)+2 || conn.tails != 1 {
		t.Fatalf("unexpected SSE write inventory (%d writes, %d terminators)", conn.writes, conn.tails)
	}
	if conn.premature {
		t.Fatal("completion recorded before final chunk write")
	}
	e := f.records[0].NativeResponse
	if e == nil || e.Conn != row.Conn || e.RequestSeq != seq || e.Status != 200 || len(e.Events) != len(events) || e.RequestObservedAtUnixNano <= 0 {
		t.Fatal("missing or unbound event evidence")
	}
	for i, ev := range events {
		expected, marshalErr := json.Marshal(ev)
		if marshalErr != nil || !bytes.Equal(expected, e.Events[i]) {
			t.Fatalf("SSE event %d changed", i)
		}
	}
	if h2 {
		if e.Complete {
			t.Fatal("internal pipe completion bypassed HTTP/2 delivery")
		}
		f.confirmNativeH2(row.Conn, row.H2.StreamID, true)
		e = f.records[0].NativeResponse
	}
	want := n == 5 && err == nil
	if e.Complete != want || e.WriteError == want || e.fixtureComplete != want {
		t.Fatalf("unexpected final chunk evidence (complete=%t, writeError=%t)", e.Complete, e.WriteError)
	}
}

func TestNativeSSEFinalChunkComplete(t *testing.T)   { checkNativeSSEFinalChunk(t, 5, nil, false) }
func TestNativeSSEFinalChunkShortWrite(t *testing.T) { checkNativeSSEFinalChunk(t, 4, nil, false) }
func TestNativeSSEFinalChunkFailed(t *testing.T) {
	checkNativeSSEFinalChunk(t, 0, io.ErrClosedPipe, false)
}
func TestNativeSSEFinalChunkFullWithError(t *testing.T) {
	checkNativeSSEFinalChunk(t, 5, io.ErrClosedPipe, false)
}
func TestNativeSSEFinalChunkH2Complete(t *testing.T)   { checkNativeSSEFinalChunk(t, 5, nil, true) }
func TestNativeSSEFinalChunkH2ShortWrite(t *testing.T) { checkNativeSSEFinalChunk(t, 4, nil, true) }
