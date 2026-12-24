//go:build unit

package service

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/codextransport"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

const confirmedBody = `{"id":"resp_small","object":"response","status":"completed","output":[{"type":"message","status":"completed","role":"assistant","content":[{"type":"output_text","text":"ok"}]}],"usage":{"input_tokens":3,"output_tokens":2,"total_tokens":5}}`
const confirmedEvent = `{"type":"response.completed","response":` + confirmedBody + `}`

func TestCodexRustConfirmedTextRejectsAmbiguity(t *testing.T) {
	require.True(t, confirmedCodexText([]byte(confirmedBody), false, ""))
	require.True(t, confirmedCodexText([]byte(confirmedEvent), true, "resp_small"))
	require.False(t, confirmedCodexText([]byte(confirmedEvent), true, "resp_other"))
	for _, pair := range [][2]string{
		{"response.completed", "response.done"}, {"response.completed", "response.failed"},
		{`"status":"completed"`, `"status":"incomplete"`},
		{`"status":"completed"`, `"status":"completed","status":"failed"`},
		{`"usage":`, `"error":{},"usage":`},
		{`"message"`, `"function_call"`}, {`"message"`, `"reasoning"`},
		{`"ok"`, `"   "`}, {`"ok"`, `"\n"`}, {`"ok"`, `"` + strings.Repeat("x", 16<<10) + `"`},
		{`"output_tokens":2`, `"output_tokens":0`}, {`"output_tokens":2`, `"output_tokens":1.5`},
	} {
		data := strings.Replace(confirmedEvent, pair[0], pair[1], 1)
		require.False(t, confirmedCodexText([]byte(data), true, ""), pair[0])
	}
	require.False(t, confirmedCodexText([]byte(confirmedEvent[:len(confirmedEvent)-1]), true, ""))
	require.False(t, confirmedCodexText([]byte(confirmedEvent+"{}"), true, ""))
}

func TestCodexRustConfirmedHTTP(t *testing.T) {
	for _, pass := range []bool{false, true} {
		for _, stream := range []bool{false, true} {
			for _, rust := range []bool{false, true} {
				svc := &OpenAIGatewayService{cfg: &config.Config{}, toolCorrector: NewCodexToolCorrector()}
				a := &Account{ID: 1, Platform: PlatformOpenAI, Type: AccountTypeOAuth}
				rec := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(rec)
				c.Request = httptest.NewRequest("POST", "/v1/responses", nil)
				up := httptest.NewRequest("POST", "https://chatgpt.com/backend-api/codex/responses", nil)
				if rust {
					up = codextransport.MarkResponse(up)
				}
				body, ct := confirmedBody, "application/json"
				if stream {
					body = "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"response_id\":\"resp_small\",\"delta\":\"ok\"}\n\nevent: response.completed\ndata: " + confirmedEvent + "\n\n"
					ct = "text/event-stream"
				}
				resp := &http.Response{StatusCode: 200, Request: up, Header: http.Header{"Content-Type": {ct}}, Body: io.NopCloser(strings.NewReader(body))}
				before := SnapshotCodexConfirmed()
				var err error
				ctx := c.Request.Context()
				switch {
				case stream && pass:
					_, err = svc.handleStreamingResponsePassthrough(ctx, resp, c, a, time.Now(), "gpt-5", "gpt-5")
				case stream:
					_, err = svc.handleStreamingResponse(ctx, resp, c, a, time.Now(), "gpt-5", "gpt-5")
				case pass:
					_, err = svc.handleNonStreamingResponsePassthrough(ctx, resp, c, a, "gpt-5", "gpt-5")
				default:
					_, err = svc.handleNonStreamingResponse(ctx, resp, c, a, "gpt-5", "gpt-5")
				}
				require.NoError(t, resp.Body.Close())
				require.NoError(t, err)
				require.Contains(t, rec.Body.String(), "ok")
				if rust && stream {
					before.HTTPSSE++
				} else if rust {
					before.HTTPUnary++
				}
				require.Equal(t, before, SnapshotCodexConfirmed(), "stream=%v pass=%v rust=%v", stream, pass, rust)
			}
		}
	}
}

func TestCodexRustConfirmedSSERequiresDispatch(t *testing.T) {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest("POST", "/v1/responses", nil)
	c.Data(200, "text/event-stream", []byte("data: "+confirmedEvent+"\n\n"))
	resp := &http.Response{StatusCode: 200, Request: codextransport.MarkResponse(httptest.NewRequest("POST", "https://chatgpt.com/backend-api/codex/responses", nil))}
	before := SnapshotCodexConfirmed()
	for _, name := range []string{"failed-write", "truncated", "suppressed", "duplicate", "aux", "unauthorized"} {
		var s codexSSEConfirmation
		r := *resp
		if name == "aux" {
			r.Request = codextransport.MarkResponse(httptest.NewRequest("GET", "https://chatgpt.com/backend-api/codex/models", nil))
		}
		if name == "unauthorized" {
			r.StatusCode = 401
		}
		s.observe(&r, []byte(confirmedEvent), "response.completed", "resp_small", name == "suppressed")
		if name == "duplicate" {
			s.observe(&r, []byte(confirmedEvent), "response.completed", "resp_small", false)
		}
		s.dispatched = name != "truncated"
		s.finish(c, name != "failed-write")
		require.Equal(t, before, SnapshotCodexConfirmed(), name)
	}
}

func TestCodexRustConfirmedWSConcurrent(t *testing.T) {
	require.False(t, (&openAIWSConnLease{}).rustConfirmedTransport())
	require.True(t, (&openAIWSConnLease{conn: &openAIWSConn{ws: &codextransport.WS{}}}).rustConfirmedTransport())
	before := SnapshotCodexConfirmed()
	var wg sync.WaitGroup
	ctx, stop := context.WithCancel(context.Background())
	stop()
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var s codexPassthroughConfirmation
			data := []byte(confirmedEvent)
			s.terminal(t.Context(), 0, 1, true, data, "resp_small") // prewarm
			s.terminal(t.Context(), 1, 2, false, data, "resp_small")
			s.terminal(ctx, 2, 3, true, data, "resp_small")
			s.terminal(t.Context(), 3, 4, true, data, "resp_other")
			s.terminal(t.Context(), 4, 5, true, data, "resp_small")
			s.terminal(t.Context(), 4, 5, true, data, "resp_small") // replayed terminal
			s.terminal(t.Context(), 6, 6, true, data, "resp_small") // ambiguous writes
		}()
	}
	wg.Wait()
	before.WSPassthrough += 16
	require.Equal(t, before, SnapshotCodexConfirmed())
}
