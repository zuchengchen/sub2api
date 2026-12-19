package siwc

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestSIWCIngressPreservesSharedGatewayAndRejectsFallback(t *testing.T) {
	gin.SetMode(gin.TestMode)
	h := &Handler{ownerID: 7}
	router := gin.New()
	group := router.Group("/v1")
	adminAuth := func(c *gin.Context) {
		c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: 7})
		c.Set("auth_method", c.GetHeader("X-Test-Auth-Method"))
		c.Next()
	}
	compliance := func(c *gin.Context) {
		if c.GetHeader("X-Test-Compliance") == "blocked" {
			c.AbortWithStatus(http.StatusLocked)
			return
		}
		c.Next()
	}
	group.Use(h.GatewayMiddlewares(adminAuth, compliance)...)
	for _, path := range []string{"/responses", "/chat/completions", "/messages"} {
		group.POST(path, func(c *gin.Context) {
			c.Status(http.StatusAccepted)
		})
	}
	for _, path := range []string{"/v1/responses", "/v1/chat/completions", "/v1/messages"} {
		t.Run(path, func(t *testing.T) {
			for _, tc := range []struct {
				selection, auth, compliance string
				want                        int
			}{
				{"", "", "", http.StatusAccepted},
				{"invalid-id", "jwt", "", http.StatusBadRequest},
				{"invalid-id", "jwt", "blocked", http.StatusLocked},
				{"invalid-id", "admin_api_key", "", http.StatusNotFound},
			} {
				request := httptest.NewRequest(http.MethodPost, "http://127.0.0.1"+path, nil)
				request.RemoteAddr = "127.0.0.1:8099"
				if tc.selection != "" {
					request.Header.Set(privateAccountHeader, tc.selection)
				}
				request.Header.Set("X-Admin-UI-Request", "1")
				request.Header.Set("X-Test-Auth-Method", tc.auth)
				request.Header.Set("X-Test-Compliance", tc.compliance)
				recorder := httptest.NewRecorder()
				router.ServeHTTP(recorder, request)
				require.Equal(t, tc.want, recorder.Code, "%v", tc)
			}
		})
	}
}

func TestSIWCIngressDoesNotFallbackWhenDisabled(t *testing.T) {
	var h *Handler
	r := gin.New()
	guard := h.GatewayMiddlewares(nil, nil)
	r.POST("/v1/responses", append(guard, func(c *gin.Context) { c.Status(http.StatusAccepted) })...)
	for _, selection := range [][]string{nil, {""}, {"12"}, {"12", "15"}} {
		request := httptest.NewRequest(http.MethodPost, "http://localhost/v1/responses", nil)
		request.RemoteAddr = "127.0.0.1:8888"
		request.Header.Set("X-Admin-UI-Request", "1")
		for _, value := range selection {
			request.Header.Add(privateAccountHeader, value)
		}
		recorder := httptest.NewRecorder()
		r.ServeHTTP(recorder, request)
		want := http.StatusAccepted
		if len(selection) > 0 {
			want = http.StatusNotFound
		}
		require.Equal(t, want, recorder.Code)
	}
}
