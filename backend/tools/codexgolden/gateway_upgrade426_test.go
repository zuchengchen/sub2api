//go:build linux

package main

import (
	"errors"
	"io"
	"net"
	"testing"
)

type pending426Conn struct {
	net.Conn
	delivered chan string
	resume    chan struct{}
	err       error
}

func (c *pending426Conn) Write(p []byte) (int, error) {
	c.delivered <- string(p)
	<-c.resume
	return len(p), c.err
}

func TestGatewayUpgrade426Snapshot(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want int64
	}{
		{"complete", nil, 1},
		{"writeError", io.ErrClosedPipe, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := new(fakeUpstream)
			seq := f.add(record{Kind: "ws_handshake", Conn: 1})
			c := &pending426Conn{delivered: make(chan string), resume: make(chan struct{}), err: tc.err}
			done := make(chan error, 1)
			go func() { done <- f.writeUpgrade426(c, seq, 1) }()
			if got := <-c.delivered; got != "HTTP/1.1 426 Upgrade Required\r\ncontent-length: 0\r\n\r\n" {
				t.Errorf("unexpected rejection %q", got)
			}
			if f.upgrade426Mu.TryLock() {
				f.upgrade426Mu.Unlock()
				t.Error("snapshot could pass an unfinished 426 write")
			}
			started := make(chan struct{})
			snapshot := make(chan int64, 1)
			go func() { close(started); snapshot <- f.upgrade426Count() }()
			<-started
			close(c.resume)
			if n := <-snapshot; n != tc.want {
				t.Errorf("snapshot %d, want %d", n, tc.want)
			}
			if err := <-done; !errors.Is(err, tc.err) {
				t.Fatal(err)
			}
			ev := f.records[0].NativeResponse
			if ev == nil || ev.Status != 426 || ev.Complete != (tc.err == nil) || ev.WriteError != (tc.err != nil) {
				t.Fatalf("wrong evidence %#v", ev)
			}
		})
	}
}

func TestGatewayUpgrade426ShortWrite(t *testing.T) {
	f := new(fakeUpstream)
	seq := f.add(record{Kind: "ws_handshake", Conn: 1})
	if err := f.writeUpgrade426(nativeShortWriteConn{}, seq, 1); !errors.Is(err, io.ErrShortWrite) {
		t.Fatalf("short write: %v", err)
	}
	if f.upgrade426Count() != 0 {
		t.Fatal("short 426 counted as delivered")
	}
	if ev := f.records[0].NativeResponse; ev == nil || ev.Complete || !ev.WriteError {
		t.Fatalf("short write evidence %#v", ev)
	}
}
