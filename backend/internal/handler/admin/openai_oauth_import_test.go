//go:build unit

package admin

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type codexImportClient struct {
	service.OpenAIOAuthClient
	called, marked bool
	clientID       string
}

func (c *codexImportClient) RefreshTokenWithClientID(ctx context.Context, _, _, clientID string) (*openai.TokenResponse, error) {
	c.called = true
	c.marked = service.CodexRefreshImportFromContext(ctx)
	c.clientID = clientID
	return &openai.TokenResponse{AccessToken: "synthetic", ExpiresIn: 3600}, nil
}

func TestOpenAIAdminRefreshImportMarker(t *testing.T) {
	for _, tc := range []struct {
		name, client, wantClient string
		marked                   bool
	}{
		{"default", "", openai.ClientID, true},
		{"official", " " + openai.ClientID + " ", openai.ClientID, true},
		{"excel", openai.ExcelClientID, openai.ExcelClientID, false},
		{"other", "other", "other", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &codexImportClient{}
			oauth := service.NewOpenAIOAuthService(nil, client)
			t.Cleanup(oauth.Stop)
			handler := NewOpenAIOAuthHandler(oauth, nil, nil, nil)
			router := gin.New()
			const path = "/api/v1/admin/openai/refresh-token"
			router.POST(path, handler.RefreshToken)
			body, err := json.Marshal(OpenAIRefreshTokenRequest{RefreshToken: "synthetic", ClientID: tc.client})
			require.NoError(t, err)
			req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			recorder := httptest.NewRecorder()
			router.ServeHTTP(recorder, req)
			require.Equal(t, http.StatusOK, recorder.Code)
			require.True(t, client.called)
			require.Equal(t, tc.wantClient, client.clientID)
			require.Equal(t, tc.marked, client.marked)
		})
	}
}
