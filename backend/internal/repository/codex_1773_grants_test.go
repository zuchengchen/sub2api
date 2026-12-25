//go:build unit && linux

package repository

import (
	"context"
	"net/http"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/pkg/codextransport"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func TestCodex1773BoundLoginOwnership(t *testing.T) {
	auxiliaryTestRollout(t, `{"mode":"selected","accounts":[11]}`)
	selected := auxiliaryTestContext(t, 11)
	rejected := service.WithCodexAuxiliaryAccount(selected, &service.Account{
		ID: 11, Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth, Extra: map[string]any{service.OpenAISIWCEnabledKey: true},
	})
	rt := &codexDeviceRoundTripper{authCode: true}
	body := []byte("grant_type=authorization_code&client_id=" + openai.ClientID)
	for _, tc := range []struct {
		ctx                context.Context
		owner              int64
		eligible, selected bool
	}{
		{selected, 11, true, true},
		{auxiliaryTestContext(t, 12), 12, true, false},
		{t.Context(), 0, true, false},
		{rejected, 0, false, false},
		{openai.WithCodexAuthAccount(selected, 12), 0, false, false},
		{openai.WithCodexAuthAccount(t.Context(), 11), 0, false, false},
	} {
		r, err := http.NewRequestWithContext(tc.ctx, "POST", "https://127.0.0.1:1/oauth/token", nil)
		require.NoError(t, err)
		owner, eligible := rt.rustAuxiliaryOwner(r, body)
		require.Equal(t, tc.owner, owner)
		require.Equal(t, tc.eligible, eligible)
		require.Equal(t, tc.selected, eligible && codextransport.Plan(owner, nil, true).Rust)
	}
}

func TestCodex1773InvalidRolloutDoesNotClaimGrant(t *testing.T) {
	auxiliaryTestRollout(t, `{"mode":"invalid"}`)
	ctx, flag := trackCodexOAuthDelivery(auxiliaryTestContext(t, 11))
	r, err := http.NewRequestWithContext(ctx, "POST", "https://127.0.0.1:1/oauth/token", nil)
	require.NoError(t, err)
	rt := &codexDeviceRoundTripper{refresh: true}
	grant := []byte(`{"grant_type":"refresh_token","client_id":"` + openai.ClientID + `"}`)
	owner, eligible := rt.rustAuxiliaryOwner(r, grant)
	resp, goAttempt, err := rt.tryRustAuxiliary(r, r.Header, nil, grant, owner, eligible)
	require.Error(t, err)
	require.Nil(t, resp)
	require.Nil(t, goAttempt)
	require.False(t, flag.Load())
}
