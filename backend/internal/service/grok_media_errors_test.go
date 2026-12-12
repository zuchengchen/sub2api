//go:build unit

package service

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/model"
	coderws "github.com/coder/websocket"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestGrokMediaUpstreamErrorFields(t *testing.T) {
	for _, tt := range []struct {
		name        string
		status      int
		body        string
		wantMessage string
		wantCode    string
	}{
		{"flat error", 400, `{"code":"invalid_image","error":"Image could not be decoded."}`, "Image could not be decoded.", "invalid_image"},
		{"nested error", 400, `{"code":"outer","error":{"code":"invalid_size","message":"Invalid size."}}`, "Invalid size.", "invalid_size"},
		{"message without code", 400, `{"error":"Invalid size."}`, "Invalid size.", ""},
		{"redact code query", 400, `{"error":"Invalid size.","code":"https://example.test?key=secret&n=1"}`, "Invalid size.", "https://example.test?key=***&n=1"},
		{"unknown object", 400, `{"error":{"debug":"private diagnostic"},"code":{"debug":"private code"}}`, "xAI upstream returned status 400", ""},
		{"content refusal", 403, `{"code":"permission-denied","error":"Content violates usage guidelines."}`, "Content violates usage guidelines.", "permission-denied"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			gin.SetMode(gin.TestMode)
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/edits", nil)
			repo := &grokQuotaAccountRepo{}
			svc := &OpenAIGatewayService{accountRepo: repo}
			account := &Account{ID: 1, Platform: PlatformGrok, Type: AccountTypeOAuth}
			_, err := svc.handleGrokMediaErrorResponse(context.Background(), &http.Response{
				StatusCode: tt.status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(tt.body)),
			}, c, account, "request-id", "grok-imagine-image")
			require.Error(t, err)
			var failover *UpstreamFailoverError
			require.False(t, errors.As(err, &failover))
			require.True(t, IsResponseCommitted(c))
			require.Equal(t, tt.status, recorder.Code)
			require.Equal(t, tt.wantMessage, gjson.GetBytes(recorder.Body.Bytes(), "error.message").String())
			require.Equal(t, tt.wantCode, gjson.GetBytes(recorder.Body.Bytes(), "error.code").String())
			if tt.wantCode == "" {
				require.False(t, gjson.GetBytes(recorder.Body.Bytes(), "error.code").Exists())
			}
			require.NotContains(t, recorder.Body.String(), "secret")
			require.NotContains(t, recorder.Body.String(), "private")
			require.Zero(t, repo.tempUnschedCalls)
			require.Zero(t, repo.rateLimitedCalls)
			require.Zero(t, repo.updateCalls)
		})
	}
}

func TestGrokMediaErrorRewritesKeepPriority(t *testing.T) {
	for _, tt := range []struct {
		name            string
		passthroughRule bool
		passthroughBody bool
	}{
		{name: "account error code filter"},
		{name: "configured response rule", passthroughRule: true},
		{name: "configured message passthrough", passthroughRule: true, passthroughBody: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			gin.SetMode(gin.TestMode)
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/edits", nil)
			account := &Account{ID: 1, Platform: PlatformGrok, Type: AccountTypeAPIKey, Credentials: map[string]any{
				"custom_error_codes_enabled": true, "custom_error_codes": []any{float64(http.StatusTooManyRequests)},
			}}
			wantStatus, wantMessage := http.StatusInternalServerError, "Upstream gateway error"
			if tt.passthroughRule {
				rules := &ErrorPassthroughService{}
				rule := newNonFailoverPassthroughRule(http.StatusBadRequest, "invalid_image", http.StatusUnprocessableEntity, "Configured error")
				rule.PassthroughBody = tt.passthroughBody
				rules.setLocalCache([]*model.ErrorPassthroughRule{rule})
				BindErrorPassthroughService(c, rules)
				wantStatus, wantMessage = http.StatusUnprocessableEntity, "Configured error"
				if tt.passthroughBody {
					wantMessage = "Original error: https://example.test?access_token=***"
				}
			}
			svc := &OpenAIGatewayService{accountRepo: &grokQuotaAccountRepo{}}
			_, err := svc.handleGrokMediaErrorResponse(context.Background(), &http.Response{
				StatusCode: http.StatusBadRequest, Header: http.Header{},
				Body: io.NopCloser(strings.NewReader(`{"code":"invalid_image","error":"Original error: https://example.test?access_token=secret"}`)),
			}, c, account, "request-id", "grok-imagine-image")
			require.Error(t, err)
			require.Equal(t, wantStatus, recorder.Code)
			require.Equal(t, wantMessage, gjson.GetBytes(recorder.Body.Bytes(), "error.message").String())
			require.False(t, gjson.GetBytes(recorder.Body.Bytes(), "error.code").Exists())
		})
	}
}

