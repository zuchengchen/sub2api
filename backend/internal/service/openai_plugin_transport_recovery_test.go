//go:build unit

package service

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/gin-gonic/gin"
	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

type openAIRecoveryUpstream struct {
	HTTPUpstream
	do func(*http.Request, string, int64, int) (*http.Response, error)
}

func (u *openAIRecoveryUpstream) Do(request *http.Request, proxy string, id int64, concurrency int) (*http.Response, error) {
	return u.do(request, proxy, id, concurrency)
}

func (u *openAIRecoveryUpstream) DoWithTLS(request *http.Request, proxy string, id int64, concurrency int, _ *tlsfingerprint.Profile) (*http.Response, error) {
	return u.do(request, proxy, id, concurrency)
}

type openAIRecoveryBody struct {
	io.Reader
	closed bool
}

func TestModelUnavailableTracksOnlyVerifiedHTTPAttempt(t *testing.T) {
	for _, tc := range []struct {
		name     string
		mutation func(*http.Request, *Account)
		applies  bool
	}{
		{"same credential and route", nil, true},
		{"transport replaced bearer", func(r *http.Request, _ *Account) { r.Header.Set("Authorization", "Bearer other") }, false},
		{"transport changed endpoint", func(r *http.Request, _ *Account) { r.URL.Path += "/redirect" }, false},
		{"credential rotated", func(_ *http.Request, a *Account) { a.Credentials["refresh_token"] = "replacement" }, false},
		{"passthrough changed", func(_ *http.Request, a *Account) { a.Extra["openai_passthrough"] = false }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			selected := newOpenAIOAuthNamespaceTestAccount()
			selected.Extra["openai_passthrough"] = true
			repo := newOpenAIModelUnavailableAccountRepo(selected)
			svc := &OpenAIGatewayService{accountRepo: repo, httpUpstream: &openAIRecoveryUpstream{do: func(r *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
				if tc.mutation != nil {
					tc.mutation(r, &repo.accounts[0])
				}
				return &http.Response{StatusCode: http.StatusBadRequest, Request: r, Body: http.NoBody}, nil
			}}}
			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, chatgptCodexURL, nil)
			require.NoError(t, err)
			req.Header.Set("Authorization", "Bearer "+selected.GetCredential("access_token"))
			resp, err := svc.doOpenAIInferenceUpstream(req, "", selected, "gpt-5.2")
			require.NoError(t, err)
			for i := 0; i < 2; i++ {
				require.Equal(t, tc.applies, svc.cooldownOpenAIHTTPModelUnavailable(resp))
			}
			require.LessOrEqual(t, len(repo.attempts), 1)
			require.True(t, repo.accounts[0].IsSchedulable())
			require.Equal(t, !tc.applies, repo.accounts[0].IsSchedulableForModel("gpt-5.2"))
		})
	}
}

