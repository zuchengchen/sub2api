package openai_ws_v2

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestWSEdgeBillingOverloadInvalidUsagePreservesProgress(t *testing.T) {
	for _, usage := range []string{
		`{"input_tokens":12.5,"output_tokens":0}`,
		`{"input_tokens":true,"output_tokens":0}`,
		`{"input_tokens":"12","output_tokens":0}`,
		`{"input_tokens":-1,"output_tokens":0}`,
		`{"input_tokens":12,"output_tokens":0,"input_tokens_details":{"cached_tokens":4.5}}`,
		`{"input_tokens":12,"output_tokens":0,"output_tokens_details":{"image_tokens":"2"}}`,
	} {
		for _, initial := range []int{0, 7} {
			state := &relayState{turnUsage: Usage{InputTokens: initial}}
			failed := []byte(`{"type":"response.failed","response":{"error":{"code":"server_is_overloaded"},"usage":` + usage + `}}`)
			failures := 0
			parseUsageAndAccumulate(state, failed, "response.failed", func(string, string) { failures++ })
			require.Equal(t, 1, failures)
			require.Equal(t, Usage{InputTokens: initial}, finalizeRelayTurnUsage(state))
		}
	}
	state := &relayState{}
	parseUsageAndAccumulate(state, []byte(`{"type":"response.failed","response":{"error":{"code":"server_is_overloaded"},"usage":{"input_tokens":12}}}`), "response.failed", nil)
	require.Equal(t, Usage{InputTokens: 12}, finalizeRelayTurnUsage(state))
}
