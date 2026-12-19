//go:build unit

package service

import (
	"context"
	"strconv"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/stretchr/testify/require"
)

func TestIssue594ReviewBPSCannotAdvertiseBrokenBridges(t *testing.T) {
	caps := connectionCapabilities("bps", "openid offline_access")
	require.Equal(t, []string{"responses"}, caps)
	row := &OpenAIAuthConnection{Kind: "bps", Status: "active", Capabilities: append(caps, "chat_completions", "responses_compact", "images")}
	for _, unsupported := range []string{"chat_completions", "responses_compact", "images"} {
		require.False(t, row.Supports(unsupported))
	}
}

func TestBPSAuthorizationMustBeSelectedForInference(t *testing.T) {
	ctx := context.Background()
	auth, repo := connectionTypeService(AccountTypeOAuth)
	account, err := auth.accounts.GetAccount(ctx, 42)
	require.NoError(t, err)
	account.Extra = map[string]any{"openai_excel_bps": true}
	record := &OpenAIAuthConnection{
		ID: "c910c45b-79a0-4367-a1dc-60e12210e199", AccountID: account.ID, Kind: "bps",
		Status: "active", RefreshState: "idle", Revision: 1, Capabilities: []string{"responses"},
		ClientID: openai.ExcelClientID, IdentityVerified: true, Workspace: "fixture-workspace",
	}
	require.NoError(t, auth.encryptConnectionCredentials(record, map[string]any{
		"access_token": "selected-bps-access", "refresh_token": "selected-bps-refresh", "client_id": openai.ExcelClientID,
		"chatgpt_account_id": record.Workspace, "expires_at": strconv.FormatInt(time.Now().Add(time.Hour).Unix(), 10),
	}))
	repo.rows = []*OpenAIAuthConnection{record}
	gateway := &OpenAIGatewayService{excelOAuthReauth: auth}
	legacy, err := gateway.prepareAuthConnection(ctx, nil, account, nil, "fixture-model")
	require.NoError(t, err)
	require.False(t, legacy.usesManagedBPS())
	require.Equal(t, "synthetic-misleading-oauth", legacy.GetOpenAIAccessToken())

	repo.managed = true
	account.Extra["openai_auth_connections"] = repo.rows
	require.False(t, account.managedConnectionSupports("responses"))
	_, err = gateway.prepareAuthConnection(ctx, nil, account, nil, "fixture-model")
	require.Error(t, err)

	record.Preferred = true
	require.True(t, account.managedConnectionSupports("responses"))
	selected, err := gateway.prepareAuthConnection(ctx, nil, account, nil, "fixture-model")
	require.NoError(t, err)
	require.True(t, selected.usesManagedBPS())
	require.Equal(t, "selected-bps-access", selected.GetOpenAIAccessToken())
	require.Equal(t, record.Workspace, selected.GetChatGPTAccountID())
	require.Empty(t, selected.GetCredential("api_key"))
	require.NoError(t, auth.ValidateAuthConnectionSend(ctx, selected))
	selected.Credentials["chatgpt_account_id"] = "wrong-workspace"
	require.Error(t, auth.ValidateAuthConnectionSend(ctx, selected))
	_, _, err = gateway.GetAccessToken(ctx, selected)
	require.ErrorContains(t, err, "own Responses transport")
}