func TestGrokMediaRetryableErrorKeepsOriginalBody(t *testing.T) {
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/edits", nil)
	body := `{"code":"temporarily_unavailable","error":"Try again later"}`
	svc := &OpenAIGatewayService{accountRepo: &grokQuotaAccountRepo{}}
	_, err := svc.handleGrokMediaErrorResponse(context.Background(), &http.Response{
		StatusCode: http.StatusServiceUnavailable, Header: http.Header{"X-Request-Id": {"request-id"}},
		Body: io.NopCloser(strings.NewReader(body)),
	}, c, &Account{ID: 1, Platform: PlatformGrok, Type: AccountTypeOAuth}, "request-id", "grok-imagine-image")
	var failover *UpstreamFailoverError
	require.ErrorAs(t, err, &failover)
	require.Equal(t, http.StatusServiceUnavailable, failover.StatusCode)
	require.Equal(t, body, string(failover.ResponseBody))
	require.Equal(t, "request-id", failover.ResponseHeaders.Get("X-Request-Id"))
	require.False(t, IsResponseCommitted(c))
	require.False(t, c.Writer.Written())
	require.Empty(t, recorder.Body.String())
}

func TestGrokMediaModelUnavailableForwarding(t *testing.T) {
	const fixed = OpenAIModelUnavailableClientMessage
	const flat = `{"code":"model_not_found","error":"` + fixed + `"}`
	const nested = `{"error":{"message":"` + fixed + `","param":"model"}}`
	for _, tc := range []struct {
		name          string
		endpoint      string
		status        int
		body          string
		contentType   string
		configured    string
		statusLookup  string
		changeRequest bool
		removeRequest bool
		wantText      string
		cooldown      bool
		failover      bool
	}{
		{name: "image xAI flat error", endpoint: "image", status: 400, body: flat, wantText: fixed, cooldown: true},
		{name: "voice nested error", endpoint: "voice", status: 400, body: nested, wantText: fixed, cooldown: true},
		{name: "retryable 503 from the sending credential", endpoint: "voice", status: 503, body: nested, cooldown: true, failover: true},
		{name: "retryable 429 from the sending credential", endpoint: "image", status: 429, body: flat, cooldown: true, failover: true},
		{name: "retryable wide model hint", endpoint: "image", status: 503, body: `{"error":{"code":"model_not_found","message":"other detail"}}`, failover: true},
		{name: "image rejection precedes empty output retry", endpoint: "image", status: 200, body: nested, cooldown: true, failover: true},
		{name: "video status error", endpoint: "content", status: 400, body: nested, wantText: fixed},
		{name: "video credentialed content error", endpoint: "content", status: 400, body: flat, statusLookup: `{"status":"completed"}`, wantText: fixed},
		{name: "video signed CDN lacks credential", endpoint: "content", status: 400, body: flat, statusLookup: `{"status":"done","video":{"url":"https://vidgen.x.ai/signed-token/xai-video-task-1.mp4"}}`, wantText: fixed},
		{name: "video download forwards credentialed JSON error", endpoint: "content", status: 200, body: nested, statusLookup: `{"status":"completed"}`, wantText: fixed},
		{name: "video range rejection forwards JSON", endpoint: "content", status: 416, body: nested, statusLookup: `{"status":"completed"}`, wantText: fixed},
		{name: "video partial download content", endpoint: "content", status: 206, body: nested, statusLookup: `{"status":"completed"}`, wantText: fixed},
		{name: "successful voice status with explicit error", endpoint: "voice", status: 200, body: flat, wantText: fixed, cooldown: true},
		{name: "failed video in successful status response", endpoint: "video", status: 200, body: `{"request_id":"task-1","status":"failed","error":{"message":"` + fixed + `"}}`, wantText: fixed},
		{name: "voice transcript contains message", endpoint: "voice", status: 200, body: `{"text":"` + fixed + `"}`, wantText: fixed},
		{name: "voice transcript with quoted diagnostic", endpoint: "voice", status: 200, body: `{"text":"transcript","error":{"message":"` + fixed + `"}}`, wantText: fixed},
		{name: "voice audio bytes", endpoint: "voice", status: 200, body: nested, contentType: "audio/mpeg", wantText: fixed},
		{name: "generated image caption", endpoint: "image", status: 200, body: `{"data":[{"url":"https://example.test/image.png","revised_prompt":"` + fixed + `"}]}`, wantText: fixed},
		{name: "configured message originates locally", endpoint: "image", status: 400, body: `{"code":"model_not_found","error":"upstream detail"}`, configured: fixed, wantText: fixed},
		{name: "upstream fixed message replaced locally", endpoint: "image", status: 400, body: flat, configured: "custom text", wantText: "custom text", cooldown: true},
		{name: "different final authentication", endpoint: "voice", status: 400, body: nested, changeRequest: true, wantText: fixed},
		{name: "unverified final request", endpoint: "image", status: 400, body: flat, removeRequest: true, wantText: fixed},
		{name: "duplicate error fields", endpoint: "image", status: 400, body: `{"error":"` + fixed + `","error":"other error"}`, wantText: fixed},
		{name: "incomplete bounded body", endpoint: "voice", status: 400, body: nested + strings.Repeat(" ", int(openAIUpstreamErrorBodyReadLimit)), wantText: fixed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			account := grokMediaContentTestAccount()
			account.Status, account.Schedulable = StatusActive, true
			repo := newOpenAIModelUnavailableAccountRepo(account)
			repo.AccountRepository = &grokQuotaAccountRepo{}
			c, written := grokMediaContentTestContext(http.MethodPost, "/v1/test", nil)
			if tc.configured != "" {
				rules := &ErrorPassthroughService{}
				rules.setLocalCache([]*model.ErrorPassthroughRule{newNonFailoverPassthroughRule(tc.status, "model_not_found", tc.status, tc.configured)})
				BindErrorPassthroughService(c, rules)
			}
			upstream := &openAIRecoveryUpstream{do: func(req *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
				resp := newOpenAIRejectedFieldTestResponse(tc.status, tc.body)
				if ct := tc.contentType; ct != "" {
					resp.Header.Set("Content-Type", ct)
				}
				if tc.statusLookup != "" && req.URL.Path == "/v1/videos/task-1" {
					resp = grokMediaContentStatusResponse(tc.statusLookup)
				}
				resp.Request = req
				if tc.changeRequest {
					resp.Request = req.Clone(req.Context())
					resp.Request.Header.Set("Authorization", "Bearer a-different-key")
				} else if tc.removeRequest {
					resp.Request = nil
				}
				return resp, nil
			}}
			svc := &OpenAIGatewayService{cfg: &config.Config{}, accountRepo: repo, httpUpstream: upstream}
			var err error
			switch tc.endpoint {
			case "image":
				_, err = svc.ForwardGrokMedia(t.Context(), c, account, GrokMediaEndpointImagesGenerations, "", []byte(`{"model":"grok-imagine-image","prompt":"a tree"}`), "application/json")
			case "content":
				_, err = svc.ForwardGrokMedia(t.Context(), c, account, GrokMediaEndpointVideoContent, "task-1", nil, "")
			case "video":
				_, err = svc.ForwardGrokMedia(t.Context(), c, account, GrokMediaEndpointVideoStatus, "task-1", nil, "")
			case "voice":
				_, err = svc.ForwardGrokVoice(t.Context(), c, account, "stt", []byte("synthetic clip"), "audio/mpeg")
			}
			if tc.failover {
				var failure *UpstreamFailoverError
				require.ErrorAs(t, err, &failure)
				require.Equal(t, tc.body, string(failure.ResponseBody))
				require.False(t, c.Writer.Written())
			} else {
				if tc.status >= 400 && tc.status != http.StatusRequestedRangeNotSatisfiable {
					require.Error(t, err)
				} else {
					require.NoError(t, err)
				}
				require.Equal(t, tc.status, written.Code)
				require.Contains(t, written.Body.String(), tc.wantText)
			}
			require.True(t, repo.accounts[0].IsSchedulable())
			if tc.cooldown {
				require.Len(t, repo.attempts, 1)
				require.Equal(t, account.ID, repo.attempts[0].ID)
				model := "grok-imagine-image"
				if tc.endpoint == "voice" {
					model = "stt"
				}
				repo.requireModelCooldown(t, model)
			} else {
				require.Empty(t, repo.attempts)
			}
		})
	}
}

