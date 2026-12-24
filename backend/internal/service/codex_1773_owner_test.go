//go:build unit

package service

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/pkg/codextransport"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/stretchr/testify/require"
)

func TestCodex1773SameWorkspaceFailoverUsesCurrentRow(t *testing.T) {
	codexSourceTestState(t)
	path := filepath.Join(t.TempDir(), "policy")
	require.NoError(t, os.WriteFile(path, []byte(`{"mode":"selected","accounts":[17917]}`), 0600))
	t.Setenv(codextransport.RolloutEnv, path)
	left := newCodexSynthTestAccount(17916, AccountTypeOAuth)
	right := newCodexSynthTestAccount(17917, AccountTypeOAuth)
	require.Equal(t, codexAccountIdentityNamespace(left), codexAccountIdentityNamespace(right))
	for _, attempts := range [][]*Account{{left, right, left}, {right, left, right}} {
		s, c, _ := sourceTestHandshake(t)
		c.Request.Header.Del(openAIWSTurnMetadataHeader)
		var firstSession string
		for _, a := range attempts {
			_, err := s.prepareCodexAccountIdentitySource(t.Context(), c, a)
			require.NoError(t, err)
			profile, ok := s.codexWireProfileForRequest(c, a, nil)
			require.True(t, ok)
			out := http.Header{}
			s.applyCodexSessionIdentity(c, a, nil, out)
			applyCodexFingerprintHeaders(out, resolveCodexFingerprintIDsWithBody(c, a, c.Request.Header, nil))
			want := a.ID == right.ID
			require.Equal(t, want, profile == codexWireRelease1773)
			require.Equal(t, want, codextransport.Plan(a.ID, out, false).Rust)
			version := "0.0.0"
			if want {
				version = "0.177.3"
			}
			require.Equal(t, version, out.Get("Version"))
			require.Contains(t, out.Get("User-Agent"), "/"+version+" ")
			session := out.Get("Session-Id")
			require.NotEmpty(t, session)
			if firstSession == "" {
				firstSession = session
			}
			require.Equal(t, firstSession, session, "local rollout changes must not split upstream identity")
		}
	}
}

func TestCodex1773ProfileRequiresExactStrictContract(t *testing.T) {
	account := newCodexSynthTestAccount(17918, AccountTypeOAuth)
	// A native payload avoids depending on synthetic timestamps or tooling.
	body := map[string]any{"input": []any{map[string]any{"type": "message", "role": "developer", "content": "instruction"}}}
	opts := codexSynthOptions{Strict: true, OfficialClient: true, WireVersion: "0.177.3", WireProfile: codexWireRelease1773}
	_, err := synthesizeCodexOAuthRequest(body, account, "gpt-6-luna", opts)
	require.NoError(t, err)
	opts.WireProfile.GenerateParam = false
	_, err = synthesizeCodexOAuthRequest(body, account, "gpt-6-luna", opts)
	require.Error(t, err)
	_, verified := verifiedCodexWireProfile("0.177.3")
	require.False(t, verified, "Rust support does not upgrade the legacy auto-sync allowlist")

	descriptor, ok := openai.CodexCatalogModelForSlug("gpt-5.5")
	require.True(t, ok)
	require.Equal(t, openai.CodexCatalogInstructionsForSlug("gpt-5.5"), codexSynthesisBaseInstructions("gpt-5.5", descriptor, true, codexWireRelease1773))
	for _, lite := range []bool{false, true} {
		msg := map[string]any{"type": "message", "internal_chat_message_metadata_passthrough": map[string]any{"content_item_metadata": "synthetic"}}
		latest := map[string]any{"type": "configuration_update", "value": 2}
		req := map[string]any{"input": []any{map[string]any{"type": "configuration_update", "value": 1}, latest, msg, map[string]any{"type": "configuration_update", "value": 3}}}
		require.True(t, applyCodexWireProfileInputRules(req, codexWireRelease1773, lite))
		input := req["input"].([]any)
		require.Len(t, input, 3)
		require.Equal(t, latest, input[0])
		_, present := msg["internal_chat_message_metadata_passthrough"]
		require.Equal(t, lite, present)
	}
}
