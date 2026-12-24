package service

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCodex01800EncodingUsesOnlyAdmittedOwner(t *testing.T) {
	ctx := WithCodexBusinessHTTP(t.Context(), true)
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://example.invalid/backend-api/codex/responses", nil)
	require.NoError(t, err)
	r.Header.Set("User-Agent", "codex_exec/0.180.0")
	r.Header.Set("Version", "0.180.0")
	r.Header.Set("Originator", "codex_exec")
	require.False(t, CodexHTTPReleaseEligible(r))

	account := &Account{ID: 11, Platform: PlatformOpenAI, Type: AccountTypeOAuth}
	admitted := withCodexHTTPTransport(r, account)
	require.True(t, CodexHTTPReleaseEligible(admitted))
	require.False(t, CodexHTTPReleaseEligible(admitted.WithContext(WithCodexBusinessHTTP(admitted.Context(), false))))

	other := &Account{ID: 12, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Credentials: map[string]any{"client_id": "alternate"}}
	require.False(t, CodexHTTPReleaseEligible(withCodexHTTPTransport(admitted, other)))
	require.False(t, CodexHTTPReleaseEligible(withCodexHTTPTransport(admitted, nil)))
	require.True(t, CodexHTTPReleaseEligible(admitted))
}