func TestGrokRealtimeModelUnavailableRawEvents(t *testing.T) {
	const fixed = OpenAIModelUnavailableClientMessage
	for _, tc := range []struct {
		name     string
		frames   []string
		token    string
		cooldown bool
	}{
		{"fixed error delivered twice", []string{`{"type":"error","error":{"message":"` + fixed + `"}}`, `{"type":"response.failed","response":{"status":"failed","error":{"message":"` + fixed + `"}}}`}, "upstream-key", true},
		{"xAI flat error event", []string{`{"type":"error","error":"` + fixed + `","code":"model_not_found"}`}, "upstream-key", true},
		{"transcript and transparent native diagnostic", []string{`{"type":"response.audio_transcript.delta","delta":"` + fixed + `"}`, `{"type":"error","error":{"code":"model_not_found","message":"other upstream detail"}}`}, "upstream-key", false},
		{"different handshake credential", []string{`{"type":"error","error":{"message":"` + fixed + `"}}`}, "another-key", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			account := grokMediaContentTestAccount()
			account.Status, account.Schedulable = StatusActive, true
			repo := newOpenAIModelUnavailableAccountRepo(account)
			upstream := newStagedPassthroughConn()
			svc := &OpenAIGatewayService{cfg: &config.Config{}, accountRepo: repo, openaiWSPassthroughDialer: &openAIWSSingleConnDialer{conn: upstream}}
			done := make(chan error, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				client, err := coderws.Accept(w, r, nil)
				if err == nil {
					defer client.CloseNow()
					_, err = svc.ProxyGrokRealtime(ctx, nil, client, account, tc.token, "grok-voice-latest")
				}
				done <- err
			}))
			defer server.Close()
			client, _, err := coderws.Dial(ctx, "ws"+strings.TrimPrefix(server.URL, "http"), nil)
			require.NoError(t, err)
			defer client.CloseNow()
			for _, frame := range tc.frames {
				upstream.Send(frame)
				_, payload, err := client.Read(ctx)
				require.NoError(t, err)
				require.Equal(t, frame, string(payload))
			}
			upstream.Fail(io.EOF)
			select {
			case err := <-done:
				require.ErrorIs(t, err, io.EOF)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			require.True(t, repo.accounts[0].IsSchedulable())
			if tc.cooldown {
				repo.requireModelCooldown(t, "grok-voice-latest")
			} else {
				require.Empty(t, repo.attempts)
			}
		})
	}
}