func TestModelUnavailableOnCompatibleHTTPProtocols(t *testing.T) {
	fixed := `{"error":{"type":"invalid_request_error","code":"model_not_found","param":"model","message":"` + OpenAIModelUnavailableClientMessage + `"}}`
	for _, tc := range []struct {
		name, path, upstreamBody string
		grok, cooldown           bool
	}{
		{"Anthropic Messages normalized", "/v1/messages", oauthReliabilityModelUnavailableStructured, false, true},
		{"Anthropic Chat forwarded", "/v1/chat/completions", fixed, false, true},
		{"Anthropic Chat provider message preserved", "/v1/chat/completions", oauthReliabilityModelUnavailableStructured, false, false},
		{"Anthropic Responses forwarded", "/v1/responses", fixed, false, true},
		{"Anthropic Responses provider message preserved", "/v1/responses", oauthReliabilityModelUnavailableStructured, false, false},
		{"Grok Responses normalized", "/v1/responses", oauthReliabilityModelUnavailableStructured, true, true},
		{"Grok Chat bridge normalized", "/v1/chat/completions", oauthReliabilityModelUnavailableStructured, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			account := nativeAnthropicTestAccount()
			model := "k3"
			if tc.grok {
				account = healthyGrokOAuthGatewayTestAccount(942, "test-access-token")
				model = "grok"
			}
			account.Status, account.Schedulable = StatusActive, true
			repo := newOpenAIModelUnavailableAccountRepo(account)
			svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), accountRepo: repo, grokTokenProvider: NewGrokTokenProvider(repo, nil)}
			attempts := 0
			svc.httpUpstream = &openAIRecoveryUpstream{do: func(req *http.Request, _ string, id int64, _ int) (*http.Response, error) {
				require.Equal(t, account.ID, id)
				if tc.grok {
					require.Equal(t, "Bearer "+account.GetGrokAccessToken(), req.Header.Get("Authorization"))
				} else {
					require.Equal(t, account.GetCredential("api_key"), getHeaderRaw(req.Header, "x-api-key"))
				}
				attempts++
				return &http.Response{StatusCode: http.StatusBadRequest, Request: req, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(tc.upstreamBody))}, nil
			}}
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodPost, tc.path, nil)
			body := []byte(`{"model":"` + model + `","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`)
			var err error
			switch tc.path {
			case "/v1/messages":
				_, err = svc.ForwardAsAnthropic(t.Context(), c, account, body, "", "")
			case "/v1/chat/completions":
				_, err = svc.ForwardAsChatCompletions(t.Context(), c, account, body, "", "")
			case "/v1/responses":
				_, err = svc.Forward(t.Context(), c, account, []byte(`{"model":"`+model+`","input":"hi","stream":false}`))
			}
			require.Error(t, err)
			require.Equal(t, 1, attempts, err)
			require.Equal(t, tc.cooldown, gjson.GetBytes(rec.Body.Bytes(), "error.message").String() == OpenAIModelUnavailableClientMessage, rec.Body.String())
			require.True(t, repo.accounts[0].IsSchedulable())
			require.Equal(t, !tc.cooldown, repo.accounts[0].IsSchedulableForModel(model))
		})
	}
}

func TestModelUnavailableWithRefreshedBearerAndSelectedRoute(t *testing.T) {
	for _, change := range []string{"bearer only", "passthrough", "model mapping", "base URL"} {
		t.Run(change, func(t *testing.T) {
			account := newOpenAIOAuthNamespaceTestAccount()
			repo := newOpenAIModelUnavailableAccountRepo(account)
			current := &repo.accounts[0]
			current.Credentials["access_token"] = "new-bearer"
			switch change {
			case "passthrough":
				current.Extra["openai_passthrough"] = true
			case "model mapping":
				current.Credentials["model_mapping"] = map[string]any{"alias": "gpt-5.2"}
			case "base URL":
				current.Credentials["base_url"] = "https://changed.example.test"
			}
			svc := &OpenAIGatewayService{accountRepo: repo, httpUpstream: &openAIRecoveryUpstream{do: func(r *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusBadRequest, Request: r, Body: http.NoBody}, nil
			}}}
			req := httptest.NewRequest(http.MethodPost, chatgptCodexURL, nil)
			req.Header.Set("Authorization", "Bearer new-bearer")
			resp, err := svc.doOpenAIInferenceUpstream(req, "", account, "gpt-test")
			require.NoError(t, err)
			require.Equal(t, change == "bearer only", svc.cooldownOpenAIHTTPModelUnavailable(resp))
			require.True(t, current.IsSchedulable())
			require.Equal(t, change != "bearer only", current.IsSchedulableForModel("gpt-test"))
		})
	}
}

