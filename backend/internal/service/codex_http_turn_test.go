//go:build unit

package service

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/codextransport"
	"github.com/Wei-Shaw/sub2api/internal/pkg/codexwire"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func testTurnHeaders(h http.Header, session, thread, turn string) {
	h.Set("Session-Id", session)
	h.Set("Thread-Id", thread)
	h.Set(openAIWSTurnMetadataHeader, fmt.Sprintf(`{"request_kind":"turn","session_id":%q,"thread_id":%q,"turn_id":%q}`, session, thread, turn))
}

func TestCodexTurnKeyIsolation(t *testing.T) {
	for _, k := range []string{"CODEX_CA_CERTIFICATE", "SSL_CERT_FILE", "SSL_CERT_DIR"} {
		t.Setenv(k, "")
	}
	type fixture struct {
		c        *gin.Context
		key      *APIKey
		upstream *http.Request
		owner    *Account
		proxy    string
	}
	build := func(change func(*fixture)) string {
		svc := &OpenAIGatewayService{}
		group := int64(2)
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest("POST", "/v1/responses", nil)
		testTurnHeaders(c.Request.Header, "session", "thread", "turn")
		key := &APIKey{ID: 3, UserID: 1, User: &User{ID: 1}, GroupID: &group}
		c.Set("api_key", key)
		a := &Account{ID: 4, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Credentials: map[string]any{"access_token": "synthetic", "chatgpt_account_id": "workspace"}}
		u := httptest.NewRequest("POST", "https://chatgpt.com/backend-api/codex/responses", nil)
		testTurnHeaders(u.Header, "us", "ut", "ux")
		u.Header.Set("Originator", "codex_exec")
		u.Header.Set("Authorization", "Bearer synthetic")
		u.Header.Set("Version", codextransport.Version)
		u.Header.Set("User-Agent", "codex_exec/"+codextransport.Version)
		u.Header.Set("Chatgpt-Account-Id", "workspace")
		u.Header.Set("Accept", "text/event-stream")
		f := &fixture{c, key, u, a, ""}
		if change != nil {
			change(f)
		}
		r := svc.admitCodexHTTPTurn(c, u, a, "gpt-5")
		r = withCodexHTTPTransport(r.WithContext(WithCodexBusinessHTTP(r.Context(), true)), a)
		profile := codexwire.NativeHTTPProfile()
		sent := withCodexTurnTransport(r, a, f.proxy, profile)
		if change == nil {
			require.True(t, CodexTurnHTTPProtected(sent))
			for _, token := range []string{"Bearer synthetic", "Bearer after-refresh"} {
				retry := cloneOpenAIAuthRetry(r)
				retry.Header.Set("Authorization", token)
				retry = withCodexTurnTransport(retry, a, f.proxy, profile)
				require.True(t, CodexTurnHTTPProtected(retry))
				require.Empty(t, CodexTurnHTTPKey(retry))
			}
			require.Equal(t, "Bearer synthetic", r.Header.Get("Authorization"))
			require.False(t, CodexTurnHTTPProtected(r))
		}
		return CodexTurnHTTPKey(sent)
	}
	base := build(nil)
	require.Regexp(t, "^[0-9a-f]{64}$", base)
	require.Equal(t, base, build(func(f *fixture) {
		f.upstream.Header.Set("X-Codex-Turn-State", "opaque")
		f.upstream.Header.Set("X-Client-Request-Id", "another")
	}))
	for name, change := range map[string]func(*fixture){
		"user":                func(f *fixture) { f.key.UserID++; f.key.User.ID++ },
		"api key":             func(f *fixture) { f.key.ID++ },
		"group":               func(f *fixture) { *f.key.GroupID++ },
		"account":             func(f *fixture) { f.owner.ID++ },
		"credential revision": func(f *fixture) { f.owner.Credentials["_token_version"] = int64(9) },
		"bearer": func(f *fixture) {
			f.owner.Credentials["access_token"] = "rotated"
			f.upstream.Header.Set("Authorization", "Bearer rotated")
		},
		"proxy":     func(f *fixture) { f.proxy = "http://127.0.0.1:18318" },
		"session":   func(f *fixture) { testTurnHeaders(f.c.Request.Header, "s2", "thread", "turn") },
		"thread":    func(f *fixture) { testTurnHeaders(f.c.Request.Header, "session", "t2", "turn") },
		"turn":      func(f *fixture) { testTurnHeaders(f.c.Request.Header, "session", "thread", "turn2") },
		"projected": func(f *fixture) { testTurnHeaders(f.upstream.Header, "us", "ut", "other") },
		"device":    func(f *fixture) { f.upstream.Header.Set("User-Agent", "other") },
	} {
		t.Run(name, func(t *testing.T) { got := build(change); require.NotEmpty(t, got); require.NotEqual(t, base, got) })
	}
	for name, change := range map[string]func(*fixture){
		"unknown user":        func(f *fixture) { f.key.User = nil },
		"mismatched user":     func(f *fixture) { f.key.User.ID++ },
		"missing group":       func(f *fixture) { f.key.GroupID = nil },
		"API Key account":     func(f *fixture) { f.owner.Type = AccountTypeAPIKey },
		"delegated":           func(f *fixture) { f.owner.AuthConnectionID = "provider" },
		"changed target":      func(f *fixture) { f.upstream.URL.Host = "other.invalid" },
		"compact":             func(f *fixture) { f.upstream.URL.Path += "/compact" },
		"messages":            func(f *fixture) { f.c.Request.URL.Path = "/v1/messages" },
		"missing turn":        func(f *fixture) { f.c.Request.Header.Del(openAIWSTurnMetadataHeader) },
		"ambiguous identity":  func(f *fixture) { f.c.Request.Header.Add("Session-Id", "another") },
		"conflicting session": func(f *fixture) { f.c.Request.Header.Set("Session-Id", "another") },
		"unknown bearer":      func(f *fixture) { f.upstream.Header.Set("Authorization", "Bearer stale") },
		"workspace":           func(f *fixture) { f.upstream.Header.Set("Chatgpt-Account-Id", "other") },
		"old protocol":        func(f *fixture) { f.upstream.Header.Set("Version", "0.177.3") },
		"close":               func(f *fixture) { f.upstream.Close = true },
		"canceled": func(f *fixture) {
			ctx, cancel := context.WithCancel(f.c.Request.Context())
			cancel()
			f.c.Request = f.c.Request.WithContext(ctx)
		},
	} {
		t.Run(name, func(t *testing.T) { require.Empty(t, build(change)) })
	}
	for _, name := range []string{"CODEX_CA_CERTIFICATE", "SSL_CERT_FILE", "SSL_CERT_DIR"} {
		t.Run(name, func(t *testing.T) { t.Setenv(name, "/synthetic/trust"); require.Empty(t, build(nil)) })
	}
}