func TestGrokRealtimeModelUnavailableHandshake(t *testing.T) {
	const raw = `{"error":"` + OpenAIModelUnavailableClientMessage + `","code":"model_not_found"}`
	for _, tc := range []struct {
		name         string
		body         string
		changedHop   bool
		refresh      bool
		changedRoute bool
		cooldown     bool
	}{
		{name: "verified provider handshake error", body: raw, cooldown: true},
		{name: "different final handshake", body: raw, changedHop: true},
		{name: "transport diagnostic", body: `{"error":"other error","code":"model_not_found"}`},
		{name: "new persisted Grok bearer used to dial", body: raw, refresh: true, cooldown: true},
		{name: "new bearer belongs to a changed model mapping", body: raw, refresh: true, changedRoute: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			account := grokMediaContentTestAccount()
			account.Status, account.Schedulable = StatusActive, true
			token := account.GetCredential("api_key")
			if tc.refresh {
				account.Type = AccountTypeOAuth
				account.Credentials["access_token"] = "old-token"
				token = "renewed-token"
			}
			repo := newOpenAIModelUnavailableAccountRepo(account)
			if tc.refresh {
				repo.accounts[0].Credentials["access_token"] = token
			}
			if tc.changedRoute {
				repo.accounts[0].Credentials["model_mapping"] = map[string]any{"requested": "replacement"}
			}
			dialer := &grokRealtimeTestDialer{status: http.StatusNotFound, err: &openAIWSHandshakeError{
				Body: []byte(tc.body), Err: errors.New("handshake failed"), authAttemptChanged: tc.changedHop,
			}}
			svc := &OpenAIGatewayService{cfg: &config.Config{}, accountRepo: repo, openaiWSPassthroughDialer: dialer}
			upstream, err := svc.OpenGrokRealtime(t.Context(), account, token, "grok-voice-latest")
			require.Nil(t, upstream)
			var rejected *GrokRealtimeDialError
			require.ErrorAs(t, err, &rejected)
			require.Equal(t, http.StatusNotFound, rejected.StatusCode)
			require.True(t, repo.accounts[0].IsSchedulable())
			if tc.cooldown {
				repo.requireModelCooldown(t, "grok-voice-latest")
			} else {
				require.Empty(t, repo.attempts)
			}
		})
	}
}
