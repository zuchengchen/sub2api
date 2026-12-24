//go:build unit

package service

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/codextransport"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type codexTurnRejectionRepo struct {
	AccountRepository
	disabled int
	free     []*Account
}

func (r *codexTurnRejectionRepo) SetError(context.Context, int64, string) error {
	r.disabled++
	return nil
}

func (r *codexTurnRejectionRepo) ApplyOpenAIFreePlanIfUnchanged(_ context.Context, a *Account) (bool, error) {
	r.free = append(r.free, a)
	return true, nil
}

func TestCodexTurnBareRejectionAccountEffects(t *testing.T) {
	const (
		rate         = `{"type":"rate_limit_error","code":"rate_limit_exceeded","message":"slow down"}`
		free         = `{"type":"rate_limit_error","code":"rate_limit_exceeded","plan_type":"free","message":"slow down"}`
		unauthorized = `{"type":"authentication_error","code":"invalid_api_key","message":"unauthorized"}`
		forbidden    = `{"type":"permission_error","code":"invalid_api_key","status_code":403,"message":"credential rejected"}`
		failed       = `{"type":"response.failed","response":{"id":"resp_small","status":"failed","error":` + rate
		metered      = `,"usage":{"input_tokens":7,"output_tokens":2,"total_tokens":9}}}`
		delta        = `data: {"type":"response.output_text.delta","delta":"partial"}` + "\n\n"
	)
	event := func(kind, body string) string { return "event: " + kind + "\ndata: " + body + "\n\n" }
	bare := func(e string) string { return event("error", `{"type":"error","error":`+e+`}`) }
	completed := event("response.completed", confirmedEvent)
	for _, tc := range []struct {
		name, stream                     string
		rateLimits                       int64
		disabled, freePlans, afterOutput int
		success, retry, unscoped, cut    bool
		inputTokens                      int
	}{
		{name: "429_eof", stream: bare(rate), rateLimits: 1},
		{name: "429_repeated_eof", stream: bare(rate) + bare(rate), rateLimits: 1},
		{name: "429_read_error", stream: bare(rate), cut: true},
		{name: "429_completed", stream: bare(rate) + completed, success: true, inputTokens: 3},
		{name: "429_metered_failed", stream: bare(rate) + event("response.failed", failed+metered), rateLimits: 1, inputTokens: 7},
		// A definite rejection with no execution or usage retains the original
		// failover signal. Only the authoritative failed frame may update health.
		{name: "429_rejected_without_usage", stream: bare(rate) + event("response.failed", failed+"}}"), rateLimits: 1, retry: true},
		{name: "429_superseded_by_metered_403", stream: bare(rate) + event("response.failed", `{"type":"response.failed","response":{"id":"resp_small","status":"failed","error":`+forbidden+metered), disabled: 1, inputTokens: 7},
		{name: "401_eof", stream: bare(unauthorized), disabled: 1},
		{name: "403_eof", stream: bare(forbidden), disabled: 1},
		{name: "free_eof", stream: bare(free), freePlans: 1},
		{name: "free_completed", stream: bare(free) + completed, success: true, inputTokens: 3},
		{name: "429_after_output", stream: delta + bare(rate), rateLimits: 1, afterOutput: 1},
		{name: "429_unscoped", stream: bare(rate), unscoped: true, rateLimits: 1, retry: true},
	} {
		for _, rust := range []bool{false, true} {
			for _, path := range []string{"native", "native_async", "passthrough"} {
				t.Run(fmt.Sprintf("%s/rust=%t/%s", tc.name, rust, path), func(t *testing.T) {
					cfg := &config.Config{}
					if path == "native_async" {
						cfg.Gateway.StreamDataIntervalTimeout = 60
					}
					repo := &codexTurnRejectionRepo{}
					svc := &OpenAIGatewayService{cfg: cfg, toolCorrector: NewCodexToolCorrector(), accountRepo: repo}
					if tc.disabled > 0 {
						svc.rateLimitService = &RateLimitService{accountRepo: repo}
					}
					a := &Account{ID: 42, Platform: PlatformOpenAI, Type: AccountTypeOAuth,
						Credentials: map[string]any{"access_token": "selected", "plan_type": "plus"}}
					sent := snapshotOAuthRefreshAccount(a)
					sent.Credentials["access_token"] = "sent"
					rec := httptest.NewRecorder()
					c, _ := gin.CreateTestContext(rec)
					c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
					up := httptest.NewRequest(http.MethodPost, "https://chatgpt.com/backend-api/codex/responses", nil)
					up.Header.Set("Authorization", "Bearer sent")
					if rust {
						up = codextransport.MarkResponse(up)
					}
					var reader io.Reader = strings.NewReader(tc.stream)
					if tc.cut {
						reader = io.MultiReader(reader, iotest.ErrReader(io.ErrUnexpectedEOF))
					}
					resp := &http.Response{StatusCode: http.StatusOK, Request: up, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(reader)}
					if !tc.unscoped {
						MarkCodexTurnResponse(resp, func(int64) { t.Error("error-bearing connection returned to pool") })
					}
					markOpenAIUpstreamAttempt(resp, up, sent, true, "gpt-5")
					require.Equal(t, rust, codextransport.IsResponse(resp))
					require.Equal(t, !tc.unscoped, isCodexTurnResponse(resp))
					var usage *OpenAIUsage
					var err error
					if path == "passthrough" {
						var result *openaiStreamingResultPassthrough
						result, err = svc.handleStreamingResponsePassthrough(c.Request.Context(), resp, c, a, time.Now(), "gpt-5", "gpt-5")
						if result != nil {
							usage = result.usage
						}
					} else {
						var result *openaiStreamingResult
						result, err = svc.handleStreamingResponse(c.Request.Context(), resp, c, a, time.Now(), "gpt-5", "gpt-5")
						if result != nil {
							usage = result.usage
						}
					}
					require.NoError(t, resp.Body.Close())
					require.Equal(t, tc.rateLimits, svc.openaiOAuth429WindowCount.Load())
					require.Equal(t, tc.disabled, repo.disabled)
					require.Len(t, repo.free, tc.freePlans)
					if tc.freePlans > 0 {
						require.Same(t, sent, repo.free[0])
					}
					if tc.inputTokens != 0 {
						require.NotNil(t, usage)
						require.Equal(t, tc.inputTokens, usage.InputTokens)
						require.Equal(t, 2, usage.OutputTokens)
					}
					var failover *UpstreamFailoverError
					switch {
					case tc.success:
						require.NoError(t, err)
						require.Contains(t, rec.Body.String(), "response.completed")
						require.NotContains(t, rec.Body.String(), "response.failed")
					case tc.retry:
						require.ErrorAs(t, err, &failover)
						require.Equal(t, http.StatusTooManyRequests, failover.StatusCode)
						require.NotNil(t, failover.StreamFailedFrame)
						if !tc.unscoped {
							require.Contains(t, string(failover.StreamFailedFrame.Payload), `"type":"response.failed"`)
						}
						require.False(t, c.Writer.Written())
					default:
						require.Error(t, err)
						require.NotErrorAs(t, err, &failover)
						if !tc.cut {
							require.Equal(t, 1, strings.Count(rec.Body.String(), "event: response.failed"))
						}
					}
					require.NotContains(t, rec.Body.String(), "event: error")
					afterOutput := 0
					if raw, ok := c.Get(OpsUpstreamErrorsKey); ok {
						for _, e := range raw.([]*OpsUpstreamErrorEvent) {
							if e.Kind == openAIStreamFailedAfterOutputKind {
								afterOutput++
							}
						}
					}
					require.Equal(t, tc.afterOutput, afterOutput)
				})
			}
		}
	}
}
