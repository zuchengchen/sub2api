//go:build rustintegration && linux

package repository

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/pkg/codextransport"
	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

// Test the real service-level owner and the real Rust worker together. The
// existing transport tests issue different tokens and therefore cannot detect
// concurrent reuse of the same grant between an account and an import.
func TestRustRepositoryAuxiliaryGrantConsumption(t *testing.T) {
	for _, name := range []string{codexDeviceClientDisabledEnv, "CODEX_CA_CERTIFICATE", "SSL_CERT_FILE", "HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "http_proxy", "https_proxy", "all_proxy"} {
		t.Setenv(name, "")
	}
	for _, owner := range []string{"login", "account", "import"} {
		for _, failure := range []string{"drop", "short", "cancel"} {
			t.Run(owner+"/"+failure, func(t *testing.T) {
				testRustGrantConsumption(t, owner, failure)
			})
		}
	}
}

type rustGrantResult struct {
	token *service.OpenAITokenInfo
	err   error
}

func testRustGrantConsumption(t *testing.T, owner, failure string) {
	received, release, finished := make(chan struct{}), make(chan struct{}), make(chan struct{})
	resume := sync.OnceFunc(func() { close(release) })
	var receipts atomic.Int32
	tr := &auxRustTrace{}
	srv, ca := auxRustTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		// Count actual full uploads. A competitor that reaches the upstream
		// will not be held behind the first request, so duplicate delivery
		// produces a concrete count mismatch instead of a timing guess.
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error("incomplete synthetic OAuth upload")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		if receipts.Add(1) == 1 {
			defer close(finished)
			close(received)
			select {
			case <-release:
			case <-r.Context().Done():
				if failure != "cancel" {
					t.Error("upstream request unexpectedly canceled before injection")
				}
			}
		}
		tr.handle(w, r)
	})
	defer resume()
	svc := service.NewOpenAIOAuthService(nil, &openaiOAuthService{tokenURL: srv.URL + auxGrant})
	defer svc.Stop()
	login := owner == "login"
	// Recreate both the client and OAuth owner in the import cases. The
	// other cases independently check the original process-local guard.
	reconnect := func(t *testing.T) {}
	if owner == "import" {
		store := miniredis.RunT(t)
		reconnect = func(t *testing.T) {
			client := redis.NewClient(&redis.Options{Addr: store.Addr(), MaxRetries: -1})
			t.Cleanup(func() { _ = client.Close() })
			codextransport.UseSessionStore(client)
			require.True(t, codextransport.SessionStoreEnabled())
		}
	}
	grant := failure + "-synthetic"
	const replacement = "replacement-synthetic"
	loginInput := func(code string) *service.OpenAIExchangeCodeInput {
		if !login {
			return nil
		}
		auth, err := svc.GenerateAuthURL(t.Context(), nil, "", service.PlatformOpenAI)
		require.NoError(t, err)
		u, err := url.Parse(auth.AuthURL)
		require.NoError(t, err)
		state := u.Query().Get("state")
		require.NotEmpty(t, state)
		return &service.OpenAIExchangeCodeInput{SessionID: auth.SessionID, State: state, Code: code}
	}
	old := loginInput(grant)
	attempt := func(ctx context.Context, from string, raw string, callback *service.OpenAIExchangeCodeInput) rustGrantResult {
		if from == "import" {
			ctx = service.WithCodexRefreshImport(ctx, openai.ClientID)
		} else if from == "account" {
			ctx = auxRustRefreshContext(ctx, 11)
		}
		var result rustGrantResult
		if login {
			result.token, result.err = svc.ExchangeCode(ctx, callback)
		} else {
			result.token, result.err = svc.RefreshTokenWithClientID(ctx, raw, "", openai.ClientID)
		}
		return result
	}
	blocked := func(t *testing.T, ctx context.Context, expected int32) {
		t.Helper()
		sources := []string{"account", "import"}
		if login {
			sources = []string{"login"}
		}
		for _, source := range sources {
			got := attempt(ctx, source, grant, old)
			require.Nil(t, got.token)
			if login {
				require.Equal(t, "OPENAI_OAUTH_SESSION_NOT_FOUND", infraerrors.Reason(got.err))
			} else {
				require.ErrorIs(t, got.err, service.ErrCodexOAuthDeliveryUnknown)
			}
		}
		require.Equal(t, expected, receipts.Load(), "the same grant reached the provider a second time")
	}
	check := func(t *testing.T, c auxRustCall, raw string) {
		t.Helper()
		require.Equal(t, http.MethodPost, c.method)
		require.Empty(t, c.query)
		if login {
			fields, err := url.ParseQuery(c.grant)
			require.NoError(t, err)
			require.Equal(t, "authorization_code", fields.Get("grant_type"))
			require.True(t, fields.Get("code") == raw && fields.Get("code_verifier") != "")
		} else {
			var grant map[string]string
			require.NoError(t, json.Unmarshal([]byte(c.grant), &grant))
			require.Equal(t, "refresh_token", grant["grant_type"])
			require.True(t, grant["refresh_token"] == raw)
		}
	}
	if !t.Run("unknown", func(t *testing.T) {
		startAuxRustWorker(t, ca)
		reconnect(t)
		before := codextransport.Snapshot(t.Context())
		require.True(t, before.Healthy)
		ctx, cancel := context.WithTimeout(t.Context(), auxRustDeadline)
		defer cancel()
		callCtx, abort := context.WithCancel(ctx)
		defer abort()
		done := make(chan rustGrantResult, 1)
		var wg sync.WaitGroup
		wg.Go(func() { done <- attempt(callCtx, owner, grant, old) })
		defer func() {
			resume()
			abort()
			wg.Wait()
		}()
		select {
		case <-received:
		case <-done:
			t.Fatal("OAuth call exited before the upstream received its grant")
		case <-ctx.Done():
			t.Fatal("no complete OAuth upload")
		}
		blocked(t, ctx, 1)
		if failure == "cancel" {
			// Caller cancellation after the actual upstream received the
			// complete token is ambiguous, even without a response.
			abort()
		} else {
			resume()
		}
		select {
		case first := <-done:
			require.Nil(t, first.token)
			require.ErrorIs(t, first.err, service.ErrCodexOAuthDeliveryUnknown)
		case <-ctx.Done():
			t.Fatal("injected failure did not reach the OAuth owner")
		}
		resume()
		select {
		case <-finished:
		case <-ctx.Done():
			t.Fatal("upstream handler did not terminate")
		}
		blocked(t, ctx, 1)
		// Disabling Rust must not permit a Go retry.
		auxRustPolicy(t, `{"mode":"off"}`)
		require.Equal(t, "off", codextransport.Snapshot(ctx).Mode)
		blocked(t, ctx, 1)
		auxRustPolicy(t, `{"mode":"all"}`)
		transportErrors := uint64(1)
		if failure == "short" {
			transportErrors = 0
		}
		check(t, tr.check(t, before, 1, 0, transportErrors, auxGrant)[0], grant)
	}) {
		return
	}

	// The first worker has exited. No test may reuse its socket or server.
	t.Run("replacement", func(t *testing.T) {
		startAuxRustWorker(t, ca)
		reconnect(t)
		if owner == "import" {
			svc = service.NewOpenAIOAuthService(nil, &openaiOAuthService{tokenURL: srv.URL + auxGrant})
			defer svc.Stop()
		}
		before := codextransport.Snapshot(t.Context())
		ctx, cancel := context.WithTimeout(t.Context(), auxRustDeadline)
		defer cancel()
		blocked(t, ctx, 1)
		fresh := loginInput(replacement)
		updated := attempt(ctx, owner, replacement, fresh)
		require.NoError(t, updated.err)
		require.NotNil(t, updated.token)
		want := "ok-" + replacement
		if login {
			want = "ok-synthetic"
		}
		require.True(t, updated.token.AccessToken == want && updated.token.RefreshToken == "renewed")
		blocked(t, ctx, 2)
		if login {
			repeated := attempt(ctx, owner, replacement, fresh)
			require.Nil(t, repeated.token)
			require.Equal(t, "OPENAI_OAUTH_SESSION_NOT_FOUND", infraerrors.Reason(repeated.err))
		}
		require.EqualValues(t, 2, receipts.Load())
		check(t, tr.check(t, before, 1, 0, 0, auxGrant)[0], replacement)
	})
}
