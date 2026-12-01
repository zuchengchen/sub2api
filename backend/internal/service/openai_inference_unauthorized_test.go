//go:build unit

package service

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai_compat"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type openAIInferenceUnauthorizedHTTPRepo struct {
	*openAIRecoveryRepo
	stateChecks      []*Account
	beforeStateCheck func(*Account)
}

func (r *openAIInferenceUnauthorizedHTTPRepo) SetOpenAIInferenceAuthErrorIfUnchanged(_ context.Context, attempted *Account, message string) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.stateChecks = append(r.stateChecks, snapshotOAuthRefreshAccount(attempted))
	if r.beforeStateCheck != nil {
		r.beforeStateCheck(r.account)
	}
	if attempted == nil || r.account.ID != attempted.ID || r.account.Platform != attempted.Platform || r.account.Type != attempted.Type || !r.account.IsActive() ||
		!reflect.DeepEqual(r.account.Credentials, attempted.Credentials) || !reflect.DeepEqual(r.account.ProxyID, attempted.ProxyID) {
		return false, nil
	}
	r.account.Status = StatusError
	r.account.ErrorMessage = message
	r.account.Schedulable = false
	r.setError++
	return true, nil
}

func newOpenAIInferenceUnauthorizedHTTPFixture() (*Account, *openAIInferenceUnauthorizedHTTPRepo, *openAIRecoveryExecutor, *OpenAIGatewayService) {
	account, stored, executor, _ := newOpenAIRecoveryFixture()
	repo := &openAIInferenceUnauthorizedHTTPRepo{openAIRecoveryRepo: stored}
	provider := NewOpenAITokenProvider(repo, nil, nil)
	provider.SetRefreshAPI(NewOAuthRefreshAPI(repo, nil), executor)
	cfg := &config.Config{}
	svc := &OpenAIGatewayService{
		cfg:                 cfg,
		accountRepo:         repo,
		openAITokenProvider: provider,
		rateLimitService:    NewRateLimitService(repo, nil, cfg, nil),
		openaiWSResolver:    NewOpenAIWSProtocolResolver(cfg),
		toolCorrector:       NewCodexToolCorrector(),
		tiboRouteDisabled:   true,
	}
	return account, repo, executor, svc
}

