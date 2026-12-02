//go:build unit

package service

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	coderws "github.com/coder/websocket"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestOpenAIWSOAuthRecovery_LocalHandshakeRefreshOnce(t *testing.T) {
	for _, rejectsReplacement := range []bool{false, true} {
		t.Run(map[bool]string{false: "refresh_then_upgrade", true: "refresh_then_401"}[rejectsReplacement], func(t *testing.T) {
			account, repo, executor, provider := newOpenAIRecoveryFixture()
			var calls atomic.Int32
			seen := make(chan string, 8)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				seen <- r.Header.Get("Authorization")
				if r.Header.Get("Authorization") != "Bearer repaired-access" || rejectsReplacement {
					http.Error(w, "unauthorized", http.StatusUnauthorized)
					return
				}
				conn, err := coderws.Accept(w, r, nil)
				if err != nil {
					return
				}
				defer conn.CloseNow()
				ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
				defer cancel()
				kind, payload, err := conn.Read(ctx)
				if err != nil {
					return
				}
				_ = conn.Write(ctx, kind, payload)
				_, _, _ = conn.Read(ctx)
			}))
			defer server.Close()
			cfg := &config.Config{}
			cfg.Gateway.OpenAIWS.MaxConnsPerAccount = 1
			cfg.Gateway.OpenAIWS.MinIdlePerAccount = 0
			cfg.Gateway.OpenAIWS.MaxIdlePerAccount = 1
			pool := newOpenAIWSConnPool(cfg)
			defer pool.Close()
			svc := &OpenAIGatewayService{accountRepo: repo, openAITokenProvider: provider}
			headers := make(http.Header)
			headers.Set("Authorization", "Bearer rejected-access")
			request := openAIWSAcquireRequest{Account: account, WSURL: "ws" + strings.TrimPrefix(server.URL, "http") + "/responses", Headers: headers, HeadersFactory: func(ctx context.Context, headers http.Header) (http.Header, *Account, error) {
				return svc.refreshOpenAIWSAuthHeaders(ctx, account, headers)
			}}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			lease, err := svc.acquireOpenAIWSWithAuthRecovery(ctx, pool, &request)
			require.Equal(t, int32(3), calls.Load(), "expected original, guarded reload and refreshed handshake: %v", err)
			require.Equal(t, "Bearer rejected-access", <-seen)
			require.Equal(t, "Bearer rejected-access", <-seen)
			require.Equal(t, "Bearer repaired-access", <-seen)
			require.Equal(t, "Bearer rejected-access", headers.Get("Authorization"), "original headers must remain immutable")
			require.Equal(t, "Bearer repaired-access", request.Headers.Get("Authorization"))
			require.Equal(t, int32(1), executor.calls.Load())
			if rejectsReplacement {
				var dialErr *openAIWSDialError
				require.ErrorAs(t, err, &dialErr)
				require.Equal(t, http.StatusUnauthorized, dialErr.StatusCode)
				require.Nil(t, lease)
				_, err = svc.acquireOpenAIWSWithAuthRecovery(ctx, pool, &request)
				require.Error(t, err)
				require.Equal(t, int32(3), calls.Load(), "rejected credential version must not redial")
				require.Equal(t, int32(1), executor.calls.Load())
				return
			}
			require.NoError(t, err)
			defer lease.Release()
			require.NoError(t, lease.WriteJSON(map[string]string{"type": "response.create", "input": "hello"}, time.Second))
			payload, err := lease.ReadMessage(time.Second)
			require.NoError(t, err)
			require.JSONEq(t, `{"type":"response.create","input":"hello"}`, string(payload))
			lease.MarkBroken()
			lease.Release()
			// A later dial with stale caller headers must use the durable replacement.
			fresh, _, err := svc.refreshOpenAIWSAuthHeaders(ctx, account, headers)
			require.NoError(t, err)
			require.Equal(t, "Bearer repaired-access", fresh.Get("Authorization"))
			require.Zero(t, repo.setError)
		})
	}
}

type openAIRecoveryLocalDialer struct {
	url string
}

