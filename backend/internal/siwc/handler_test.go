package siwc

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestSIWCOwnerRoutesRejectOtherUsersAndAPIKeys(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, tc := range []struct {
		name, authMethod, url, peer string
		user                        int64
		allowed                     bool
	}{
		{"owner browser", "jwt", "http://127.0.0.1/private/2", "127.0.0.1:1234", 7, true},
		{"other browser", "jwt", "http://127.0.0.1/private/2", "127.0.0.1:1234", 8, false},
		{"admin key", "admin_api_key", "http://127.0.0.1/private/2", "127.0.0.1:1234", 7, false},
		{"external host", "jwt", "http://example.test/private/2", "127.0.0.1:1234", 7, false},
		{"external peer", "jwt", "http://127.0.0.1/private/2", "192.0.2.5:1234", 7, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			accounts := &siwcAccountReader{account: &service.Account{
				ID: 2, Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth, Credentials: map[string]any{"email": "siwc@example.test"},
			}}
			handler := &Handler{ownerID: 7, accounts: accounts}
			engine := gin.New()
			engine.GET("/private/:id", func(c *gin.Context) {
				c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: tc.user})
				c.Set("auth_method", tc.authMethod)
			}, handler.withAccount(func(c *gin.Context, account *service.Account) {
				require.Equal(t, int64(2), account.ID)
				c.Status(http.StatusNoContent)
			}))
			request := httptest.NewRequest(http.MethodGet, tc.url, nil)
			request.RemoteAddr = tc.peer
			recorder := httptest.NewRecorder()
			engine.ServeHTTP(recorder, request)
			if tc.allowed {
				require.Equal(t, http.StatusNoContent, recorder.Code)
				require.Equal(t, 1, accounts.calls)
			} else {
				require.Equal(t, http.StatusNotFound, recorder.Code)
				require.Zero(t, accounts.calls)
			}
		})
	}
}

type siwcAccountReader struct {
	account *service.Account
	calls   int
}

func (r *siwcAccountReader) GetByID(context.Context, int64) (*service.Account, error) {
	r.calls++
	return r.account, nil
}

type siwcProxyReader []service.Proxy

func (r siwcProxyReader) ListByIDs(_ context.Context, ids []int64) ([]service.Proxy, error) {
	var selected []service.Proxy
	for _, p := range r {
		for _, id := range ids {
			if p.ID == id {
				selected = append(selected, p)
			}
		}
	}
	return selected, nil
}

func TestSIWCProxySelectionKeepsAccountAndFailsClosed(t *testing.T) {
	active := func(id int64, host string) service.Proxy {
		return service.Proxy{ID: id, Host: host, Port: 8080, Protocol: "http", Status: service.StatusActive}
	}
	handler := &Handler{proxies: siwcProxyReader{active(1, "one.test"), active(2, "two.test")}}
	singleID := int64(1)
	account := &service.Account{ID: 44, ProxyID: &singleID}

	url, err := handler.selectProxy(t.Context(), account, nil, true)
	require.NoError(t, err)
	require.Equal(t, "http://one.test:8080", url)

	for _, expected := range []string{"http://two.test:8080", "http://one.test:8080", "http://two.test:8080"} {
		url, err = handler.selectProxy(t.Context(), account, []int64{2, 1, 99}, true)
		require.NoError(t, err)
		require.Equal(t, expected, url)
	}
	url, err = handler.selectProxy(t.Context(), account, []int64{99}, true)
	require.ErrorIs(t, err, errProxy)
	require.Empty(t, url)
}