func TestOpenAIInferenceHTTP401UpdatesAccountOnlyAfterRecovery(t *testing.T) {
	const body = `{"model":"gpt-6-luna","stream":true,"instructions":"test","input":"Say OK."}`
	const unauthorized = `{"error":{"message":"Unexpected upstream message: Bearer repaired-access","type":"authentication_error"}}`
	const revoked = `{"error":{"message":"Unexpected upstream message: Bearer repaired-access","type":"authentication_error","code":"token_revoked"}}`
	const completed = "data: {\"type\":\"response.output_text.delta\",\"delta\":\"OK\",\"output_index\":0,\"content_index\":0}\n\n" +
		"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_recovered\",\"model\":\"gpt-6-luna\",\"output\":[],\"usage\":{\"input_tokens\":1,\"output_tokens\":1,\"total_tokens\":2}}}\n\n"
	for _, tc := range []struct {
		name             string
		passthrough      bool
		knownCode        bool
		success          bool
		reauthBefore401  bool
		refreshTokenOnly bool
		reauthDuringCAS  bool
		redirected       bool
		changedBearer    bool
		noRefreshToken   bool
		proxyChanged     bool
		wantError        bool
	}{
		{name: "normalized Responses", wantError: true},
		{name: "passthrough Responses", passthrough: true, wantError: true},
		{name: "keep known error code but not provider message", knownCode: true, wantError: true},
		{name: "first 401 without a refresh token", noRefreshToken: true, wantError: true},
		{name: "successful refresh replay", success: true},
		{name: "credentials replaced before final 401", reauthBefore401: true},
		{name: "refresh token alone replaced before final 401", refreshTokenOnly: true},
		{name: "credentials replaced between proof and persistence", reauthDuringCAS: true},
		{name: "redirected final response", redirected: true},
		{name: "different credential in final response request", changedBearer: true},
		{name: "proxy changed after the request was sent", proxyChanged: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			account, repo, executor, svc := newOpenAIInferenceUnauthorizedHTTPFixture()
			if tc.passthrough {
				account.Extra = map[string]any{"openai_passthrough": true}
				repo.account = snapshotOAuthRefreshAccount(account)
			}
			if tc.noRefreshToken {
				delete(account.Credentials, "refresh_token")
				repo.account = snapshotOAuthRefreshAccount(account)
			}
			if tc.reauthDuringCAS {
				repo.beforeStateCheck = func(current *Account) {
					current.Credentials["access_token"] = "reauthorized-access"
					current.Credentials["refresh_token"] = "reauthorized-refresh"
				}
			}
			expectedBearers := []string{"Bearer rejected-access", "Bearer rejected-access", "Bearer repaired-access"}
			expectedRefreshes := 1
			if tc.noRefreshToken {
				expectedBearers = expectedBearers[:1]
				expectedRefreshes = 0
			}
			var finalAttempt *Account
			calls := 0
			svc.httpUpstream = &openAIRecoveryUpstream{
				do: func(req *http.Request, _ string, id int64, _ int) (*http.Response, error) {
					require.Equal(t, account.ID, id)
					require.Equal(t, chatgptCodexURL, req.URL.String())
					require.Less(t, calls, len(expectedBearers))
					require.Equal(t, expectedBearers[calls], req.Header.Get("Authorization"))
					current, err := repo.GetByID(ctx, id)
					require.NoError(t, err)
					require.True(t, current.IsActive(), "a recoverable 401 must not stop the replay")
					calls++
					if tc.proxyChanged && calls == 1 {
						repo.mu.Lock()
						proxyID := int64(7)
						repo.account.ProxyID = &proxyID
						repo.mu.Unlock()
					}

					final := req
					if calls == len(expectedBearers) {
						finalAttempt = current
						if tc.redirected {
							final = req.Clone(req.Context())
							final.URL.Path = "/unexpected"
						}
						if tc.changedBearer {
							final = req.Clone(req.Context())
							final.Header.Set("Authorization", "Bearer different-access")
						}
						if tc.reauthBefore401 || tc.refreshTokenOnly {
							credentials := shallowCopyMap(current.Credentials)
							if !tc.refreshTokenOnly {
								credentials["access_token"] = "reauthorized-access"
							}
							credentials["refresh_token"] = "reauthorized-refresh"
							require.NoError(t, repo.UpdateCredentials(ctx, id, credentials))
						}
					}
					if tc.success && calls == len(expectedBearers) {
						return &http.Response{Request: final, StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(completed)),
							Header: http.Header{"Content-Type": {"text/event-stream"}}}, nil
					}
					rejected := unauthorized
					if tc.knownCode && calls == len(expectedBearers) {
						rejected = revoked
					}
					return &http.Response{Request: final, StatusCode: http.StatusUnauthorized, Body: io.NopCloser(strings.NewReader(rejected)),
						Header: http.Header{"Content-Type": {"application/json"}}}, nil
				},
			}
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body))
			c.Request.Header.Set("Content-Type", "application/json")
			c.Request.Header.Set("User-Agent", "codex_cli_rs/0.165.0")
			result, err := svc.Forward(ctx, c, account, []byte(body))
			require.Equal(t, len(expectedBearers), calls)
			require.EqualValues(t, expectedRefreshes, executor.calls.Load())
			current, readErr := repo.GetByID(ctx, account.ID)
			require.NoError(t, readErr)
			if tc.noRefreshToken {
				require.Equal(t, "rejected-access", current.GetOpenAIAccessToken())
				require.Empty(t, current.GetOpenAIRefreshToken())
			} else if tc.reauthBefore401 || tc.reauthDuringCAS {
				require.Equal(t, "reauthorized-access", current.GetOpenAIAccessToken())
				require.Equal(t, "reauthorized-refresh", current.GetOpenAIRefreshToken())
			} else if tc.refreshTokenOnly {
				require.Equal(t, "repaired-access", current.GetOpenAIAccessToken())
				require.Equal(t, "reauthorized-refresh", current.GetOpenAIRefreshToken())
			} else {
				require.Equal(t, "repaired-access", current.GetOpenAIAccessToken())
				require.Equal(t, "rotated-refresh", current.GetOpenAIRefreshToken())
			}
			if tc.success {
				require.NoError(t, err)
				require.NotNil(t, result)
				require.Contains(t, rec.Body.String(), "response.completed")
			} else if tc.passthrough {
				require.Error(t, err)
				require.Equal(t, http.StatusBadGateway, rec.Code)
				require.Contains(t, rec.Body.String(), "Upstream authentication failed")
				require.NotContains(t, rec.Body.String(), "repaired-access")
			} else {
				var failover *UpstreamFailoverError
				require.ErrorAs(t, err, &failover)
				require.Equal(t, http.StatusUnauthorized, failover.StatusCode)
				require.True(t, failover.ShouldRetryNextAccount())
				require.False(t, failover.RetryableOnSameAccount)
				require.False(t, c.Writer.Written())
			}
			if tc.wantError || tc.reauthBefore401 || tc.refreshTokenOnly || tc.reauthDuringCAS {
				require.Len(t, repo.stateChecks, 1)
				attempted := repo.stateChecks[0]
				require.NotNil(t, attempted)
				require.Equal(t, finalAttempt.ID, attempted.ID)
				require.Equal(t, finalAttempt.Platform, attempted.Platform)
				require.Equal(t, finalAttempt.Type, attempted.Type)
				require.Equal(t, finalAttempt.Credentials, attempted.Credentials)
				require.Equal(t, finalAttempt.ProxyID, attempted.ProxyID)
			} else {
				require.Empty(t, repo.stateChecks)
			}
			if tc.wantError {
				require.Equal(t, 1, repo.setError)
				require.Equal(t, StatusError, current.Status)
				require.False(t, current.Schedulable)
				require.False(t, current.IsSchedulable())
				require.True(t, svc.isOpenAIAccountRuntimeBlocked(account), "an already-selected stale account must stop being eligible")
				require.Contains(t, current.ErrorMessage, "401")
				if tc.knownCode {
					require.Contains(t, current.ErrorMessage, "token_revoked")
				}
				require.NotContains(t, current.ErrorMessage, "repaired-access")
			} else {
				require.Zero(t, repo.setError)
				require.Equal(t, StatusActive, current.Status)
				require.Empty(t, current.ErrorMessage)
				require.True(t, current.IsSchedulable())
				require.False(t, svc.isOpenAIAccountRuntimeBlocked(account))
				if tc.refreshTokenOnly {
					require.Nil(t, svc.openAITokenProvider.refreshAPI.openAIRefreshFailure(current), "a fresh version sharing the same bearer must not inherit the in-memory rejection")
				}
			}
		})
	}
}

