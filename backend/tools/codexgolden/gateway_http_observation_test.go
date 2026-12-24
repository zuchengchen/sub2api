//go:build linux

package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/pkg/codextransport"
)

func TestRustGoldenSSEFinalRead(t *testing.T) {
	const terminal = "data: {\"type\":\"response.completed\"}\n\n"
	for _, tc := range []struct {
		name string
		tail io.Reader
		ok   bool
	}{
		{"clean", strings.NewReader(""), true},
		{"extra", strings.NewReader("x"), false},
		{"reset", failedGoldenTail{}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, _ := http.NewRequest("POST", "https://chatgpt.com/backend-api/codex/responses", nil)
			reports := 0
			upstream := gatewayObservedHTTPUpstream{report: func(error) { reports++ }}
			resp := &http.Response{Request: codextransport.MarkResponse(req), StatusCode: 200,
				Header: http.Header{"Content-Type": {"text/event-stream; charset=utf-8"}},
				Body:   io.NopCloser(io.MultiReader(strings.NewReader(terminal), tc.tail))}
			upstream.observe(req, resp)
			payload := make([]byte, len(terminal))
			if _, err := io.ReadFull(resp.Body, payload); err != nil || string(payload) != terminal {
				t.Fatal("terminal delivery changed", err)
			}
			err := resp.Body.Close()
			if err != resp.Body.Close() || (err == nil) != tc.ok || (reports == 0) != tc.ok || reports > 1 {
				t.Fatalf("unexpected close result: %v (%d reports)", err, reports)
			}
		})
	}
}

type failedGoldenTail struct{}

func (failedGoldenTail) Read([]byte) (int, error) {
	return 0, errors.New("post-terminal read failed")
}

func TestGatewayHTTPObservationIsCausalAndRequiresActualResponse(t *testing.T) {
	request, _ := http.NewRequest("POST", "https://chatgpt.com/backend-api/codex/responses", nil)
	first, a := withGatewayIngressHTTPObservation(request)
	second, b := withGatewayIngressHTTPObservation(request)
	child, cancel := context.WithCancel(first.Context())
	defer cancel()
	observeGatewayIngressHTTP(first.WithContext(child), &http.Response{StatusCode: 200})
	observeGatewayIngressHTTP(first, &http.Response{StatusCode: 401})
	observeGatewayIngressHTTP(second, &http.Response{StatusCode: 200})
	observeGatewayIngressHTTP(first, nil)
	observeGatewayIngressHTTP(request, &http.Response{StatusCode: 200})
	for _, target := range []string{"https://auth.openai.com/oauth/token", "https://chatgpt.com/backend-api/codex/models"} {
		other, _ := http.NewRequestWithContext(first.Context(), "POST", target, nil)
		observeGatewayIngressHTTP(other, &http.Response{StatusCode: 200})
	}
	if a.responses.Load() != 2 || b.responses.Load() != 1 {
		t.Fatalf("ingress causal counts differ: first=%d second=%d", a.responses.Load(), b.responses.Load())
	}
}