func TestCodexTurnCompletionRequiresDeliveredEvent(t *testing.T) {
	const event = `{"type":"response.completed","response":{"id":"resp_tool","status":"completed","output":[{"type":"function_call"}]}}`
	for _, pass := range []bool{true, false} {
		for _, rust := range []bool{true, false} {
			t.Run(fmt.Sprintf("pass=%t/rust=%t", pass, rust), func(t *testing.T) {
				svc := &OpenAIGatewayService{cfg: &config.Config{}, toolCorrector: NewCodexToolCorrector()}
				a := &Account{ID: 1, Platform: PlatformOpenAI, Type: AccountTypeOAuth}
				rec := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(rec)
				c.Request = httptest.NewRequest("POST", "/v1/responses", nil)
				up := httptest.NewRequest("POST", "https://chatgpt.com/backend-api/codex/responses", nil)
				if rust {
					up = codextransport.MarkResponse(up)
				}
				body := "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_tool\"}}\n\nevent: response.completed\ndata: " + event + "\n\n"
				resp := &http.Response{StatusCode: 200, Request: up, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(body))}
				n := 0
				MarkCodexTurnResponse(resp, func(int64) { n++ })
				before := SnapshotCodexConfirmed()
				var err error
				if pass {
					_, err = svc.handleStreamingResponsePassthrough(c.Request.Context(), resp, c, a, time.Now(), "gpt-5", "gpt-5")
				} else {
					_, err = svc.handleStreamingResponse(c.Request.Context(), resp, c, a, time.Now(), "gpt-5", "gpt-5")
				}
				require.NoError(t, err)
				require.NoError(t, resp.Body.Close())
				require.Contains(t, rec.Body.String(), "response.completed")
				require.Equal(t, 1, n)
				require.Equal(t, before, SnapshotCodexConfirmed())
				require.Equal(t, rust, codextransport.IsResponse(resp))
				require.True(t, codexHTTPNoReplay(resp))
				for _, bad := range []string{"{}", event[:len(event)-1], strings.Replace(event, "completed", "failed", 1), strings.Replace(event, `"status":`, `"error":{},"status":`, 1), strings.Replace(event, `"status":`, `"status":"failed","status":`, 1)} {
					require.Nil(t, completedCodexTurn(resp, []byte(bad), "resp_tool"))
				}
				require.Nil(t, completedCodexTurn(resp, []byte(event), "resp_other"))
				for _, state := range []struct{ dispatch, delivered, suppressed bool }{{false, true, false}, {true, false, false}, {true, true, true}} {
					var proof codexSSEConfirmation
					proof.observe(resp, []byte(event), "response.completed", "resp_tool", state.suppressed)
					proof.dispatched = state.dispatch
					proof.turnEnd = int64(len(body))
					proof.finish(c, state.delivered)
				}
				require.Equal(t, 1, n)
			})
		}
	}
}

