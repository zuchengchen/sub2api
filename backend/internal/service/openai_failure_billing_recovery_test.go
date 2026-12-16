//go:build unit

package service

import (
	"context"
	"errors"
	"io"
	"net"
	"syscall"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	"github.com/stretchr/testify/require"
)

func TestBillingRecoveryChatInterrupted(t *testing.T) {
	const input = `{"type":"response.in_progress","response":{"usage":{"input_tokens":18}}}`
	const invalid = `{"type":"response.in_progress","response":{"usage":{"input_tokens":{} }}}`
	const tool = `{"type":"response.output_item.added","item":{"type":"function_call","name":"lookup","call_id":"id"}}`
	for _, tc := range []struct {
		name, frame, terminal, decision string
		err                             error
		want                            int
	}{
		{"no_output_eof", oauthReliabilityChatCreated, "upstream_truncated", "skip_estimate", nil, 0},
		{"reset", oauthReliabilityChatCreated, "upstream_reset", "skip_estimate", &net.OpError{Op: "read", Err: syscall.ECONNRESET}, 0},
		{"http2_reset", oauthReliabilityChatCreated, "upstream_reset", "skip_estimate", errors.New("stream error: stream ID 5; INTERNAL_ERROR; received from peer"), 0},
		{"timeout", oauthReliabilityChatCreated, "upstream_timeout", "skip_estimate", oauthReliabilityChatTimeoutError{}, 0},
		{"partial_text", oauthReliabilityChatText, "upstream_truncated", "preserve_partial", io.ErrUnexpectedEOF, -1},
		{"tool_execution", tool, "upstream_reset", "preserve_partial", syscall.ECONNRESET, -1},
		{"real_input", input, "upstream_truncated", "metered", io.ErrUnexpectedEOF, 18},
		{"explicit_zero", oauthReliabilityChatZeroUsage, "upstream_truncated", "skip_estimate", io.ErrUnexpectedEOF, 0},
		{"invalid_counter", invalid, "upstream_truncated", "skip_estimate", io.ErrUnexpectedEOF, 0},
		{"unknown_read_error", oauthReliabilityChatCreated, "upstream_read_error", "preserve_existing", errors.New("private reset note"), -1},
		{"canceled", oauthReliabilityChatCreated, "client_cancel", "preserve_existing", context.Canceled, -1},
	} {
		for _, async := range []bool{false, true} {
			t.Run(tc.name, func(t *testing.T) {
				h := newOAuthReliabilityChatHarness(async)
				h.c.Request = h.c.Request.WithContext(context.WithValue(h.c.Request.Context(), ctxkey.ClientRequestID, "synthetic-id"))
				result, err := h.run(oauthReliabilityChatSSE(overloadBillingProgress, tc.frame), tc.err, []byte(oauthReliabilityChatRequest))
				require.Error(t, err)
				var retry *UpstreamFailoverError
				require.NotErrorAs(t, err, &retry)
				if tc.want == 0 {
					require.Nil(t, result)
				} else {
					require.NotNil(t, result)
					if tc.want > 0 {
						require.Equal(t, tc.want, result.Usage.InputTokens)
					} else {
						require.Positive(t, result.Usage.InputTokens)
					}
				}
				var events []*OpsUpstreamErrorEvent
				if tc.terminal == "client_cancel" {
					require.Zero(t, OpenAIAttemptEvents(h.c), "client canceled without an upstream failure")
					entry := &OpsInsertErrorLogInput{StatusCode: 499}
					AttachOpenAIWSReadDiagnostic(h.c, entry)
					require.NoError(t, SanitizeOpsUpstreamErrorsForQueue(entry))
					events = oauthWSReadDiagnosticEvents(t, entry)
					require.True(t, events[0].Billing.ReviewRequired)
					require.Zero(t, events[0].UpstreamStatusCode)
				} else {
					events = oauthReplayOpsEvents(t, h.c)
				}
				require.Len(t, events, 1)
				require.NotNil(t, events[0].Billing)
				require.Equal(t, tc.decision, events[0].Billing.Decision)
				require.Equal(t, tc.terminal, events[0].Billing.Terminal)
			})
		}
	}
}