func TestModelUnavailableRequiresCompleteProviderError(t *testing.T) {
	exact := OpenAIModelUnavailableClientMessage
	for _, tc := range []struct {
		name, body string
		want       bool
	}{
		{"plain text", exact, true},
		{"no code", `{"error":{"message":"` + exact + `"}}`, true},
		{"provider code", `{"error":{"code":"provider_422","message":"` + exact + `"}}`, true},
		{"conflicting detail", `{"error":{"message":"` + exact + `"},"detail":"another error"}`, false},
		{"conflicting status", `{"detail":"` + exact + `","status":403,"status_code":429}`, false},
		{"argument error", `{"error":{"message":"` + exact + `","param":"prompt"}}`, false},
		{"duplicate message", `{"error":{"message":"` + exact + `","message":"other"}}`, false},
		{"output", `{"type":"response.output_text.delta","delta":"` + exact + `"}`, false},
		{"successful response", `{"response":{"status":"completed"},"error":{"message":"` + exact + `"}}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, openAIErrorHasFixedModelMessage(http.StatusUnprocessableEntity, []byte(tc.body)))
		})
	}
	for _, read := range []string{"stream pipeline", "HTTP error"} {
		t.Run(read, func(t *testing.T) {
			account := newOpenAIOAuthNamespaceTestAccount()
			repo := newOpenAIModelUnavailableAccountRepo(account)
			svc := &OpenAIGatewayService{accountRepo: repo}
			req := httptest.NewRequest(http.MethodPost, chatgptCodexURL, nil)
			req.Header.Set("Authorization", "Bearer "+account.GetCredential("access_token"))
			resp := &http.Response{Request: req, StatusCode: http.StatusBadRequest, Body: io.NopCloser(io.MultiReader(bytes.NewReader(OpenAIModelUnavailableClientErrorBody()), iotest.ErrReader(io.ErrUnexpectedEOF)))}
			markOpenAIUpstreamAttempt(resp, req, account, true, canonicalOpenAIAccountSchedulingModel(account, "gpt-5"))
			if read == "HTTP error" {
				require.NotEmpty(t, svc.readUpstreamErrorBody(resp))
			} else {
				_, _, complete := svc.readOpenAIUpstreamErrorWithCompleteness(resp)
				require.False(t, complete)
			}
			require.False(t, svc.cooldownOpenAIHTTPModelUnavailable(resp))
			require.Empty(t, repo.attempts)
		})
	}
}

func TestModelUnavailableImageHintIsRecordedOnlyOnDelivery(t *testing.T) {
	account := newOpenAIOAuthNamespaceTestAccount()
	repo := newOpenAIModelUnavailableAccountRepo(account)
	svc := &OpenAIGatewayService{accountRepo: repo}
	req := httptest.NewRequest(http.MethodPost, chatgptCodexURL, nil)
	req.Header.Set("Authorization", "Bearer "+account.GetCredential("access_token"))
	req = req.WithContext(WithOpenAIImagesEndpoint(req.Context()))
	resp := &http.Response{Request: req, StatusCode: http.StatusOK}
	markOpenAIUpstreamAttempt(resp, req, account, false, "gpt-image-2")
	payload := []byte(`{"type":"error","error":{"message":"Unknown model: provider-selected"}}`)
	upstreamErr := openAIImagesUpstreamErrorFromSSEPayload(payload)
	require.NotNil(t, upstreamErr)
	c, _ := newOpenAIUpstreamErrorTestContext(t)
	err := svc.handleOpenAIImagesOAuthResponseError(t.Context(), c, account, "gpt-image-2", "", resp, c.Writer.Size(), upstreamErr)
	var failover *UpstreamFailoverError
	require.ErrorAs(t, err, &failover)
	require.True(t, IsOpenAIModelUnavailableFailover(failover))
	require.Empty(t, repo.attempts)
	failover.RecordOpenAIModelUnavailableDelivery()
	failover.RecordOpenAIModelUnavailableDelivery()
	require.Len(t, repo.attempts, 1)
	repo.requireModelCooldown(t, "gpt-image-2")
}

func TestModelUnavailableBufferedCompatRetainsOriginalVerdict(t *testing.T) {
	for _, protocol := range []string{"Chat", "Messages"} {
		for _, param := range []string{"input", "model"} {
			t.Run(protocol+"/"+param, func(t *testing.T) {
				account := newOpenAIOAuthNamespaceTestAccount()
				repo := newOpenAIModelUnavailableAccountRepo(account)
				svc := &OpenAIGatewayService{accountRepo: repo}
				req := httptest.NewRequest(http.MethodPost, chatgptCodexURL, nil)
				req.Header.Set("Authorization", "Bearer "+account.GetCredential("access_token"))
				payload := `{"type":"response.failed","response":{"id":"r","status":"failed","error":{"code":"model_not_found","param":"` + param + `","message":"test provider message"},"padding":"` + strings.Repeat("x", 65*1024) + `"}}`
				resp := &http.Response{Request: req, Header: http.Header{"Content-Type": {"text/event-stream"}}, StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("data: " + payload + "\n\n"))}
				markOpenAIUpstreamAttempt(resp, req, account, true, canonicalOpenAIAccountSchedulingModel(account, "gpt-5"))
				c, recorder := newOpenAIUpstreamErrorTestContext(t)
				forward := svc.handleChatBufferedStreamingResponse
				if protocol == "Messages" {
					forward = svc.handleAnthropicBufferedStreamingResponse
				}
				_, err := forward(resp, c, account, "gpt-5", "gpt-5", "gpt-5", time.Now())
				require.Error(t, err)
				require.Equal(t, OpenAIModelUnavailableClientMessage, gjson.GetBytes(recorder.Body.Bytes(), "error.message").String())
				require.True(t, repo.accounts[0].IsSchedulable())
				require.Equal(t, param == "input", repo.accounts[0].IsSchedulableForModel("gpt-5"))
			})
		}
	}
}

func (b *openAIRecoveryBody) Close() error {
	b.closed = true
	return nil
}

func TestOpenAIInputTokensModelCooldownUsesFinalModelOnce(t *testing.T) {
	for _, native := range []bool{false, true} {
		account := openAIModelNotFoundTempAccount()
		account.Credentials["api_key"] = "synthetic"
		account.Credentials["model_mapping"] = map[string]any{"gpt-5.2": "target", "target": "unrelated"}
		repo := newOpenAIModelUnavailableAccountRepo(account)
		svc := &OpenAIGatewayService{accountRepo: repo, rateLimitService: &RateLimitService{accountRepo: repo}}
		status := http.StatusNotFound
		if native {
			status = http.StatusForbidden
		}
		svc.httpUpstream = &openAIRecoveryUpstream{do: func(req *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
			buf, err := io.ReadAll(req.Body)
			require.NoError(t, err)
			require.Equal(t, "target", gjson.GetBytes(buf, "model").String())
			return &http.Response{StatusCode: status, Request: req, Body: io.NopCloser(strings.NewReader(`{"error":{"code":"model_not_found","param":"model"}}`))}, nil
		}}
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		if native {
			body := []byte(`{"model":"gpt-5.2","input":"hello"}`)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses/input_tokens", bytes.NewReader(body))
			require.Error(t, svc.ForwardResponsesInputTokens(t.Context(), c, account, body))
		} else {
			body := []byte(`{"model":"gpt-5.2","messages":[{"role":"user","content":"hello"}]}`)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages/count_tokens", bytes.NewReader(body))
			_ = svc.ForwardCountTokensAsAnthropic(t.Context(), c, account, body, "")
		}
		require.Equal(t, status, recorder.Code)
		require.Equal(t, []string{"target"}, repo.models)
		require.True(t, repo.accounts[0].IsSchedulable())
		require.False(t, repo.accounts[0].IsSchedulableForModel("gpt-5.2"))
		require.True(t, repo.accounts[0].IsSchedulableForModel("target"))
	}
}

func TestOpenAIInferenceModelRejectionDoesNotRefreshOrDisableOAuth(t *testing.T) {
	for _, payload := range []string{
		`{"error":{"type":"invalid_request_error","code":"model_not_found","param":"model","message":"Model access denied"}}`,
		`{"message":"` + OpenAIModelUnavailableClientMessage + `"}`,
	} {
		testOpenAIInferenceModelRejection(t, payload)
	}
}

func testOpenAIInferenceModelRejection(t *testing.T, payload string) {
	t.Helper()
	account, repo, executor, svc := newOpenAIInferenceUnauthorizedHTTPFixture()
	account.Credentials["plan_type"] = "promax"
	repo.account.Credentials["plan_type"] = "promax"
	calls := 0
	svc.httpUpstream = &openAIRecoveryUpstream{do: func(req *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
		calls++
		return &http.Response{StatusCode: http.StatusUnauthorized, Request: req, Body: io.NopCloser(strings.NewReader(payload))}, nil
	}}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, chatgptCodexURL, strings.NewReader(`{"model":"gpt-test"}`))
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+account.GetCredential("access_token"))
	response, err := svc.doOpenAIInferenceUpstream(req, "", account, "gpt-test")
	require.NoError(t, err)
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	require.NoError(t, err)
	require.Equal(t, payload, string(body))
	require.False(t, svc.recordOpenAIInferenceHTTPUnauthorized(t.Context(), response, body))
	require.Equal(t, 1, calls)
	require.Zero(t, executor.calls.Load())
	require.Empty(t, repo.stateChecks)
	stored, err := repo.GetByID(t.Context(), account.ID)
	require.NoError(t, err)
	require.True(t, stored.IsSchedulable())
}

func TestOpenAIUpstream_401ReloadThenRefreshWithoutMutatingRequest(t *testing.T) {
	for _, compressed := range []bool{false, true} {
		t.Run(map[bool]string{false: "raw", true: "zstd"}[compressed], func(t *testing.T) {
			account, repo, executor, provider := newOpenAIRecoveryFixture()
			firstBody := &openAIRecoveryBody{Reader: strings.NewReader(`{"error":"unauthorized"}`)}
			var calls int
			var requests []*http.Request
			var firstWire []byte
			plain := []byte(`{ "model":"gpt-5.4", "input":"hello 中文" }`)
			upstream := &openAIRecoveryUpstream{do: func(request *http.Request, proxy string, id int64, concurrency int) (*http.Response, error) {
				calls++
				requests = append(requests, request)
				require.Equal(t, account.ID, id)
				require.Equal(t, account.Concurrency, concurrency)
				require.Equal(t, "http://same-proxy", proxy)
				wire, err := io.ReadAll(request.Body)
				require.NoError(t, err)
				_ = request.Body.Close()
				require.Equal(t, int64(len(wire)), request.ContentLength)
				if calls == 1 {
					firstWire = bytes.Clone(wire)
				} else {
					require.True(t, bytes.Equal(firstWire, wire), "401 recovery must replay identical wire bytes")
				}
				body := wire
				if compressed {
					require.Equal(t, "zstd", request.Header.Get("Content-Encoding"))
					decoder, err := zstd.NewReader(nil)
					require.NoError(t, err)
					body, err = decoder.DecodeAll(wire, nil)
					decoder.Close()
					require.NoError(t, err)
				} else {
					require.Empty(t, request.Header.Get("Content-Encoding"))
				}
				require.True(t, bytes.Equal(plain, body), "401 recovery must preserve JSON bytes")
				if calls <= 2 {
					require.Equal(t, "Bearer rejected-access", request.Header.Get("Authorization"))
					return &http.Response{StatusCode: 401, Header: make(http.Header), Body: firstBody}, nil
				}
				require.True(t, firstBody.closed)
				require.Equal(t, "Bearer repaired-access", request.Header.Get("Authorization"))
				return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("data: done\n\n"))}, nil
			}}
			cfg := codexExactFidelityTestConfig(t)
			cfg.Gateway.OpenAIRequestCompressionEnabled = compressed
			svc := &OpenAIGatewayService{cfg: cfg, accountRepo: repo, httpUpstream: upstream, openAITokenProvider: provider}
			request, err := http.NewRequest(http.MethodPost, chatgptCodexURL, bytes.NewReader(plain))
			require.NoError(t, err)
			request.Header.Set("Authorization", "Bearer rejected-access")
			response, err := svc.doOpenAIUpstream(request, "http://same-proxy", account)
			require.NoError(t, err)
			defer response.Body.Close()
			require.Equal(t, 200, response.StatusCode)
			require.Equal(t, 3, calls)
			require.NotSame(t, requests[0], requests[1])
			require.Equal(t, "Bearer rejected-access", request.Header.Get("Authorization"))
			require.Equal(t, int32(1), executor.calls.Load())
		})
	}
}

func TestOpenAIUpstream_ChangedReloadUsesSecondRejectedToken(t *testing.T) {
	for _, refresh := range []bool{false, true} {
		account, repo, executor, provider := newOpenAIRecoveryFixture()
		credentials := shallowCopyMap(repo.account.Credentials)
		credentials["access_token"] = "reloaded-access"
		require.NoError(t, repo.UpdateCredentials(context.Background(), account.ID, credentials))
		executor.refresh = func(_ context.Context, latest *Account) (map[string]any, error) {
			require.Equal(t, "reloaded-access", latest.GetOpenAIAccessToken())
			updated := shallowCopyMap(latest.Credentials)
			updated["access_token"] = "repaired-access"
			return updated, nil
		}
		var sent []string
		upstream := &openAIRecoveryUpstream{do: func(req *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
			sent = append(sent, req.Header.Get("Authorization"))
			status := 200
			if len(sent) == 1 || (refresh && len(sent) == 2) {
				status = 401
			}
			return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("reply"))}, nil
		}}
		svc := &OpenAIGatewayService{accountRepo: repo, httpUpstream: upstream, openAITokenProvider: provider}
		req, err := http.NewRequest(http.MethodPost, chatgptCodexURL, strings.NewReader(`{}`))
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer rejected-access")
		resp, err := svc.doOpenAIUpstream(req, "", account)
		require.NoError(t, err)
		require.Equal(t, 200, resp.StatusCode)
		resp.Body.Close()
		want := []string{"Bearer rejected-access", "Bearer reloaded-access"}
		if refresh {
			want = append(want, "Bearer repaired-access")
			require.Equal(t, int32(1), executor.calls.Load())
		} else {
			require.Zero(t, executor.calls.Load())
		}
		require.Equal(t, want, sent)
	}
}

func TestOpenAIUpstream_GuardedReloadFailureDoesNotReplay(t *testing.T) {
	for _, kind := range []string{"missing_identity", "changed_identity", "read_failure", "canceled"} {
		t.Run(kind, func(t *testing.T) {
			account, repo, executor, provider := newOpenAIRecoveryFixture()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			switch kind {
			case "missing_identity":
				delete(account.Credentials, "chatgpt_account_id")
			case "changed_identity":
				repo.account.Credentials["chatgpt_account_id"] = "another-account"
			case "read_failure":
				repo.readErr = errors.New("synthetic read failure")
			}
			calls := 0
			upstream := &openAIRecoveryUpstream{do: func(*http.Request, string, int64, int) (*http.Response, error) {
				calls++
				if kind == "canceled" {
					cancel()
				}
				return &http.Response{StatusCode: 401, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("original"))}, nil
			}}
			svc := &OpenAIGatewayService{accountRepo: repo, httpUpstream: upstream, openAITokenProvider: provider}
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, chatgptCodexURL, strings.NewReader(`{}`))
			require.NoError(t, err)
			req.Header.Set("Authorization", "Bearer rejected-access")
			resp, err := svc.doOpenAIUpstream(req, "", account)
			require.NoError(t, err)
			require.Equal(t, 401, resp.StatusCode)
			resp.Body.Close()
			require.Equal(t, 1, calls)
			require.Zero(t, executor.calls.Load())
		})
	}
}

func TestOpenAIUpstream_Third401StopsRefreshAndPreservesResponse(t *testing.T) {
	account, repo, executor, provider := newOpenAIRecoveryFixture()
	calls := 0
	upstream := &openAIRecoveryUpstream{do: func(*http.Request, string, int64, int) (*http.Response, error) {
		calls++
		return &http.Response{StatusCode: 401, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"error":"still unauthorized"}`))}, nil
	}}
	svc := &OpenAIGatewayService{accountRepo: repo, httpUpstream: upstream, openAITokenProvider: provider}
	request, err := http.NewRequest(http.MethodPost, "https://chatgpt.com/backend-api/codex/responses", strings.NewReader(`{}`))
	require.NoError(t, err)
	request.Header.Set("Authorization", "Bearer rejected-access")
	response, err := svc.doOpenAIUpstream(request, "", account)
	require.NoError(t, err)
	defer response.Body.Close()
	require.Equal(t, 401, response.StatusCode)
	body, err := io.ReadAll(response.Body)
	require.NoError(t, err)
	require.Contains(t, string(body), "still unauthorized")
	require.Equal(t, 3, calls)
	_, err = provider.RefreshAfterUnauthorized(context.Background(), account, "repaired-access")
	require.Error(t, err)
	require.Equal(t, int32(1), executor.calls.Load())
	require.Equal(t, "rotated-refresh", repo.account.GetOpenAIRefreshToken())
}

