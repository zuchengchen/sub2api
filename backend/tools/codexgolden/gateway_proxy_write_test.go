//go:build linux

package main

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
)

type gatewayWriteProbe struct {
	bytes.Buffer
	writes int
	fail   error
}

func (w *gatewayWriteProbe) Write(b []byte) (int, error) {
	w.writes++
	if w.fail != nil {
		return 0, w.fail
	}
	return w.Buffer.Write(b)
}

func TestGatewaySourceLoopbackChunkedReply(t *testing.T) {
	response := func(body string) *http.Response {
		return &http.Response{StatusCode: 200, ProtoMajor: 1, ProtoMinor: 1, Header: http.Header{"Content-Type": {"text/event-stream"}},
			Body: io.NopCloser(strings.NewReader(body)), ContentLength: -1, TransferEncoding: []string{"chunked"}, Trailer: http.Header{"X-Result": {"complete"}}}
	}
	terminal := "event: response.completed\ndata: {}\n\n"
	for _, prefix := range []string{"", strings.Repeat("data: delta\n\n", 8192)} {
		body := prefix + terminal
		var direct bytes.Buffer
		if err := response(body).Write(&direct); err != nil {
			t.Fatal(err)
		}
		probe := &gatewayWriteProbe{}
		if err := writeGatewayLoopbackResponse(probe, response(body)); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(direct.Bytes(), probe.Bytes()) || !strings.HasSuffix(probe.String(), "0\r\nX-Result: complete\r\n\r\n") {
			t.Fatal("changed or incomplete HTTP framing")
		}
		if prefix == "" && probe.writes != 1 {
			t.Fatalf("short reply split into %d writes", probe.writes)
		}
		probe = &gatewayWriteProbe{fail: io.ErrClosedPipe}
		if err := writeGatewayLoopbackResponse(probe, response(body)); !errors.Is(err, io.ErrClosedPipe) {
			t.Fatalf("lost write/flush failure: %v", err)
		}
	}
}