func TestBillingRecoveryMessagesOverloadDelayedUsage(t *testing.T) {
	for _, tc := range []struct {
		usage string
		count int
	}{{"", 0}, {`{"input_tokens":23}`, 23}} {
		c, _ := gatewayAuditNewContext(false)
		svc := &OpenAIGatewayService{cfg: &config.Config{}}
		result, err := svc.handleAnthropicStreamingResponse(overloadBillingResponse(overloadBillingProgress, overloadBillingError, overloadBillingFailed(tc.usage)), c, &Account{ID: 1, Platform: PlatformOpenAI, Type: AccountTypeOAuth}, "gpt-5.2", "gpt-5.2", "gpt-5.2", time.Now())
		require.Error(t, err)
		var retry *UpstreamFailoverError
		require.NotErrorAs(t, err, &retry)
		if tc.count > 0 {
			require.NotNil(t, result)
			require.Equal(t, tc.count, result.Usage.InputTokens)
		} else {
			require.Nil(t, result)
		}
		events := oauthReplayOpsEvents(t, c)
		require.Len(t, events, 1)
		require.NotNil(t, events[0].Billing)
	}
}

func TestBillingRecoveryHTTPViaWSOverloadDelayedUsage(t *testing.T) {
	for _, tc := range []struct {
		name, terminal, decision string
		input                    int
	}{
		{"late", overloadBillingFailed(`{"input_tokens":37}`), "metered", 37},
		{"bare_eof", "", "skip_estimate", 0},
		{"late_zero", overloadBillingFailed(`{"input_tokens":0,"output_tokens":0}`), "skip_estimate", 0},
		{"sparse", `{"type":"response.failed","response":{"id":"resp_synthetic","status":"failed","usage":{"input_tokens":19}}}`, "metered", 19},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := newOpenAIWSExecutionScopeTestConfig()
			cfg.Gateway.OpenAIWS.ModeRouterV2Enabled = true
			conn := &openAIWSCaptureConn{events: [][]byte{
				[]byte(oauthReliabilityChatCreated), []byte(overloadBillingProgress), []byte(overloadBillingError),
			}}
			if tc.terminal != "" {
				conn.events = append(conn.events, []byte(tc.terminal))
			}
			pool := newOpenAIWSConnPool(cfg)
			defer pool.Close()
			pool.setClientDialerForTest(&openAIWSCaptureDialer{conn: conn})
			account := newOpenAIOAuthNamespaceTestAccount()
			account.Extra["responses_websockets_v2_enabled"] = true
			account.Extra["openai_oauth_responses_websockets_v2_mode"] = OpenAIWSIngressModeCtxPool
			upstream := &httpUpstreamRecorder{}
			svc := &OpenAIGatewayService{cfg: cfg, openaiWSPool: pool, httpUpstream: upstream, toolCorrector: NewCodexToolCorrector(), tiboRouteDisabled: true}
			c, _ := newOpenAIUpstreamErrorTestContext(t)
			result, err := svc.Forward(t.Context(), c, account, []byte(`{"model":"gpt-5.2","stream":true,"input":"synthetic"}`))
			require.Error(t, err)
			require.Empty(t, upstream.requests)
			require.NotNil(t, result)
			require.Equal(t, tc.input, result.Usage.InputTokens)
			require.Equal(t, tc.input == 0, result.SkipFailureBilling)
			require.True(t, result.ProviderOverloaded)
			events := oauthReplayOpsEvents(t, c)
			require.NotNil(t, events[len(events)-1].Billing)
			d := events[len(events)-1].Billing
			require.Equal(t, tc.decision, d.Decision)
			require.Equal(t, "overload", d.Terminal)
			require.Equal(t, BillingRequestIDSHA256("resp_synthetic"), d.UsageRequestIDSHA256)
		})
	}
}