func TestOpenAIInferenceHTTP401RawChatCompletions(t *testing.T) {
	ctx := context.Background()
	account, repo, executor, svc := newOpenAIInferenceUnauthorizedHTTPFixture()
	account.Type = AccountTypeAPIKey
	account.Credentials = map[string]any{"api_key": "synthetic-api-key"}
	account.Extra = map[string]any{openai_compat.ExtraKeyResponsesSupported: false}
	repo.account = snapshotOAuthRefreshAccount(account)
	calls := 0
	svc.httpUpstream = &openAIRecoveryUpstream{
		do: func(req *http.Request, _ string, id int64, _ int) (*http.Response, error) {
			calls++
			require.Equal(t, account.ID, id)
			require.Equal(t, "/v1/chat/completions", req.URL.Path)
			require.Equal(t, "Bearer synthetic-api-key", req.Header.Get("Authorization"))
			return &http.Response{Request: req, StatusCode: http.StatusUnauthorized,
				Body: io.NopCloser(strings.NewReader(`{"error":{"code":"invalid_api_key","message":"invalid: synthetic-api-key"}}`))}, nil
		},
	}
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	c.Request.Header.Set("Content-Type", "application/json")
	body := []byte(`{"model":"gpt-6-luna","messages":[{"role":"user","content":"Say OK."}]}`)
	_, err := svc.ForwardAsChatCompletions(ctx, c, account, body, "", "")
	var failover *UpstreamFailoverError
	require.ErrorAs(t, err, &failover)
	require.Equal(t, http.StatusUnauthorized, failover.StatusCode)
	require.True(t, failover.ShouldRetryNextAccount())
	require.False(t, failover.RetryableOnSameAccount)
	require.Equal(t, 1, calls)
	require.Zero(t, executor.calls.Load())
	current, err := repo.GetByID(ctx, account.ID)
	require.NoError(t, err)
	require.Equal(t, StatusError, current.Status)
	require.False(t, current.Schedulable)
	require.Equal(t, "OpenAI upstream authentication failed (401): invalid_api_key", current.ErrorMessage)
	require.Len(t, repo.stateChecks, 1)
}