func TestCodexTurnIncomplete401CannotRefreshOrReplay(t *testing.T) {
	for _, complete := range []bool{false, true} {
		request := httptest.NewRequest("POST", "https://chatgpt.com/backend-api/codex/responses", nil)
		const rejection = `{"error":{"message":"token expired","type":"invalid_request_error","code":"token_expired"}}`
		var body io.ReadCloser = io.NopCloser(strings.NewReader(rejection))
		if !complete {
			body = &rustCodexRejectionReader{Closer: body, body: bytes.NewReader([]byte(rejection)), cause: io.ErrUnexpectedEOF}
		}
		resp := &http.Response{StatusCode: 401, Request: request, Body: body}
		MarkCodexTurnResponse(resp, nil)
		require.Equal(t, complete, isOpenAIHTTPAuthRejectionForRequest(request, resp))
		require.False(t, codextransport.IsResponse(resp))
		data, err := (&OpenAIGatewayService{}).readUpstreamErrorBodyForRetry(resp)
		require.JSONEq(t, rejection, string(data))
		require.Equal(t, !complete, codextransport.IsTransportError(err))
		require.NoError(t, resp.Body.Close())
	}
}

func TestCodexTurnBareErrorWaitsForAuthoritativeUsage(t *testing.T) {
	const bare = `{"type":"error","error":{"type":"server_error","message":"temporary, please try again"}}`
	require.True(t, openAIStreamErrorEventShouldFailover([]byte(bare), "temporary, please try again"))
	for _, pass := range []bool{true, false} {
		for _, finished := range []bool{true, false} {
			t.Run(fmt.Sprintf("pass=%t/finished=%t", pass, finished), func(t *testing.T) {
				svc := &OpenAIGatewayService{cfg: &config.Config{}, toolCorrector: NewCodexToolCorrector()}
				a := &Account{ID: 1, Platform: PlatformOpenAI, Type: AccountTypeOAuth}
				rec := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(rec)
				c.Request = httptest.NewRequest("POST", "/v1/responses", nil)
				up := httptest.NewRequest("POST", "https://chatgpt.com/backend-api/codex/responses", nil)
				body := "event: error\ndata: " + bare + "\n\n"
				if finished {
					body += "event: response.completed\ndata: " + confirmedEvent + "\n\n"
				}
				resp := &http.Response{StatusCode: 200, Request: up, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(body))}
				MarkCodexTurnResponse(resp, func(int64) { t.Error("error-bearing connection returned to pool") })
				var usage *OpenAIUsage
				var err error
				ctx := c.Request.Context()
				if pass {
					var result *openaiStreamingResultPassthrough
					result, err = svc.handleStreamingResponsePassthrough(ctx, resp, c, a, time.Now(), "gpt-5", "gpt-5")
					if result != nil {
						usage = result.usage
					}
				} else {
					var result *openaiStreamingResult
					result, err = svc.handleStreamingResponse(ctx, resp, c, a, time.Now(), "gpt-5", "gpt-5")
					if result != nil {
						usage = result.usage
					}
				}
				require.NoError(t, resp.Body.Close())
				if finished {
					require.NoError(t, err)
					require.NotNil(t, usage)
					require.Equal(t, 2, usage.OutputTokens)
					require.Contains(t, rec.Body.String(), "response.completed")
				} else {
					var failover *UpstreamFailoverError
					require.Error(t, err)
					require.NotErrorAs(t, err, &failover)
				}
			})
		}
	}
}