func TestOpenAIUpstream_RefreshFailureRetainsReload401(t *testing.T) {
	for _, permanent := range []bool{false, true} {
		t.Run(map[bool]string{false: "transient", true: "permanent"}[permanent], func(t *testing.T) {
			account, repo, executor, provider := newOpenAIRecoveryFixture()
			executor.refresh = func(context.Context, *Account) (map[string]any, error) {
				if permanent {
					return nil, openai.NewRefreshTokenError(401, []byte("secret"))
				}
				return nil, errors.New("network failure secret")
			}
			body := &openAIRecoveryBody{Reader: strings.NewReader("original-401")}
			calls := 0
			upstream := &openAIRecoveryUpstream{do: func(*http.Request, string, int64, int) (*http.Response, error) {
				calls++
				body = &openAIRecoveryBody{Reader: strings.NewReader("reload-401")}
				return &http.Response{StatusCode: 401, Header: make(http.Header), Body: body}, nil
			}}
			svc := &OpenAIGatewayService{accountRepo: repo, httpUpstream: upstream, openAITokenProvider: provider}
			request, err := http.NewRequest(http.MethodPost, "https://chatgpt.com/backend-api/codex/responses", strings.NewReader(`{}`))
			require.NoError(t, err)
			request.Header.Set("Authorization", "Bearer rejected-access")
			response, err := svc.doOpenAIUpstream(request, "", account)
			require.NoError(t, err)
			require.Equal(t, 401, response.StatusCode)
			require.False(t, body.closed)
			defer response.Body.Close()
			require.Equal(t, 2, calls)
			require.Zero(t, repo.setError)
		})
	}
}

