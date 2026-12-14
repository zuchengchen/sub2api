//go:build unit

package service

import (
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestOpenAIWSEdgeFirstOutputIgnoresStructuralProgress(t *testing.T) {
	before := SnapshotOpenAIWSRecovery()
	for _, event := range []struct{ name, body string }{
		{"response.created", `{"response":{"id":"r"}}`},
		{"response.output_item.added", `{"item":{"type":"function_call","id":"c"}}`},
		{"response.output_text.delta", `{"delta":""}`},
		{"error", `{"error":{"message":"private"}}`},
		{"response.completed", `{"response":{"output":[]}}`},
	} {
		require.False(t, observeOpenAIWSFirstOutput(event.name, []byte(event.body), time.Millisecond))
	}
	require.True(t, observeOpenAIWSFirstOutput("response.output_text.delta", []byte(`{"delta":"hi"}`), 12*time.Millisecond))
	require.True(t, observeOpenAIWSFirstOutput("response.completed", []byte(`{"response":{"output":[{"type":"message","content":[{"text":"hello"}]}]}}`), 31*time.Millisecond))
	recordOpenAIWSRecoveryEvent("unknown")
	after := SnapshotOpenAIWSRecovery()
	require.NotContains(t, after, "unknown")
	require.Equal(t, uint64(2), after["output_turns"]-before["output_turns"])
	require.Equal(t, uint64(43), after["first_output_ms"]-before["first_output_ms"])
}

func TestOpenAIOverloadPassthroughReplayBoundary(t *testing.T) {
	account := &Account{ID: 1, Platform: PlatformOpenAI, Type: AccountTypeOAuth}
	const reason = `"error":{"code":"server_is_overloaded","message":"Our servers are currently overloaded."}`
	for _, tc := range []struct {
		body  string
		retry bool
	}{
		{`{` + reason + `}`, true},
		{`{"error":{"message":"unknown"}}`, false},
		{`{` + reason + `,"usage":{"input_tokens":37,"output_tokens":0}}`, false},
		{`{` + reason + `,"usage":{"input_tokens":0,"output_tokens":0}}`, false},
		{`{` + reason + `,"usage":"invalid"}`, false},
		{`{` + reason + `,"response":{"output":[{"type":"function_call"}]}}`, false},
		{`{` + reason + `,"tool_usage":{"image_gen":{}}}`, false},
		{`Our servers are currently overloaded. Please try again later.`, false},
	} {
		require.Equal(t, tc.retry, shouldFailoverOpenAIPassthroughResponse(account, http.StatusServiceUnavailable, []byte(tc.body)), tc.body)
	}
}
