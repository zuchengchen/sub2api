//go:build unit

package service

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	coderws "github.com/coder/websocket"
	"github.com/stretchr/testify/require"
)

// The fallback dialer can return a usable WebSocket from a different URL.
// Check at the shared account boundary, before pool admission or relay writes.
func TestOpenAIWSOAuthRedirectedUpgrade(t *testing.T) {
	for _, tc := range []struct {
		name, accountType   string
		redirect, forbidden bool
	}{
		{name: "oauth_changed_endpoint", accountType: AccountTypeOAuth, redirect: true},
		{name: "oauth_original_endpoint", accountType: AccountTypeOAuth},
		{name: "api_key_compatibility", accountType: AccountTypeAPIKey, redirect: true},
		{name: "oauth_redirected_403", accountType: AccountTypeOAuth, redirect: true, forbidden: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			var first, redirected atomic.Int32
			readDone := make(chan error, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/responses":
					first.Add(1)
					if tc.redirect {
						http.Redirect(w, r, "/changed", http.StatusTemporaryRedirect)
						return
					}
				case "/changed":
					redirected.Add(1)
				default:
					http.NotFound(w, r)
					return
				}
				w.Header().Set("X-Test-Endpoint", r.URL.Path)
				if tc.forbidden {
					http.Error(w, "forbidden", http.StatusForbidden)
					return
				}
				ws, err := coderws.Accept(w, r, nil)
				if err != nil {
					t.Errorf("loopback upgrade failed: %v", err)
					return
				}
				defer ws.CloseNow()
				_, _, err = ws.Read(ctx)
				readDone <- err
			}))
			defer server.Close()

			cfg := &config.Config{}
			cfg.Gateway.OpenAIWS.ExactFidelityEnabled = false
			req := openAIWSAcquireRequest{
				Account: &Account{ID: 17, Platform: PlatformOpenAI, Type: tc.accountType},
				WSURL:   "ws" + strings.TrimPrefix(server.URL, "http") + "/responses",
			}
			headers := http.Header{"Authorization": {"Bearer synthetic-local"}}
			conn, status, response, err := dialOpenAIWSForAccount(ctx, cfg, req, headers, newDefaultOpenAIWSClientDialer())
			if conn != nil {
				defer conn.Close()
			}
			require.EqualValues(t, 1, first.Load())
			if tc.redirect {
				require.EqualValues(t, 1, redirected.Load())
			} else {
				require.Zero(t, redirected.Load())
			}
			switch {
			case tc.forbidden:
				require.Error(t, err)
				require.Nil(t, conn)
				require.Equal(t, http.StatusForbidden, status)
				require.Equal(t, "/changed", response.Get("X-Test-Endpoint"))
				require.False(t, openAIWSDialAuthAttemptUnchanged(err))
				return
			case tc.redirect && tc.accountType == AccountTypeOAuth:
				require.Error(t, err)
				require.Nil(t, conn)
				require.Zero(t, status)
				require.Empty(t, response)
				require.False(t, openAIWSDialAuthAttemptUnchanged(err))
				// No client-side cleanup can satisfy this check. The code that
				// rejected the upgraded connection must already have closed it.
				select {
				case readErr := <-readDone:
					require.NoError(t, ctx.Err())
					require.Error(t, readErr, "unexpected business frame at redirected endpoint")
				case <-ctx.Done():
					t.Fatal("rejected upstream connection remained open")
				}
			default:
				require.NoError(t, err)
				require.NotNil(t, conn)
				require.Zero(t, status)
				endpoint := "/responses"
				if tc.redirect {
					endpoint = "/changed"
				}
				require.Equal(t, endpoint, response.Get("X-Test-Endpoint"))
			}
		})
	}
}