func TestOpenAIUpstream_DoesNotReplaySuccessOrNonRewindableBodies(t *testing.T) {
	for _, status := range []int{http.StatusOK, http.StatusUnauthorized} {
		account, repo, executor, provider := newOpenAIRecoveryFixture()
		calls := 0
		body := &openAIRecoveryBody{Reader: strings.NewReader("stream-output")}
		upstream := &openAIRecoveryUpstream{do: func(*http.Request, string, int64, int) (*http.Response, error) {
			calls++
			return &http.Response{StatusCode: status, Header: make(http.Header), Body: body}, nil
		}}
		svc := &OpenAIGatewayService{accountRepo: repo, httpUpstream: upstream, openAITokenProvider: provider}
		request, err := http.NewRequest(http.MethodPost, "https://chatgpt.com/backend-api/codex/responses", io.NopCloser(strings.NewReader(`{}`)))
		require.NoError(t, err)
		request.Header.Set("Authorization", "Bearer rejected-access")
		response, err := svc.doOpenAIUpstream(request, "", account)
		require.NoError(t, err)
		require.Equal(t, status, response.StatusCode)
		require.False(t, body.closed)
		_ = response.Body.Close()
		require.Equal(t, 1, calls)
		require.Zero(t, executor.calls.Load())
	}
}

