//go:build unit

package handler

import (
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestLiveOverloadRetryAfter(t *testing.T) {
	for _, status := range []int{429, 503} {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest("POST", "/v1/live", nil)
		h := &OpenAIGatewayHandler{}
		f := &service.UpstreamFailoverError{StatusCode: status, UpstreamRetryAfter: 60 * time.Second}
		if status == 503 {
			f.ResponseBody = []byte(`{"error":{"code":"server_is_overloaded","message":"Our servers are currently overloaded."}}`)
			f.RequestScopedTransient = true
		}
		h.writeLiveCreateError(c, f)
		require.Equal(t, status, w.Code)
		require.Equal(t, "60", w.Header().Get("Retry-After"))
	}
}
