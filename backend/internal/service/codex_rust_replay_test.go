package service

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/codextransport"
	"github.com/coder/websocket"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestCodexRustReplayWSDeliveryUnknown(t *testing.T) {
	rustLease := &openAIWSConnLease{conn: &openAIWSConn{ws: &codextransport.WS{}}}
	goLease := &openAIWSConnLease{conn: &openAIWSConn{}}
	for _, cause := range []error{io.ErrUnexpectedEOF, context.Canceled, context.DeadlineExceeded, websocket.CloseError{Code: websocket.StatusGoingAway}} {
		protected := rustLease.businessTransportError(cause)
		wrapped := wrapOpenAIWSFallback("read_event", protected)
		require.True(t, codextransport.IsTransportError(wrapped))
		require.ErrorIs(t, wrapped, cause)
		require.Equal(t, websocket.CloseStatus(cause), websocket.CloseStatus(wrapped))
		for _, stage := range []string{"write_upstream", "read_upstream"} {
			require.False(t, isOpenAIWSIngressTurnRetryable(wrapOpenAIWSIngressTurnError(stage, protected, false)))
		}
	}
	require.NoError(t, rustLease.businessTransportError(nil))
	require.True(t, isOpenAIWSIngressTurnRetryable(wrapOpenAIWSIngressTurnError("read_upstream", goLease.businessTransportError(io.ErrUnexpectedEOF), false)))
}

func TestCodexRustReplayIncompleteRejection(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	marked := codextransport.MarkResponse(req)
	require.False(t, codextransport.IsResponse(&http.Response{Request: req}))
	require.NoError(t, rustCodexIncompleteRejection(&http.Response{Request: req}, false))
	svc := &OpenAIGatewayService{cfg: &config.Config{}}
	const raw = `{"error":{"type":"invalid_request_error","message":"invalid token"}}`
	for _, status := range []int{http.StatusBadRequest, http.StatusUnauthorized, http.StatusServiceUnavailable} {
		body := io.MultiReader(strings.NewReader(raw), iotest.ErrReader(io.ErrUnexpectedEOF))
		resp := &http.Response{StatusCode: status, Request: marked, Body: io.NopCloser(body)}
		if status == http.StatusUnauthorized {
			require.False(t, isOpenAIHTTPAuthRejectionForRequest(req, resp))
		}
		read, err := svc.readUpstreamErrorBodyForRetry(resp)
		require.Equal(t, raw, string(read))
		require.ErrorIs(t, err, ErrOpenAIUpstreamStreamTruncated)
		require.True(t, codextransport.IsTransportError(err))
		require.NoError(t, resp.Body.Close())
		resp.Body = io.NopCloser(strings.NewReader(raw))
		read, err = svc.readUpstreamErrorBodyForRetry(resp)
		require.NoError(t, err)
		require.Equal(t, raw, string(read))
		require.NoError(t, resp.Body.Close())
	}
}

func TestCodexRustReplayResponsesStreamNoTerminal(t *testing.T) {
	for _, tc := range []struct {
		name      string
		rust      bool
		stop      error
		wantRetry bool
	}{
		{"go-empty", false, nil, true},
		{"go-read-error", false, io.ErrUnexpectedEOF, true},
		{"rust-empty", true, nil, false},
		{"rust-read-error", true, io.ErrUnexpectedEOF, false},
		{"rust-ipc", true, codextransport.NoReplay(io.ErrUnexpectedEOF), false},
		{"rust-canceled", true, codextransport.NoReplay(context.Canceled), false},
	} {
		for _, mode := range []string{"native", "passthrough"} {
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				svc := &OpenAIGatewayService{cfg: &config.Config{}, toolCorrector: NewCodexToolCorrector()}
				account := &Account{ID: 1, Platform: PlatformOpenAI, Type: AccountTypeOAuth}
				c, _ := gin.CreateTestContext(httptest.NewRecorder())
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
				req := c.Request.Clone(c.Request.Context())
				if tc.rust {
					req = codextransport.MarkResponse(req)
				}
				var body io.Reader = strings.NewReader("")
				if tc.stop != nil {
					body = iotest.ErrReader(tc.stop)
				}
				resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(body), Request: req}
				defer resp.Body.Close()
				var err error
				if mode == "native" {
					_, err = svc.handleStreamingResponse(context.Background(), resp, c, account, time.Now(), "gpt-5", "gpt-5")
				} else {
					_, err = svc.handleStreamingResponsePassthrough(context.Background(), resp, c, account, time.Now(), "gpt-5", "gpt-5")
				}
				require.Error(t, err)
				var retry *UpstreamFailoverError
				require.Equal(t, tc.wantRetry, errors.As(err, &retry) && retry.ShouldRetryNextAccount())
				if errors.Is(tc.stop, context.Canceled) {
					require.ErrorIs(t, err, context.Canceled)
				}
			})
		}
	}
}