func verifyOpenAITransportTestAccess(t *testing.T, provider *OpenAITokenProvider, account *Account) {
	t.Helper()
	api := provider.refreshAPI
	api.recordOpenAIRefreshFailure(account, &openai.RefreshTokenError{StatusCode: http.StatusUnauthorized, Permanent: true})
	api.verifyOpenAIAccessAfterTest(context.Background(), account, api.openAIRejectionForAccount(account), "Bearer "+account.GetOpenAIAccessToken(), nil)
	require.True(t, api.openAIRejectionForAccount(account).accessVerifiedAt(account, time.Now()))
}

func TestOpenAIUpstream_VerifiedAccess401OnNonRewindableBody(t *testing.T) {
	for _, tc := range []struct {
		name          string
		path          string
		authorization string
		status        int
		stillVerified bool
	}{
		{"responses", "/responses", "Bearer rejected-access", 401, false},
		{"tool_endpoint", "/models", "Bearer rejected-access", 401, true},
		{"different_bearer", "/responses", "Bearer older-access", 401, true},
		{"redirect", "/responses", "Bearer rejected-access", 401, true},
		{"stripped_bearer", "/responses", "Bearer rejected-access", 401, true},
		{"rate_limit", "/responses", "Bearer rejected-access", 429, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			account, repo, executor, provider := newOpenAIRecoveryFixture()
			verifyOpenAITransportTestAccess(t, provider, account)
			calls := 0
			upstream := &openAIRecoveryUpstream{do: func(sent *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
				calls++
				final := sent.Clone(sent.Context())
				switch tc.name {
				case "redirect":
					final.URL.Path = "/login"
				case "stripped_bearer":
					final.Header.Del("Authorization")
				}
				return &http.Response{StatusCode: tc.status, Request: final, Body: http.NoBody}, nil
			}}
			svc := &OpenAIGatewayService{accountRepo: repo, httpUpstream: upstream, openAITokenProvider: provider}
			req, err := http.NewRequest(http.MethodPost, "https://chatgpt.com/backend-api/codex"+tc.path, io.NopCloser(strings.NewReader("{}")))
			require.NoError(t, err)
			req.Header.Set("Authorization", tc.authorization)
			resp, err := svc.doOpenAIUpstream(req, "", account)
			require.NoError(t, err)
			require.Equal(t, tc.status, resp.StatusCode)
			require.Equal(t, 1, calls)
			require.Zero(t, executor.calls.Load())
			require.Equal(t, tc.stillVerified, provider.refreshAPI.openAIRejectionForAccount(account).accessVerifiedAt(account, time.Now()))
		})
	}
}

