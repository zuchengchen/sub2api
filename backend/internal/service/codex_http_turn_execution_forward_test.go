//go:build unit

package service

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/pkg/codextransport"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// Exercise both Forward paths through the OAuth recovery loop using the
// in-memory auth fixture. The synthetic upstream marks each scoped HTTP/1.1
// response just as the Go or Rust adapter would.
func TestCodexTurnHTTPExecutionForward(t *testing.T) {
	const (
		request   = `{"model":"gpt-6-luna","stream":true,"instructions":"test","input":"Say OK."}`
		auth      = `{"message":"token expired","type":"invalid_request_error","code":"token_expired"}`
		quota     = `{"message":"usage limit reached","type":"usage_limit_reached","resets_in_seconds":120}`
		usage     = `{"input_tokens":19,"output_tokens":3,"input_tokens_details":{"cached_tokens":4}}`
		tool      = `[{"type":"function_call","name":"synthetic","call_id":"call_private"}]`
		refused   = `{"error":` + auth + `}`
		completed = "data: " + `{"type":"response.output_text.delta","delta":"OK","output_index":0,"content_index":0}` + "\n\n" +
			"data: " + `{"type":"response.completed","response":{"id":"resp_recovered","model":"gpt-6-luna","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"OK"}]}],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}` + "\n\n"
	)
	cases := []struct {
		name   string
		status int
		body   string
		// Number of clean 401s before the response under test.
		rejected          int
		metered, failover bool
	}{
		{name: "first_401_usage", status: 401, body: `{"error":` + auth + `,"usage":` + usage + `}`, metered: true},
		{name: "reloaded_401_usage", status: 401, body: `{"type":"response.failed","response":{"id":"resp_auth","status":"failed","error":` + auth + `,"usage":` + usage + `}}`, rejected: 1, metered: true},
		{name: "first_401_tool", status: 401, body: `{"error":` + auth + `,"output":` + tool + `}`},
		{name: "quota_429_usage", status: 429, body: `{"error":` + quota + `,"usage":` + usage + `}`, metered: true},
		{name: "quota_429_tool", status: 429, body: `{"error":` + quota + `,"response":{"output":` + tool + `}}`},
		{name: "quota_429_output_with_echoed_usage", status: 429, body: `{"error":` + quota + `,"output":` + tool + `,"data":{"usage":` + usage + `}}`},
		{name: "clean_401_reload_and_refresh", status: 200, body: completed, rejected: 2},
		{name: "clean_429_allows_failover", status: 429, body: `{"error":` + quota + `}`, failover: true},
	}
	for _, pass := range []bool{false, true} {
		for _, transport := range []string{"go", "rust"} {
			for _, tc := range cases {
				t.Run(fmt.Sprintf("passthrough_%t/%s/%s", pass, transport, tc.name), func(t *testing.T) {
					account, repo, executor, svc := newOpenAIInferenceUnauthorizedHTTPFixture()
					account.Extra = map[string]any{"openai_passthrough": pass, "openai_oauth_responses_websockets_v2_mode": OpenAIWSIngressModeOff}
					repo.account = snapshotOAuthRefreshAccount(account)
					// Keep the real OAuth provider and attempt tracking. The
					// in-memory account fixture has no quota persistence.
					svc.rateLimitService = nil
					var bodies []*openAIRecoveryBody
					svc.httpUpstream = &openAIRecoveryUpstream{do: func(req *http.Request, _ string, id int64, _ int) (*http.Response, error) {
						require.Equal(t, account.ID, id)
						require.Equal(t, http.MethodPost, req.Method)
						require.Equal(t, chatgptCodexURL, req.URL.String())
						require.Less(t, len(bodies), tc.rejected+1, "unexpected business replay")
						if n := len(bodies); n > 0 {
							require.True(t, bodies[n-1].closed)
						}
						require.NotNil(t, req.GetBody, "the request must permit a legitimate auth resend")
						_, err := io.Copy(io.Discard, req.Body)
						require.NoError(t, err)
						require.NoError(t, req.Body.Close())
						status, payload := tc.status, tc.body
						if len(bodies) < tc.rejected {
							status, payload = http.StatusUnauthorized, refused
						}
						media, bearer := "application/json", "Bearer rejected-access"
						if status == http.StatusOK {
							media, bearer = "text/event-stream", "Bearer repaired-access"
						}
						require.Equal(t, bearer, req.Header.Get("Authorization"))
						body := &openAIRecoveryBody{Reader: strings.NewReader(payload)}
						bodies = append(bodies, body)
						if transport == "rust" {
							req = codextransport.MarkResponse(req)
						}
						resp := &http.Response{Request: req, StatusCode: status, Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
							Header: http.Header{"Content-Type": {media}, "X-Request-Id": {"turn-http-execution"}},
							Body:   body, ContentLength: int64(len(payload))}
						MarkCodexTurnResponse(resp, nil)
						require.Equal(t, transport == "rust", codextransport.IsResponse(resp))
						return resp, nil
					}}
					rec := httptest.NewRecorder()
					c, _ := gin.CreateTestContext(rec)
					c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(request))
					c.Request.Header.Set("Content-Type", "application/json")
					c.Request.Header.Set("User-Agent", "codex_cli_rs/"+codextransport.Version)
					result, err := svc.Forward(c.Request.Context(), c, account, []byte(request))
					require.Equal(t, pass, c.GetBool("openai_passthrough"))
					require.Len(t, bodies, tc.rejected+1)
					for _, body := range bodies {
						require.True(t, body.closed)
					}
					if tc.status == http.StatusOK {
						require.NoError(t, err)
						require.EqualValues(t, 1, executor.calls.Load())
						require.NotNil(t, result)
						require.Contains(t, rec.Body.String(), "response.completed")
						return
					}
					require.Error(t, err)
					require.Zero(t, executor.calls.Load())
					var failure *UpstreamFailoverError
					if tc.failover {
						require.ErrorAs(t, err, &failure)
						require.Equal(t, http.StatusTooManyRequests, failure.StatusCode)
						require.True(t, failure.ShouldRetryNextAccount())
						require.Nil(t, result)
						require.False(t, c.Writer.Written())
						return
					}
					require.False(t, errors.As(err, &failure), "failover bypasses partial usage submission")
					require.True(t, c.Writer.Written())
					require.GreaterOrEqual(t, rec.Code, 400)
					require.NotEmpty(t, rec.Body.String())
					require.NotContains(t, rec.Body.String(), "call_private")
					if tc.metered {
						require.NotNil(t, result)
						require.Equal(t, "turn-http-execution", result.RequestID)
						require.True(t, result.Stream)
						require.False(t, result.EstimatedUsage)
						require.False(t, result.SkipFailureBilling)
						require.Equal(t, OpenAIUsage{InputTokens: 19, OutputTokens: 3, CacheReadInputTokens: 4}, result.Usage)
					} else if result != nil {
						require.False(t, result.EstimatedUsage)
						require.Equal(t, OpenAIUsage{}, result.Usage)
					}
				})
			}
		}
	}
}