func TestOpenAIWSOAuthRecovery_VerifiedAccess401UsesDialCredentials(t *testing.T) {
	for _, mode := range []string{"static_headers", "static_rotated_credentials", "factory_rotated_credentials"} {
		t.Run(mode, func(t *testing.T) {
			account, repo, executor, provider := newOpenAIRecoveryFixture()
			svc := &OpenAIGatewayService{accountRepo: repo, openAITokenProvider: provider}
			current := snapshotOAuthRefreshAccount(account)
			req := openAIWSAcquireRequest{Account: account, WSURL: "wss://fixture.invalid/responses", Headers: make(http.Header)}
			req.Headers.Set("Authorization", "Bearer "+account.GetOpenAIAccessToken())
			if mode != "static_headers" {
				current.Credentials["access_token"] = "fresh-dial-access"
				require.NoError(t, repo.UpdateCredentials(context.Background(), current.ID, current.Credentials))
			}
			if mode == "static_rotated_credentials" {
				req.Headers.Set("Authorization", "Bearer "+current.GetOpenAIAccessToken())
			}
			if mode == "factory_rotated_credentials" {
				req.HeadersFactory = func(ctx context.Context, h http.Header) (http.Header, *Account, error) {
					return svc.refreshOpenAIWSAuthHeaders(ctx, account, h)
				}
			}
			verifyOpenAITransportTestAccess(t, provider, current)
			calls := 0
			pool := oauthReliabilityEdgePool(t)
			pool.setClientDialerForTest(&oauthReliabilityEdgePoolDialer{dial: func(_ context.Context, h http.Header) (openAIWSClientConn, int, http.Header, error) {
				calls++
				require.Equal(t, "Bearer "+current.GetOpenAIAccessToken(), h.Get("Authorization"))
				return nil, http.StatusUnauthorized, nil, errors.New("unauthorized")
			}})
			lease, err := svc.acquireOpenAIWSWithAuthRecovery(context.Background(), pool, &req)
			require.Nil(t, lease)
			var dialErr *openAIWSDialError
			require.ErrorAs(t, err, &dialErr)
			require.Equal(t, http.StatusUnauthorized, dialErr.StatusCode)
			require.Equal(t, 1, calls)
			require.Zero(t, executor.calls.Load())
			require.False(t, provider.refreshAPI.openAIRejectionForAccount(current).accessVerifiedAt(current, time.Now()))
		})
	}
}

func TestOpenAIWSOAuthRecovery_PassthroughRevokesVerifiedAccessOnFirst401(t *testing.T) {
	gin.SetMode(gin.TestMode)
	account, repo, executor, provider := newOpenAIRecoveryFixture()
	account.Extra = astraHealthyTestExtra(map[string]any{"openai_oauth_responses_websockets_v2_mode": OpenAIWSIngressModePassthrough})
	verifyOpenAITransportTestAccess(t, provider, account)
	cfg := passthroughLifecycleConfig()
	cfg.Gateway.OpenAIWS.OAuthEnabled = true
	svc := newPassthroughLifecycleService(cfg, nil)
	svc.accountRepo = repo
	svc.openAITokenProvider = provider
	var calls atomic.Int32
	svc.openaiWSPassthroughDialer = &oauthReliabilityEdgePoolDialer{dial: func(_ context.Context, h http.Header) (openAIWSClientConn, int, http.Header, error) {
		calls.Add(1)
		if h.Get("Authorization") != "Bearer "+account.GetOpenAIAccessToken() {
			return nil, 0, nil, errors.New("unexpected handshake authentication")
		}
		return nil, http.StatusUnauthorized, nil, errors.New("unauthorized")
	}}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	downstream, serverErr := startPassthroughLifecycleServer(t, ctx, svc, account)
	defer downstream.Close()
	client := dialPassthroughLifecycleClient(t, downstream)
	defer client.CloseNow()
	select {
	case err := <-serverErr:
		require.Error(t, err)
	case <-ctx.Done():
		t.Fatal("passthrough auth rejection did not terminate")
	}
	require.Equal(t, int32(1), calls.Load())
	require.Zero(t, executor.calls.Load())
	require.False(t, provider.refreshAPI.openAIRejectionForAccount(account).accessVerifiedAt(account, time.Now()))
}

func (d *openAIRecoveryLocalDialer) Dial(ctx context.Context, _ string, headers http.Header, proxy string) (openAIWSClientConn, int, http.Header, error) {
	return newDefaultOpenAIWSClientDialer().Dial(ctx, d.url, headers, proxy)
}

func TestOpenAIWSOAuthRecovery_PassthroughLocalHandshake(t *testing.T) {
	testOpenAIWSOAuthRecoveryIngressHandshake(t, OpenAIWSIngressModePassthrough)
}

func TestOpenAIWSOAuthRecovery_CtxPoolLocalHandshake(t *testing.T) {
	testOpenAIWSOAuthRecoveryIngressHandshake(t, OpenAIWSIngressModeCtxPool)
}

type openAIWSRecoveryAccountRepo struct{ *openAIRecoveryRepo }

func (r *openAIWSRecoveryAccountRepo) SetOpenAIInferenceAuthErrorIfUnchanged(_ context.Context, attempted *Account, message string) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.account.ID != attempted.ID || r.account.Platform != attempted.Platform || r.account.Type != attempted.Type || !r.account.IsActive() ||
		!reflect.DeepEqual(r.account.Credentials, attempted.Credentials) || !reflect.DeepEqual(r.account.ProxyID, attempted.ProxyID) {
		return false, nil
	}
	r.account.Status = StatusError
	r.account.ErrorMessage = message
	r.account.Schedulable = false
	r.setError++
	return true, nil
}