func TestOpenAIInferenceHTTP401DoesNotApplyToCodexDiagnostic(t *testing.T) {
	account, repo, executor, svc := newOpenAIInferenceUnauthorizedHTTPFixture()
	calls := 0
	svc.httpUpstream = &openAIRecoveryUpstream{
		do: func(req *http.Request, _ string, id int64, _ int) (*http.Response, error) {
			calls++
			require.Equal(t, account.ID, id)
			require.Equal(t, chatgptCodexURL, req.URL.String())
			require.Equal(t, "Bearer rejected-access", req.Header.Get("Authorization"))
			return &http.Response{Request: req, StatusCode: http.StatusUnauthorized,
				Body: io.NopCloser(strings.NewReader(`{"error":{"message":"Unauthorized"}}`))}, nil
		},
	}
	req, err := http.NewRequest(http.MethodPost, chatgptCodexURL, strings.NewReader(`{"model":"gpt-5.4","input":"diagnostic"}`))
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+account.GetOpenAIAccessToken())
	req.Header.Set("ChatGPT-Account-ID", account.GetChatGPTAccountID())
	resp, err := svc.doOpenAICodexProbe(req, "", account)
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusUnauthorized, resp.StatusCode)
	require.Equal(t, 1, calls)
	require.Zero(t, executor.calls.Load())
	require.Zero(t, repo.setError)
	require.Empty(t, repo.stateChecks)
	current, err := repo.GetByID(context.Background(), account.ID)
	require.NoError(t, err)
	require.True(t, current.IsSchedulable())
}

func TestOpenAIInferenceHTTP401DoesNotApplyToQuotaRefresh(t *testing.T) {
	ctx := context.Background()
	account, repo, executor, gateway := newOpenAIInferenceUnauthorizedHTTPFixture()
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Method != http.MethodGet || r.URL.Path != "/backend-api/wham/usage" || r.Header.Get("Authorization") != "Bearer rejected-access" {
			t.Error("unexpected request to the quota test server")
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"error":{"code":"token_revoked"}}`)
	}))
	defer srv.Close()
	quota := NewOpenAIQuotaService(repo, nil, gateway.openAITokenProvider, newQuotaRedirectingFactory(srv), nil)
	err := quota.RefreshQuotaSnapshots(ctx, account.ID)
	require.Equal(t, http.StatusUnauthorized, infraerrors.Code(err))
	require.Equal(t, "OPENAI_QUOTA_UPSTREAM_ERROR", infraerrors.Reason(err))
	require.EqualValues(t, 1, calls.Load())
	require.Zero(t, executor.calls.Load())
	require.Zero(t, repo.setError)
	require.Empty(t, repo.stateChecks)
	current, err := repo.GetByID(ctx, account.ID)
	require.NoError(t, err)
	require.True(t, current.IsSchedulable())
}
