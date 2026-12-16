//go:build unit

package service

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func runWSHTTPBridgeSettlement(t *testing.T, status int, body io.Reader, writeErr error) (*OpenAIForwardResult, error, []string, []*OpsUpstreamErrorEvent) {
	t.Helper()
	contentType := "text/event-stream"
	if status >= 400 {
		contentType = "application/json"
	}
	upstream := &httpUpstreamSequenceRecorder{responses: []*http.Response{{
		StatusCode: status,
		Header:     http.Header{"Content-Type": {contentType}, "X-Request-Id": {"synthetic-bridge"}},
		Body:       io.NopCloser(body),
	}}}
	svc := newOpenAIRejectedFieldTestService(nil)
	svc.httpUpstream = upstream
	request := []byte(`{"type":"response.create","model":"gpt-5.6-sol","input":"synthetic request"}`)
	c, _ := oauthReliabilityContractContext("/v1/responses", request)
	var writes []string
	result, err := svc.proxyOpenAIWSHTTPBridgeTurn(c.Request.Context(), c, newOpenAIOAuthNamespaceTestAccount(), "synthetic-token", request, len(request), "gpt-5.6-sol", "", "", "", "", 1, nil, func(message []byte) error {
		writes = append(writes, gjson.GetBytes(message, "type").String())
		return writeErr
	})
	require.Equal(t, 1, upstream.callCount)
	var events []*OpsUpstreamErrorEvent
	if _, ok := c.Get(OpsUpstreamErrorsKey); ok {
		events = oauthReplayOpsEvents(t, c)
	}
	return result, err, writes, events
}

func TestWSHTTPBridgeBillingWriteTimeout(t *testing.T) {
	const prior = `data: {"type":"response.in_progress","response":{"id":"resp_prior","usage":{"input_tokens":7}}}` + "\n\n"
	for _, tc := range []struct {
		name, body, firstWrite, terminal string
		tokens                           int
		overload                         bool
	}{
		{"failed", `data: {"type":"response.failed","response":{"error":{"code":"server_is_overloaded"},"usage":{"input_tokens":7}}}`, "response.failed", "response.failed", 7, true},
		{"completed", `data: {"type":"response.completed","response":{"id":"resp_done","usage":{"input_tokens":8}}}`, "response.completed", "response.completed", 8, false},
		{"prior", prior + `data: {"type":"keepalive"}`, "keepalive", "", 7, false},
		{"unmetered", `data: {"type":"keepalive"}`, "keepalive", "", 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result, err, writes, events := runWSHTTPBridgeSettlement(t, http.StatusOK, strings.NewReader(tc.body+"\n\n"), context.DeadlineExceeded)
			require.ErrorIs(t, err, context.DeadlineExceeded)
			require.False(t, isOpenAIWSIngressTurnRetryable(err))
			var retry *UpstreamFailoverError
			require.False(t, errors.As(err, &retry))
			require.Equal(t, []string{tc.firstWrite}, writes)
			if tc.tokens == 0 {
				require.Nil(t, result)
				return
			}
			require.NotNil(t, result)
			require.NotEmpty(t, result.RequestID)
			require.Equal(t, OpenAIUsage{InputTokens: tc.tokens}, result.Usage)
			require.Equal(t, tc.terminal, result.UpstreamTerminalEvent)
			require.Equal(t, tc.overload, result.ProviderOverloaded)
			if tc.overload {
				require.Len(t, events, 1)
				require.Equal(t, &OpsOverloadBilling{Terminal: "overload", UsageSource: "upstream", Decision: "metered", Outcome: "partial", UsageRequestIDSHA256: BillingRequestIDSHA256(result.RequestID), Turn: 1, Attempt: 1}, events[0].Billing)
			}
		})
	}
}