func testOpenAIWSOAuthRecoveryIngressHandshake(t *testing.T, mode string) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	for _, tc := range []struct {
		name              string
		final401          bool
		reauthorizeBearer string
		redirect          bool
	}{
		{name: "refresh_then_stream"},
		{name: "refresh_then_401", final401: true},
		{name: "reauthorize_before_final_401", final401: true, reauthorizeBearer: "reauthorized-access"},
		{name: "rotate_refresh_token_before_final_401", final401: true, reauthorizeBearer: "repaired-access"},
		{name: "redirect_before_final_401", final401: true, redirect: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			account, stored, executor, provider := newOpenAIRecoveryFixture()
			repo := &openAIWSRecoveryAccountRepo{openAIRecoveryRepo: stored}
			account.Extra = astraHealthyTestExtra(map[string]any{"openai_oauth_responses_websockets_v2_mode": mode})
			var calls atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/other" {
					http.Error(w, "unauthorized", http.StatusUnauthorized)
					return
				}
				calls.Add(1)
				authorization := r.Header.Get("Authorization")
				if authorization == "Bearer repaired-access" && tc.reauthorizeBearer != "" {
					changed := shallowCopyMap(account.Credentials)
					changed["access_token"] = tc.reauthorizeBearer
					changed["refresh_token"] = "reauthorized-refresh"
					if err := repo.UpdateCredentials(r.Context(), account.ID, changed); err != nil {
						w.WriteHeader(http.StatusInternalServerError)
						return
					}
				}
				if authorization == "Bearer repaired-access" && tc.redirect {
					http.Redirect(w, r, "/other", http.StatusTemporaryRedirect)
					return
				}
				if authorization != "Bearer repaired-access" || tc.final401 {
					http.Error(w, "unauthorized", http.StatusUnauthorized)
					return
				}
				conn, err := coderws.Accept(w, r, nil)
				if err != nil {
					return
				}
				defer conn.CloseNow()
				ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
				defer cancel()
				if _, _, err := conn.Read(ctx); err != nil {
					return
				}
				_ = conn.Write(ctx, coderws.MessageText, []byte(`{"type":"response.completed","response":{"id":"resp_recovered","status":"completed","output":[],"usage":{"input_tokens":1,"output_tokens":1}}}`))
				_, _, _ = conn.Read(ctx)
			}))
			defer upstream.Close()
			cfg := passthroughLifecycleConfig()
			cfg.Gateway.OpenAIWS.OAuthEnabled = true
			cfg.Gateway.OpenAIWS.MaxConnsPerAccount = 1
			cfg.Gateway.OpenAIWS.MaxIdlePerAccount = 1
			svc := newPassthroughLifecycleService(cfg, nil)
			svc.accountRepo = repo
			svc.openAITokenProvider = provider
			svc.rateLimitService = NewRateLimitService(repo, nil, cfg, nil)
			dialer := &openAIRecoveryLocalDialer{url: "ws" + strings.TrimPrefix(upstream.URL, "http") + "/responses"}
			if mode == OpenAIWSIngressModePassthrough {
				svc.openaiWSPassthroughDialer = dialer
			} else {
				pool := newOpenAIWSConnPool(cfg)
				pool.setClientDialerForTest(dialer)
				svc.openaiWSPool = pool
				defer pool.Close()
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			downstream, serverErr := startPassthroughLifecycleServer(t, ctx, svc, account)
			defer downstream.Close()
			client := dialPassthroughLifecycleClient(t, downstream)
			defer client.CloseNow()
			payload, err := readPassthroughLifecycleFrame(t, client, 4*time.Second)
			if tc.final401 {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
				require.Contains(t, string(payload), "resp_recovered")
			}
			_ = client.CloseNow()
			select {
			case err := <-serverErr:
				if tc.final401 {
					var dialErr *openAIWSDialError
					require.ErrorAs(t, err, &dialErr)
					require.Equal(t, http.StatusUnauthorized, dialErr.StatusCode)
				}
			case <-ctx.Done():
				t.Fatal("websocket auth recovery did not terminate")
			}
			require.Equal(t, int32(3), calls.Load())
			require.Equal(t, int32(1), executor.calls.Load())
			current, err := repo.GetByID(context.Background(), account.ID)
			require.NoError(t, err)
			switch {
			case tc.reauthorizeBearer != "":
				require.Equal(t, StatusActive, current.Status, "a late 401 must not disable reauthorized credentials")
				require.Equal(t, tc.reauthorizeBearer, current.GetOpenAIAccessToken())
				require.Equal(t, "reauthorized-refresh", current.GetOpenAIRefreshToken())
				require.Zero(t, repo.setError)
			case tc.redirect:
				require.Equal(t, StatusActive, current.Status, "a redirected 401 must not disable the original credential")
				require.Zero(t, repo.setError)
			case tc.final401:
				require.Equal(t, "repaired-access", current.GetOpenAIAccessToken())
				require.Equal(t, StatusError, current.Status)
				require.False(t, current.Schedulable)
				require.Contains(t, current.ErrorMessage, "401")
				require.Equal(t, 1, repo.setError, "only the final rejection should mark the account")
				_, err = provider.RefreshAfterUnauthorized(context.Background(), account, "repaired-access")
				require.Error(t, err)
				require.Equal(t, int32(1), executor.calls.Load())
			default:
				require.Equal(t, StatusActive, current.Status)
				require.Zero(t, repo.setError, "a successful recovery must not mark the account")
			}
		})
	}
}