type codexTurnGuardBody struct {
	io.Reader
	close func()
}

func (b codexTurnGuardBody) Close() error { b.close(); return nil }

func TestCodexTurnHeaderGuardLeaseAndCancellation(t *testing.T) {
	for _, turn := range []bool{true, false} {
		ctx, g := newOpenAIFirstOutputHeaderGuard(context.Background(), func() {}, time.Now().Add(time.Minute))
		require.False(t, g.stopHeaderWait())
		n := 0
		inner := codexTurnGuardBody{Reader: strings.NewReader(""), close: func() {
			n++
			require.Equal(t, turn, ctx.Err() == nil)
		}}
		outer := &openAIRequestContextReadCloser{ReadCloser: inner, cleanup: g.close, turn: turn}
		require.NoError(t, outer.Close())
		require.NoError(t, outer.Close())
		require.ErrorIs(t, ctx.Err(), context.Canceled)
		require.Equal(t, 1, n)
	}
	// A detached billing context stays live. Client cancellation still vetoes reuse.
	client, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequest("POST", "/v1/responses", nil)
	req = req.WithContext(context.WithValue(req.Context(), codexTurnAdmissionKey{}, codexTurnAdmission{clientDone: client.Done()}))
	require.True(t, CodexTurnClientActive(req))
	cancel()
	require.NoError(t, req.Context().Err())
	require.False(t, CodexTurnClientActive(req))
}