func TestWSHTTPBridgeBillingStagingLimit(t *testing.T) {
	// Many legal, bounded frames overflow only the aggregate pre-output limit.
	const size = 32 << 10
	frame := `data: {"type":"response.metadata","metadata":{"synthetic":"` + strings.Repeat("x", size) + `"}}` + "\n\n"
	flood := strings.Repeat(frame, openAIFirstOutputStageMaxBytes/size+1)
	for _, tc := range []struct {
		name, prefix string
		tokens       int
		retry        bool
	}{
		{"metadata", `data: {"type":"response.created","response":{"id":"resp_stage"}}`, 0, true},
		{"metered", `data: {"type":"response.in_progress","response":{"id":"resp_stage","usage":{"input_tokens":9}}}`, 9, false},
		{"tool", `data: {"type":"response.in_progress","response":{"id":"resp_stage","output":[{"type":"function_call","call_id":"call_1","arguments":"{}"}]}}`, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stream := io.MultiReader(strings.NewReader(tc.prefix+"\n\n"), strings.NewReader(flood))
			result, err, writes, _ := runWSHTTPBridgeSettlement(t, http.StatusOK, stream, nil)
			require.Error(t, err)
			require.Empty(t, writes)
			var retry *UpstreamFailoverError
			require.Equal(t, tc.retry, errors.As(err, &retry))
			if !tc.retry {
				require.ErrorContains(t, err, "first-output staging limit exceeded")
			}
			if tc.tokens == 0 {
				require.Nil(t, result)
				return
			}
			require.NotNil(t, result)
			require.Equal(t, "resp_stage", result.RequestID)
			require.Equal(t, OpenAIUsage{InputTokens: tc.tokens}, result.Usage)
			require.False(t, result.ProviderOverloaded)
		})
	}
}

func TestWSHTTPBridgeBillingOverloadAudit(t *testing.T) {
	const bare = `data: {"type":"error","code":"server_is_overloaded","message":"Our servers are currently overloaded."}` + "\n\n"
	const prior = `data: {"type":"response.in_progress","response":{"id":"resp_prior","usage":{"input_tokens":7}}}` + "\n\n"
	for _, tc := range []struct {
		name, body, terminal string
		wantErr              bool
	}{
		{"bare_eof", prior + bare, "response.failed", true},
		{"paired", bare + `data: {"type":"response.failed","response":{"id":"resp_failed","usage":{"input_tokens":7}}}`, "response.failed", false},
		{"success_supersedes_bare", bare + `data: {"type":"response.completed","response":{"id":"resp_done","usage":{"input_tokens":7}}}`, "response.completed", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result, err, writes, events := runWSHTTPBridgeSettlement(t, http.StatusOK, strings.NewReader(tc.body+"\n\n"), nil)
			if tc.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			var retry *UpstreamFailoverError
			require.False(t, errors.As(err, &retry))
			require.NotNil(t, result)
			require.Equal(t, OpenAIUsage{InputTokens: 7}, result.Usage)
			require.Equal(t, tc.terminal, result.UpstreamTerminalEvent)
			require.NotEmpty(t, writes)
			require.Equal(t, tc.terminal, writes[len(writes)-1])
			require.Equal(t, tc.terminal == "response.failed", result.ProviderOverloaded)
			if result.ProviderOverloaded {
				require.Len(t, events, 1)
				require.Equal(t, &OpsOverloadBilling{Terminal: "overload", UsageSource: "upstream", Decision: "metered", Outcome: "partial", UsageRequestIDSHA256: BillingRequestIDSHA256(result.RequestID), Turn: 1, Attempt: 1}, events[0].Billing)
			} else {
				require.Empty(t, events)
			}
		})
	}
}

func TestWSHTTPBridgeBilling503ExecutionEvidence(t *testing.T) {
	const rejection = `{"error":{"code":"server_is_overloaded","message":"Our servers are currently overloaded."}`
	for _, tc := range []struct {
		name, extra    string
		retry, metered bool
	}{
		{"absent", "", true, false},
		{"tool", `,"response":{"id":"resp_tool","output":[{"type":"function_call","call_id":"call_1","arguments":"{}"}]}`, false, false},
		{"metered", `,"usage":{"input_tokens":7}`, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result, err, writes, events := runWSHTTPBridgeSettlement(t, http.StatusServiceUnavailable, strings.NewReader(rejection+tc.extra+"}"), nil)
			require.Error(t, err)
			var retry *UpstreamFailoverError
			require.Equal(t, tc.retry, errors.As(err, &retry))
			require.Len(t, events, 1)
			require.NotNil(t, events[0].Billing)
			if tc.retry {
				require.Nil(t, result)
				require.Empty(t, writes)
				return
			}
			require.Equal(t, []string{"response.failed"}, writes)
			if tc.metered {
				require.NotNil(t, result)
				require.True(t, result.ProviderOverloaded)
				require.Equal(t, OpenAIUsage{InputTokens: 7}, result.Usage)
			} else {
				require.Nil(t, result)
				require.True(t, events[0].Billing.EffectiveOutput)
				require.Equal(t, "absent", events[0].Billing.UsageSource)
			}
		})
	}
}
