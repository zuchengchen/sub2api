//go:build unit

package service

import (
	"net/http"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/pkg/codextransport"
	"github.com/stretchr/testify/require"
)

func TestCodex1773PreconnectRequiresEligibleRustRoute(t *testing.T) {
	codexSourceTestState(t)
	t.Setenv(codextransport.RolloutEnv, "")
	s, c, account := sourceTestHandshake(t)
	h := c.Request.Header
	h.Set("Version", "0.177.3")
	h.Set("Originator", "codex_exec")
	h.Set("User-Agent", "codex_exec/0.177.3 (Ubuntu 26.4.0; x86_64) xterm-256color (codex_exec; 0.177.3)")
	require.Equal(t, sourceTestModel, s.CodexSourcePreconnectModel(c))
	require.False(t, IsCodexSourceBuildHTTPIdentity(h))
	dialer := &sourcePreconnectTestDialer{status: http.StatusSwitchingProtocols}
	s.openaiWSPassthroughDialer = dialer
	p, err := s.PreconnectCodexSourceWebSocket(t.Context(), c, account, sourceTestModel)
	require.NoError(t, err)
	require.Nil(t, p)
	require.Zero(t, dialer.calls)
	h.Set(openAIWSTurnStateHeader, "resume")
	require.Empty(t, s.CodexSourcePreconnectModel(c))
	h.Del(openAIWSTurnStateHeader)
	h.Set("Origin", "https://example.invalid")
	require.Empty(t, s.CodexSourcePreconnectModel(c))
	h.Del("Origin")
	h.Add("Version", "0.177.3")
	require.Empty(t, s.CodexSourcePreconnectModel(c))
}