func TestCodexTurnPhysicalTerminalBoundary(t *testing.T) {
	const terminal = "event: response.completed\ndata: " + confirmedEvent + "\n\n"
	for _, path := range []string{"pass", "sync", "async"} {
		for _, tc := range []struct {
			name, body string
			ok         bool
		}{
			{"lf", terminal, true},
			{"crlf", strings.ReplaceAll(terminal, "\n", "\r\n"), true},
			{"duplicate", terminal + terminal, false},
			{"trailing_error", terminal + "event: error\ndata: {\"type\":\"error\"}\n\n", false},
			{"trailing_partial", terminal + "d", false},
			{"repaired", "data: " + confirmedEvent + confirmedEvent + "\n\n", false},
		} {
			t.Run(path+"/"+tc.name, func(t *testing.T) {
				svc := &OpenAIGatewayService{cfg: &config.Config{}, toolCorrector: NewCodexToolCorrector()}
				if path == "async" {
					svc.cfg.Gateway.StreamDataIntervalTimeout = 60
				}
				a := &Account{ID: 1, Platform: PlatformOpenAI, Type: AccountTypeOAuth}
				rec := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(rec)
				c.Request = httptest.NewRequest("POST", "/v1/responses", nil)
				up := httptest.NewRequest("POST", "https://chatgpt.com/backend-api/codex/responses", nil)
				resp := &http.Response{StatusCode: 200, Request: up, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(tc.body))}
				var offsets []int64
				MarkCodexTurnResponse(resp, func(end int64) { offsets = append(offsets, end) })
				var err error
				if path == "pass" {
					_, err = svc.handleStreamingResponsePassthrough(c.Request.Context(), resp, c, a, time.Now(), "gpt-5", "gpt-5")
				} else {
					_, err = svc.handleStreamingResponse(c.Request.Context(), resp, c, a, time.Now(), "gpt-5", "gpt-5")
				}
				require.NoError(t, err)
				require.NoError(t, resp.Body.Close())
				require.Contains(t, rec.Body.String(), "response.completed")
				if tc.ok {
					require.Equal(t, []int64{int64(len(tc.body))}, offsets)
				} else {
					require.Empty(t, offsets)
				}
			})
		}
	}
}

func TestCodexTurnErrorEvidenceAndUsage(t *testing.T) {
	a := &Account{ID: 1, Platform: PlatformOpenAI, Type: AccountTypeOAuth}
	for _, tc := range []struct {
		name, body string
		block      bool
		billed     int
	}{
		{"plain", "credential expired", false, 0},
		{"explicit", `{"error":{"message":"token expired","code":"token_expired"}}`, false, 0},
		{"message", `{"error":{"message":"usage: 3. data: retry later","code":"usage_limit_reached"}}`, false, 0},
		{"root", `{"error":{"code":"token_expired"},"usage":{"input_tokens":5}}`, true, 5},
		{"response", `{"response":{"error":{"message":"slow down"},"usage":{"input_tokens":6}}}`, true, 6},
		{"output", `{"response":{"output":[{"type":"function_call"}]}}`, true, 0},
		{"tool", `{"tool_usage":{"web_search":{"calls":1}}}`, true, 0},
		{"zero", `{"usage":{"input_tokens":0,"output_tokens":0}}`, true, 0},
		{"total", `{"usage":{"total_tokens":100}}`, true, 0},
		{"data", `{"data":{"usage":{"input_tokens":100}}}`, true, 0},
		{"echo", `{"error":{"usage":{"input_tokens":100}}}`, false, 0},
		{"nested_echo", `{"error":{"code":"token_expired"},"response":{"usage":{"input_tokens":100}}}`, true, 0},
		{"duplicate", `{"usage":{"input_tokens":6},"usage":{"input_tokens":9}}`, true, 0},
		{"string", `{"usage":{"input_tokens":"8"}}`, true, 0},
		{"truncated", `{"usage":{"input_tokens":8}`, true, 0},
		{"stream", "data: " + confirmedEvent + "\n\n", true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := []byte(tc.body)
			req := httptest.NewRequest("POST", "https://chatgpt.com/backend-api/codex/responses", nil)
			resp := &http.Response{StatusCode: 401, Request: req, Body: io.NopCloser(bytes.NewReader(body))}
			require.False(t, codexTurnRejectionBlocksReplay(resp, body))
			MarkCodexTurnResponse(resp, nil)
			require.Equal(t, tc.block, codexTurnRejectionBlocksReplay(resp, body))
			require.Equal(t, !tc.block, isOpenAIHTTPAuthRejectionForRequest(req, resp))
			again, err := io.ReadAll(resp.Body)
			require.NoError(t, err)
			require.Equal(t, body, again)
			require.NoError(t, resp.Body.Close())
			usage := codexTurnRejectionUsage(a, body)
			if tc.billed == 0 {
				require.Nil(t, usage)
			} else {
				require.NotNil(t, usage)
				require.Equal(t, tc.billed, usage.InputTokens)
			}
		})
	}
}