func TestOpenAIUpstream_VerifiedAccess401UsesReloadedCredentials(t *testing.T) {
	account, repo, executor, provider := newOpenAIRecoveryFixture()
	current := snapshotOAuthRefreshAccount(account)
	current.Credentials["access_token"] = "reloaded-access"
	require.NoError(t, repo.UpdateCredentials(context.Background(), current.ID, current.Credentials))
	calls := 0
	upstream := &openAIRecoveryUpstream{do: func(req *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
		calls++
		if calls == 2 {
			require.Equal(t, "Bearer reloaded-access", req.Header.Get("Authorization"))
			verifyOpenAITransportTestAccess(t, provider, current)
		}
		return &http.Response{StatusCode: http.StatusUnauthorized, Body: http.NoBody}, nil
	}}
	svc := &OpenAIGatewayService{accountRepo: repo, httpUpstream: upstream, openAITokenProvider: provider}
	req, err := http.NewRequest(http.MethodPost, chatgptCodexURL, strings.NewReader("{}"))
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+account.GetOpenAIAccessToken())
	resp, err := svc.doOpenAIUpstream(req, "", account)
	require.NoError(t, err)
	require.Equal(t, http.StatusUnauthorized, resp.StatusCode)
	require.Equal(t, 2, calls)
	require.Zero(t, executor.calls.Load())
	require.False(t, provider.refreshAPI.openAIRejectionForAccount(current).accessVerifiedAt(current, time.Now()))
}