func TestBillingRecoveryEffectiveOutputAndReview(t *testing.T) {
	for _, tc := range []struct {
		name, terminal string
		overload       bool
	}{
		{"sparse", `{"type":"response.failed","response":{"status":"failed"}}`, true},
		{"explicit_other_reason", `{"type":"response.failed","response":{"status":"failed","error":{"message":"Unsupported input"}}}`, false},
		{"invalid_error", `{"type":"response.failed","response":{"error":"invalid"}}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newOpenAIOverloadBilling(&Account{Platform: PlatformOpenAI})
			b.observe([]byte(overloadBillingError), "error")
			b.observe([]byte(tc.terminal), "response.failed")
			require.Equal(t, tc.overload, b.overloaded)
			require.Equal(t, tc.overload, b.skipEstimate())
			require.Equal(t, !tc.overload, b.diagnostic(false).ReviewRequired)
		})
	}
	for _, tc := range []struct {
		event, payload    string
		effective, review bool
	}{
		{"response.output_text.delta", `{"delta":" "}`, false, false},
		{"response.reasoning_text.delta", `{"delta":"reason"}`, true, false},
		{"response.output_audio.delta", `{"delta":"audio"}`, true, false},
		{"response.image_generation_call.generating", `{}`, true, false},
		{"response.image_generation_call.partial_image", `{"partial_image_b64":"synthetic"}`, true, false},
		{"response.web_search_call.searching", `{}`, true, false},
		{"response.output_item.added", `{"item":{"type":"unrecognized_output"}}`, false, true},
		{"response.output_text.delta", `{"delta":{"invalid":true}}`, false, true},
		{"response.created", `{"response":{"usage":{"output_tokens":0,"input_tokens":12}}}`, false, false},
	} {
		t.Run(tc.event, func(t *testing.T) {
			b := newOpenAIOverloadBilling(&Account{Platform: PlatformOpenAI})
			b.observe([]byte(tc.payload), tc.event)
			b.classifyReadFailure(nil, io.ErrUnexpectedEOF, false)
			d := b.diagnostic(false)
			require.NotNil(t, d)
			require.Equal(t, tc.effective, d.EffectiveOutput)
			require.Equal(t, tc.review, d.ReviewRequired)
			require.Equal(t, !tc.effective && !tc.review && b.source != "upstream", b.skipEstimate())
		})
	}
}

func TestBillingRecoveryAuditTurnIsolation(t *testing.T) {
	c, _ := gatewayAuditNewContext(false)
	account := &Account{ID: 7, Platform: PlatformOpenAI}
	c.Request = c.Request.WithContext(context.WithValue(c.Request.Context(), ctxkey.ClientRequestID, "synthetic-ingress"))
	BeginOpsStreamTurn(c, 2)
	b := newOpenAIOverloadBilling(account)
	b.observe([]byte(overloadBillingError), "error")
	b.recordWS(c, account, "handshake", "resp_synthetic", &OpenAIUsage{InputTokens: 17})
	events := oauthReplayOpsEvents(t, c)
	require.Len(t, events, 1)
	d := events[0].Billing
	require.NotNil(t, d)
	require.Equal(t, BillingRequestIDSHA256("resp_synthetic"), d.UsageRequestIDSHA256)
	require.NotEqual(t, BillingRequestIDSHA256("client:synthetic-ingress"), d.UsageRequestIDSHA256)
	require.Equal(t, "metered", d.Decision)
	require.Equal(t, 2, d.Turn)
	require.Equal(t, "partial", d.Outcome)
	for _, bad := range []string{"synthetic-ingress", "invalid!", "abc"} {
		invalid := *d
		invalid.UsageRequestIDSHA256 = bad
		require.Nil(t, cloneOpsOverloadBilling(&invalid))
	}
	BeginOpsStreamTurn(c, 3)
	next := newOpenAIOverloadBilling(account)
	next.observe([]byte(overloadBillingError), "error")
	next.recordWS(c, account, "handshake", "", nil)
	events = oauthReplayOpsEvents(t, c)
	require.Len(t, events, 1)
	require.Equal(t, 3, events[0].Billing.Turn)
	require.Empty(t, events[0].Billing.UsageRequestIDSHA256)
	require.Equal(t, "not_submitted", events[0].Billing.Outcome)
	require.Equal(t, 2, d.Turn)
	require.NotEmpty(t, d.UsageRequestIDSHA256)
}

func TestBillingRecoveryResponsesInterrupted(t *testing.T) {
	for _, passthrough := range []bool{false, true} {
		for _, tc := range []struct {
			name, frame, source string
			want                int
		}{
			{"empty", oauthReliabilityChatCreated, "absent", 0},
			{"zero", oauthReliabilityChatZeroUsage, "upstream_zero", 0},
			{"real_input", `{"type":"response.in_progress","response":{"usage":{"input_tokens":7}}}`, "upstream", 7},
			{"invalid", `{"type":"response.in_progress","response":{"usage":{"input_tokens":"8"}}}`, "invalid", 0},
		} {
			t.Run(tc.name, func(t *testing.T) {
				upstream := &httpUpstreamRecorder{resp: overloadBillingResponse(overloadBillingProgress, tc.frame)}
				svc := newOpenAIImageGenerationControlTestService(upstream)
				c, _ := newOpenAIImageGenerationControlTestContext(true, "synthetic")
				account := newOpenAIImageGenerationControlTestAccount()
				account.Extra = map[string]any{"openai_passthrough": passthrough}
				result, err := svc.Forward(c.Request.Context(), c, account, []byte(`{"model":"gpt-5.5","stream":true,"input":"synthetic request"}`))
				require.Error(t, err)
				require.Len(t, upstream.requests, 1)
				var retry *UpstreamFailoverError
				require.NotErrorAs(t, err, &retry)
				if tc.want == 0 {
					require.Nil(t, result)
				} else {
					require.NotNil(t, result)
					require.Equal(t, tc.want, result.Usage.InputTokens)
				}
				events := oauthReplayOpsEvents(t, c)
				require.NotEmpty(t, events)
				d := events[len(events)-1].Billing
				require.NotNil(t, d)
				require.Equal(t, "upstream_truncated", d.Terminal)
				require.Equal(t, tc.source, d.UsageSource)
			})
		}
	}
}

func TestBillingRecoveryChatAttemptKeys(t *testing.T) {
	const id = "synthetic-client"
	for _, tc := range []struct {
		name, frame, expected string
		retry                 bool
	}{
		{"failover", oauthReliabilityChatCreated, "not_submitted", true},
		{"disconnected", overloadBillingProgress, "not_submitted", false},
		{"used", oauthReliabilityChatUsage, "partial", false},
		{"unknown", `{"type":"response.output_item.added","item":{"type":"unrecognized_output"}}`, "partial", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newOAuthReliabilityChatHarness(false)
			h.c.Request = h.c.Request.WithContext(context.WithValue(h.c.Request.Context(), ctxkey.ClientRequestID, id))
			wire := oauthReliabilityChatSSE(tc.frame)
			if tc.name == "unknown" {
				wire = oauthReliabilityChatSSE(overloadBillingProgress, tc.frame)
			}
			_, err := h.run(wire, io.ErrUnexpectedEOF, []byte(oauthReliabilityChatRequest))
			require.Error(t, err)
			var retry *UpstreamFailoverError
			require.Equal(t, tc.retry, errors.As(err, &retry))
			events := oauthReplayOpsEvents(t, h.c)
			require.Len(t, events, 1)
			entry := &OpsInsertErrorLogInput{UpstreamErrors: events}
			require.NoError(t, SanitizeOpsUpstreamErrorsForQueue(entry))
			require.NotNil(t, entry.UpstreamErrorsJSON)
			require.NotContains(t, *entry.UpstreamErrorsJSON, id)
			restored, err := ParseOpsUpstreamErrors(*entry.UpstreamErrorsJSON)
			require.NoError(t, err)
			require.Len(t, restored, 1)
			d := restored[0].Billing
			require.NotNil(t, d)
			require.Equal(t, 1, d.Turn)
			require.Equal(t, 1, d.Attempt)
			require.Equal(t, tc.expected, d.Outcome)
			require.Equal(t, tc.name == "unknown", d.ReviewRequired)
			if tc.retry {
				require.Empty(t, d.UsageRequestIDSHA256)
			} else {
				require.Equal(t, BillingRequestIDSHA256("client:"+id), d.UsageRequestIDSHA256)
			}
		})
	}
}

func TestBillingMeteredWSMissingResponseIDUsesOnlyAdmittedTurn(t *testing.T) {
	c, _ := gatewayAuditNewContext(false)
	SetOpenAIClientTransport(c, OpenAIClientTransportWS)
	ctx := context.WithValue(c.Request.Context(), ctxkey.ClientRequestID, "synthetic-connection")
	c.Request = c.Request.WithContext(ctx)
	result := &OpenAIForwardResult{OpenAIWSMode: true, Usage: OpenAIUsage{InputTokens: 13}}
	first := OpenAIWSTurnForSettlement(ctx, 1, result)
	require.NotEmpty(t, first.RequestID)
	require.LessOrEqual(t, len(first.RequestID), 64)
	require.Empty(t, result.RequestID)
	require.Equal(t, first.RequestID, OpenAIWSTurnForSettlement(ctx, 1, result).RequestID)
	second := OpenAIWSTurnForSettlement(ctx, 2, result)
	require.NotEqual(t, first.RequestID, second.RequestID)
	require.Same(t, second, OpenAIWSTurnForSettlement(ctx, 3, second))
	BeginOpsStreamTurn(c, 2)
	d := wsBillingDiagnostic(&OpsOverloadBilling{UsageSource: "upstream", Decision: "metered", Terminal: "upstream_failure"}, "", true)
	decorateOpsBilling(c, d, 1, false)
	require.Equal(t, BillingRequestIDSHA256(second.RequestID), d.UsageRequestIDSHA256)
	require.Same(t, result, OpenAIWSTurnForSettlement(t.Context(), 2, result))
	require.Same(t, result, OpenAIWSTurnForSettlement(ctx, 0, result))
	result.EstimatedUsage = true
	require.Same(t, result, OpenAIWSTurnForSettlement(ctx, 2, result))
	result.EstimatedUsage = false
	result.RequestID = "resp_actual"
	require.Same(t, result, OpenAIWSTurnForSettlement(ctx, 2, result))
}
