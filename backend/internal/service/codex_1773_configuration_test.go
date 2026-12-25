//go:build unit

package service

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCodex1773ConfigurationUpdatesRespectCatalog(t *testing.T) {
	for _, tc := range []struct {
		name, model, effort, extra string
		previous, omit             bool
	}{
		{"explicitly-unsupported", "gpt-5.6-sol", "high", "", false, true},
		{"absent-capability", "gpt-6-luna", "high", "", false, true},
		{"supported", "gpt-6.3-astra", "high", "", false, false},
		{"unknown", "unknown-model", "high", "", false, false},
		{"different-effort", "gpt-6-luna", "low", "", false, false},
		{"other-fields", "gpt-6-luna", "high", "keep", false, false},
		{"continuation", "gpt-6-luna", "high", "", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			item := map[string]any{"type": "configuration_update", "reasoning": map[string]any{"effort": tc.effort}}
			if tc.extra != "" {
				item["text"] = tc.extra
			}
			saved := []any{json.RawMessage(`{"type":"configuration_update","reasoning":{"effort":"high"}}`), map[string]any{"type": "message", "role": "user", "content": "hi"}, item}
			req := map[string]any{"model": tc.model, "input": saved, "reasoning": map[string]any{"effort": "high"}}
			if tc.previous {
				req["previous_response_id"] = "resp_test"
			}
			require.Equal(t, tc.omit, omitCodexRedundantUpdates(req))
			require.Len(t, saved, 3)
			require.Equal(t, item, saved[2])
			if tc.omit {
				require.Equal(t, []any{saved[1]}, req["input"])
			} else {
				require.Equal(t, saved, req["input"])
			}
			require.Equal(t, "high", req["reasoning"].(map[string]any)["effort"])
		})
	}
}

func TestCodex1773UpdatesOnlyInReleaseRequestCopy(t *testing.T) {
	for _, tc := range []struct {
		name                      string
		profile                   *codexWireProfile
		compact, warmup, ws, keep bool
	}{
		{"release", &codexPinnedWireProfile, false, false, false, false},
		{"legacy", &codexWireProfileStable, false, false, false, true},
		{"compact", &codexPinnedWireProfile, true, false, false, true},
		{"warmup", &codexPinnedWireProfile, false, true, false, true},
		{"ws", &codexPinnedWireProfile, false, false, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := map[string]any{
				"model":     "gpt-6-luna",
				"reasoning": map[string]any{"effort": "high"},
				"input": []any{
					map[string]any{"type": "configuration_update", "reasoning": map[string]any{"effort": "high"}},
					map[string]any{"type": "message", "role": "user", "content": "hi"},
				},
			}
			if tc.warmup {
				body["generate"] = false
			}
			if tc.ws {
				body["type"] = "response.create"
			}
			applyCodexOAuthTransformWithOptions(body, codexOAuthTransformOptions{WireProfile: tc.profile, IsCompact: tc.compact})
			present := false
			for _, item := range body["input"].([]any) {
				obj, ok := decodeCodexSynthItem(item)
				if ok && obj["type"] == responsesConfigurationUpdate {
					present = true
				}
			}
			require.Equal(t, tc.keep, present)
		})
	}
}