func TestOpenAIUpstream_VerifiedAccess401PinsRotatedBearerBeforeSending(t *testing.T) {
	for _, change := range []string{"same_owner", "other_owner", "rotation_during_request"} {
		t.Run(change, func(t *testing.T) {
			account, repo, executor, provider := newOpenAIRecoveryFixture()
			current := snapshotOAuthRefreshAccount(account)
			current.Credentials["access_token"] = "selected-after-rotation"
			if change == "other_owner" {
				current.Credentials["chatgpt_account_id"] = "another-workspace"
			}
			require.NoError(t, repo.UpdateCredentials(context.Background(), current.ID, current.Credentials))
			verifyOpenAITransportTestAccess(t, provider, current)
			upstream := &openAIRecoveryUpstream{do: func(*http.Request, string, int64, int) (*http.Response, error) {
				if change == "rotation_during_request" {
					current = snapshotOAuthRefreshAccount(current)
					current.Credentials["refresh_token"] = "subsequent-refresh"
					require.NoError(t, repo.UpdateCredentials(context.Background(), current.ID, current.Credentials))
					verifyOpenAITransportTestAccess(t, provider, current)
				}
				return &http.Response{StatusCode: http.StatusUnauthorized, Body: http.NoBody}, nil
			}}
			svc := &OpenAIGatewayService{accountRepo: repo, httpUpstream: upstream, openAITokenProvider: provider}
			req, err := http.NewRequest(http.MethodPost, chatgptCodexURL, io.NopCloser(strings.NewReader("{}")))
			require.NoError(t, err)
			req.Header.Set("Authorization", "Bearer "+current.GetOpenAIAccessToken())
			resp, err := svc.doOpenAIUpstream(req, "", account)
			require.NoError(t, err)
			require.Equal(t, http.StatusUnauthorized, resp.StatusCode)
			require.Zero(t, executor.calls.Load())
			require.Equal(t, change != "same_owner", provider.refreshAPI.openAIRejectionForAccount(current).accessVerifiedAt(current, time.Now()))
		})
	}
}

func TestCodexProbeUnauthorizedDoesNotRecordBusinessAuthFailure(t *testing.T) {
	account, repo, executor, provider := newOpenAIRecoveryFixture()
	upstream := &codexProbeUpstream{httpUpstreamRecorder: httpUpstreamRecorder{resp: &http.Response{
		StatusCode: http.StatusUnauthorized, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"error":"unauthorized"}`)),
	}}}
	svc := &OpenAIGatewayService{cfg: codexProbeConfig(nil), accountRepo: repo, httpUpstream: upstream, openAITokenProvider: provider}
	req, err := http.NewRequest(http.MethodPost, chatgptCodexURL, strings.NewReader(`{"model":"gpt-5.5","input":[]}`))
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer rejected-access")
	resp, err := svc.doOpenAICodexProbe(req, "", account)
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusUnauthorized, resp.StatusCode)
	require.Len(t, upstream.requests, 1)
	require.Zero(t, executor.calls.Load())
	require.Zero(t, repo.setError)
	require.Nil(t, provider.refreshAPI.openAIRefreshFailure(account))
}
