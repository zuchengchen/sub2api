//go:build linux

package main

import (
	"context"
	"errors"
	"io"
	"mime"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/codextransport"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/Wei-Shaw/sub2api/internal/service"
)

type gatewayIngressHTTPKey struct{}
type gatewayIngressHTTPObservation struct{ responses atomic.Int64 }
type gatewayObservedHTTPUpstream struct {
	service.HTTPUpstream
	report func(error)
}

// The product may stop reading at the terminal event's blank line. Its
// fixture must additionally witness the worker's real end frame. Closing
// a Unix stream with unread data can reset the opposite reader. Do not
// consume any additional SSE payload or translate a reset into EOF.
type observedRustSSE struct {
	body   io.ReadCloser
	report func(error)
	mu     sync.Mutex
	once   sync.Once
	err    error
}

func (b *observedRustSSE) Read(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.body.Read(p)
}

func (b *observedRustSSE) Close() error {
	b.once.Do(func() {
		if !b.mu.TryLock() {
			b.err = errors.New("Rust SSE observer closed during an active read")
			_ = b.body.Close()
		} else {
			defer b.mu.Unlock()
			done := make(chan struct{})
			timer := time.AfterFunc(5*time.Second, func() {
				_ = b.body.Close()
				close(done)
			})
			var extra [1]byte
			n, err := b.body.Read(extra[:])
			if !timer.Stop() {
				<-done
				b.err = errors.New("Rust SSE observer timed out awaiting the final frame")
			} else {
				b.err = b.body.Close()
				if n != 0 || err != io.EOF {
					b.err = errors.New("Rust SSE terminal missing clean EOF or followed by extra data")
				}
			}
		}
		if b.err != nil {
			b.report(b.err)
		}
	})
	return b.err
}

func (u gatewayObservedHTTPUpstream) observe(request *http.Request, response *http.Response) {
	observeGatewayIngressHTTP(request, response)
	if u.report == nil || !codextransport.IsResponse(response) || response.StatusCode != http.StatusOK ||
		request == nil || request.URL == nil || request.Method != http.MethodPost || request.URL.Path != "/backend-api/codex/responses" {
		return
	}
	if kind, _, _ := mime.ParseMediaType(response.Header.Get("Content-Type")); kind == "text/event-stream" && response.Body != nil {
		response.Body = &observedRustSSE{body: response.Body, report: u.report}
	}
}

func observeGatewayIngressHTTP(request *http.Request, response *http.Response) {
	if request == nil || request.URL == nil || request.Method != "POST" || request.URL.Path != "/backend-api/codex/responses" || response == nil {
		return
	}
	if observer, ok := request.Context().Value(gatewayIngressHTTPKey{}).(*gatewayIngressHTTPObservation); ok {
		observer.responses.Add(1)
	}
}
func (u gatewayObservedHTTPUpstream) Do(request *http.Request, proxy string, accountID int64, concurrency int) (*http.Response, error) {
	response, err := u.HTTPUpstream.Do(request, proxy, accountID, concurrency)
	u.observe(request, response)
	return response, err
}
func (u gatewayObservedHTTPUpstream) DoWithTLS(request *http.Request, proxy string, accountID int64, concurrency int, profile *tlsfingerprint.Profile) (*http.Response, error) {
	response, err := u.HTTPUpstream.DoWithTLS(request, proxy, accountID, concurrency, profile)
	u.observe(request, response)
	return response, err
}
func withGatewayIngressHTTPObservation(request *http.Request) (*http.Request, *gatewayIngressHTTPObservation) {
	observer := &gatewayIngressHTTPObservation{}
	return request.WithContext(context.WithValue(request.Context(), gatewayIngressHTTPKey{}, observer)), observer
}
