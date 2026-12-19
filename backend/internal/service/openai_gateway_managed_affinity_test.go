package service

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestManagedOpenAIConnectionAffinityFollowsSchedulerHashes(t *testing.T) {
	service := &OpenAIGatewayService{}
	tests := []struct {
		name string
		hash func(*gin.Context) string
	}{
		{"responses", func(c *gin.Context) string {
			return service.GenerateResponsesAccountSessionHash(c, []byte(`{"model":"gpt-5.4","input":"fixture question"}`), "gpt-5.4")
		}},
		{"chat", func(c *gin.Context) string {
			return service.GenerateChatCompletionsSessionHash(c, []byte(`{"model":"gpt-5.4","messages":[{"role":"user","content":"fixture question"}]}`), "gpt-5.4")
		}},
		{"messages", func(c *gin.Context) string {
			return service.GenerateSessionHash(c, []byte(`{"model":"gpt-5.4","messages":[{"role":"user","content":"fixture question"}]}`))
		}},
		{"fallback", func(c *gin.Context) string {
			return service.GenerateSessionHashWithFallback(c, nil, "fixture fallback")
		}},
		{"explicit", func(c *gin.Context) string {
			c.Request.Header.Set("Session-Id", "fixture explicit session")
			return service.GenerateExplicitSessionHash(c, nil)
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
			hash := tt.hash(c)
			require.NotEmpty(t, hash)
			require.Equal(t, hash, c.GetString("openai_auth_connection_session_hash"))
		})
	}
}
