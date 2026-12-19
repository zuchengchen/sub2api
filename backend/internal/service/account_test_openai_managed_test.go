package service

import (
	"net/http"
	"net/http/httptest"
	"testing"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/stretchr/testify/require"
)

func TestOpenAIConnectionAccountProbeFencesStaleAuthorizationPolicy(t *testing.T) {
	reauth, repo := connectionTypeService(AccountTypeOAuth)
	service := &AccountTestService{openaiGatewayService: &OpenAIGatewayService{excelOAuthReauth: reauth}}
	request := httptest.NewRequest(http.MethodPost, chatgptCodexAPIURL, nil)
	for _, tc := range []struct {
		name       string
		connection string
		managed    bool
	}{
		{name: "managed policy enabled after reading legacy account", managed: true},
		{name: "managed policy disabled after projecting connection", connection: "synthetic"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo.managed = tc.managed
			account := &Account{ID: 42, Platform: PlatformOpenAI, Type: AccountTypeOAuth, AuthConnectionID: tc.connection}
			response, err := service.doOpenAIAccountTestUpstream(request, "", account, true)
			require.Nil(t, response)
			require.Equal(t, "OPENAI_CONNECTION_SELECTION_CHANGED", infraerrors.Reason(err))
		})
	}
}
