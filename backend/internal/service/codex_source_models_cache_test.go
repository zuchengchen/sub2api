//go:build unit

package service

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

func TestCodexSourceBuildModelsColdReaders(t *testing.T) {
	codexSourceTestState(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	var count atomic.Int32
	both := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if count.Add(1) == 2 {
			close(both)
		}
		select {
		case <-both:
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"models":[{"slug":"gpt-6-astra"}]}`)
		case <-ctx.Done():
			http.Error(w, "missing second reader", 500)
		}
	}))
	defer server.Close()
	defer cancel()
	previousURL := chatgptCodexModelsURL
	chatgptCodexModelsURL = server.URL + "/backend-api/codex/models"
	t.Cleanup(func() { chatgptCodexModelsURL = previousURL })
	svc := &OpenAIGatewayService{cfg: codexProbeConfig(nil), tiboRouteDisabled: true}
	account := &Account{ID: 681, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Concurrency: 2, Credentials: map[string]any{"access_token": "synthetic-access", "chatgpt_account_id": "synthetic-account"}}
	sourceCtx := WithCodexModelsClientContext(ctx, codexSourceTestUA, "codex_cli_rs")
	fetch := func() error {
		_, err := svc.FetchCodexModelsManifest(sourceCtx, account, "0.0.0", "")
		return err
	}
	results := make(chan error, 2)
	for range 2 {
		go func() { results <- fetch() }()
	}
	for range 2 {
		require.NoError(t, <-results)
	}
	require.NoError(t, fetch())
	require.Equal(t, int32(2), count.Load())
}

func TestCodexSourceBuildModelsSharedColdCache(t *testing.T) {
	for _, tc := range []struct {
		name              string
		source            bool
		concurrency, want int
	}{
		{"overlapping startup", true, 3, 2},
		{"serial account", true, 1, 1},
		{"other client", false, 3, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				svc := &OpenAIGatewayService{}
				req := openAIModelsRequest{accountID: 683, accountConcurrency: tc.concurrency, sourceBuild: tc.source, url: "https://synthetic.invalid/models"}
				gates := []chan struct{}{make(chan struct{}), make(chan struct{})}
				results := make(chan error, 10)
				var calls atomic.Int32
				fetch := func(ctx context.Context, etag string) (*OpenAIModelsResponse, error) {
					i := int(calls.Add(1)) - 1
					if i >= len(gates) {
						return nil, context.Canceled
					}
					<-gates[i]
					return &OpenAIModelsResponse{Body: []byte(`{"models":[{"slug":"allowed"}]}`), ETag: []string{`"first"`, `"second"`}[i]}, nil
				}
				run := func(ctx context.Context) { _, err := svc.fetchCachedOpenAIModels(ctx, req, fetch, ""); results <- err }
				first, cancel := context.WithCancel(context.Background())
				defer cancel()
				go run(first)
				synctest.Wait()
				require.Equal(t, int32(1), calls.Load(), "one caller cannot create additional reads")
				for range 8 {
					go run(context.Background())
				}
				synctest.Wait()
				require.Equal(t, tc.want, int(calls.Load()))
				cancel()
				synctest.Wait()
				require.ErrorIs(t, <-results, context.Canceled)
				go run(context.Background())
				synctest.Wait()
				require.Equal(t, tc.want, int(calls.Load()), "canceling a waiter must not spawn another fetch")
				close(gates[1])
				synctest.Wait()
				close(gates[0])
				synctest.Wait()
				for range 9 {
					require.NoError(t, <-results)
				}
				winner := []string{`"first"`, `"second"`}[tc.want-1]
				hit, err := svc.fetchCachedOpenAIModels(context.Background(), req, fetch, winner)
				require.NoError(t, err)
				require.True(t, hit.NotModified, "slow late response overwrote the first fresh result")
				require.Equal(t, tc.want, int(calls.Load()))
				_, busy := svc.openAIModelsCache.sourceCold.Load(buildOpenAIModelsCacheKey(req))
				require.False(t, busy)
			})
		})
	}
}
