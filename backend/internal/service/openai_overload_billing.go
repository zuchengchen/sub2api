package service

import (
	"bytes"
	"fmt"
	"net/http"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

// An attempt can cross the replay boundary before there is anything to bill.
// Keep the provider's counters separate from estimates and from delivery/TTFT.
type openAIOverloadBilling struct {
	enabled         bool
	overloaded      bool
	effectiveOutput bool
	terminal        string
	uncertain       bool
	source          string
	metered         OpenAIUsage
}

func newOpenAIOverloadBilling(account *Account) openAIOverloadBilling {
	return openAIOverloadBilling{
		enabled: account != nil && (account.Platform == PlatformOpenAI || account.UsesOpenAICodexProtocol()),
		source:  "absent",
	}
}

func (b *openAIOverloadBilling) observe(payload []byte, eventType string) {
	if !b.enabled {
		return
	}
	eventType = strings.TrimSpace(eventType)
	if !b.effectiveOutput {
		b.observeOutput(payload, eventType)
	}
	switch eventType {
	case "error", "response.failed":
		// A bare error can precede a sparse response.failed with actual usage.
		// Inspect the original envelope before any client code/status rewrite.
		b.overloaded = isOpenAIUpstreamCapacityShedEvent(payload) || (b.overloaded && eventType == "response.failed" && sparseOpenAIFailedTerminal(payload))
		if eventType == "response.failed" {
			b.terminal = "upstream_failure"
		}
		if b.overloaded {
			if hit, _, _ := detectOpenAICyberPolicy(payload); hit {
				b.overloaded = false
			}
		}
	case "response.completed", "response.done", "response.incomplete", "response.cancelled", "response.canceled":
		b.terminal = ""
		b.overloaded = false
	}

	if bytes.Contains(payload, []byte(`"usage"`)) || bytes.Contains(payload, []byte(`\u`)) {
		b.observeUsage(payload, eventType)
	}
}

// A genuinely sparse terminal inherits the bare overload. An explicit
// replacement (including message-only errors) must stand on its own; absence
// of a code alone does not establish that the two failures are identical.
func sparseOpenAIFailedTerminal(payload []byte) bool {
	if len(payload) > maxOpenAIErrorNormalizationBytes || !openAIUnambiguousJSONObject(payload) {
		return false
	}
	for _, field := range []string{"error", "response.error", "message", "code", "param", "status_code", "response.status_code"} {
		value := gjson.GetBytes(payload, field)
		if !value.Exists() || value.Type == gjson.Null {
			continue
		}
		if value.IsObject() && len(value.Map()) == 0 {
			continue
		}
		return false
	}
	return true
}

func (b *openAIOverloadBilling) observeUsage(payload []byte, eventType string) {
	var value, image gjson.Result
	if eventType == "error" || eventType == "response.failed" {
		// Only a provider envelope can report usage on an error. Do not
		// fall back to data.usage, error.usage or an echoed request.
		if !gjson.ValidBytes(payload) {
			return
		}
		value = gjson.GetBytes(payload, "usage")
		if value.Exists() && value.Type != gjson.Null {
			image = gjson.GetBytes(payload, "tool_usage.image_gen")
		} else if !gjson.GetBytes(payload, "error").IsObject() && (eventType == "response.failed" || gjson.GetBytes(payload, "response.error").IsObject()) {
			value = gjson.GetBytes(payload, "response.usage")
			image = gjson.GetBytes(payload, "response.tool_usage.image_gen")
		}
	} else {
		value, image = openAIUsageSourcesFromJSONBytes(payload)
		if !value.Exists() && b.source == "absent" {
			for _, path := range []string{"usage", "response.usage", "data.usage", "data.response.usage"} {
				if v := gjson.GetBytes(payload, path); v.Exists() && v.Type != gjson.Null {
					b.source = "invalid"
					break
				}
			}
		}
	}
	if !value.Exists() || value.Type == gjson.Null {
		return
	}
	// Validate before using gjson.Int, which also coerces strings, booleans
	// and fractions. Malformed counters cannot erase earlier valid metering.
	if !openai.UsageValid(value) || (image.IsObject() && !openai.UsageValid(image)) {
		if b.source == "absent" {
			b.source = "invalid"
		}
		return
	}
	parsed, _ := openAIUsageFromGJSON(value)
	mergeHostedImageGenToolUsage(image, &parsed)
	if openAIUsageHasTokens(&parsed) {
		b.source = "upstream"
		if openAIStreamEventTypeIsTerminal(eventType) {
			b.metered = parsed
		} else {
			mergeOpenAIUsageNonZero(&b.metered, parsed)
		}
		return
	}
	if b.source == "upstream" || b.source == "upstream_zero" {
		return
	}
	b.source = "invalid"
	// Output-only zero says nothing about input consumption. In particular
	// it cannot suppress an existing partial-output estimate by itself.
	if value.Get("total_tokens").Int() > 0 {
		return
	}
	for _, field := range []string{"input_tokens", "prompt_tokens", "total_tokens"} {
		if v := value.Get(field); v.Type == gjson.Number && v.Int() == 0 {
			b.source = "upstream_zero"
			return
		}
	}
}

func openAIStreamEffectiveOutput(payload []byte, eventType string) bool {
	switch eventType {
	case "response.output_item.added", "response.output_item.done":
		return openAIEffectiveOutputItem(gjson.GetBytes(payload, "item"))
	case "error", "response.failed", "response.completed", "response.done":
		for _, path := range []string{"response.output", "output"} {
			for _, item := range gjson.GetBytes(payload, path).Array() {
				if openAIEffectiveOutputItem(item) {
					return true
				}
			}
		}
	case "response.output_text.done", "response.reasoning_text.done", "response.reasoning_summary_text.done",
		"response.audio_transcript.done", "response.refusal.done":
		return strings.TrimSpace(gjson.GetBytes(payload, "text").Str) != "" || strings.TrimSpace(gjson.GetBytes(payload, "refusal").Str) != ""
	case "response.function_call_arguments.done", "response.custom_tool_call_input.done",
		"response.image_generation_call.partial_image", "response.content_part.added", "response.content_part.done",
		"response.reasoning_summary_part.added", "response.reasoning_summary_part.done":
		return openAIStreamDataStartsVisibleOutput(string(payload), eventType)
	default:
		if isOpenAIStreamedBillingDelta(eventType) || eventType == "response.refusal.delta" || eventType == "response.audio.delta" || eventType == "response.audio_transcript.delta" {
			return strings.TrimSpace(gjson.GetBytes(payload, "delta").Str) != ""
		}
	}
	return false
}

func openAIEffectiveOutputItem(item gjson.Result) bool {
	switch item.Get("type").Str {
	case "function_call", "custom_tool_call", "computer_call", "web_search_call", "code_interpreter_call", "file_search_call", "image_generation_call", "mcp_call", "tool_search_call":
		// Invocation may precede argument bytes and have external effects.
		return true
	case "message", "reasoning":
		if openAIResponsesMessageItemHasVisibleText(item) {
			return true
		}
		for _, path := range []string{"content", "summary"} {
			for _, part := range item.Get(path).Array() {
				if strings.TrimSpace(part.Get("text").Str) != "" || strings.TrimSpace(part.Get("transcript").Str) != "" || openAIBillingMediaPart(part) {
					return true
				}
			}
		}
	case "audio", "output_audio", "image", "output_image":
		return openAIBillingMediaPart(item)
	}
	return false
}

func (b *openAIOverloadBilling) skipEstimate() bool {
	if b.source == "upstream" || !b.enabled {
		return false
	}
	return (b.overloaded || b.confirmedInterruption()) && (b.source == "upstream_zero" || !b.effectiveOutput && !b.uncertain)
}

func (b *openAIOverloadBilling) diagnostic(estimated bool) *OpsOverloadBilling {
	if b == nil || !b.enabled || (!b.overloaded && b.terminal == "") {
		return nil
	}
	terminal := b.terminal
	if b.overloaded {
		terminal = "overload"
	}
	d := &OpsOverloadBilling{Terminal: terminal, UsageSource: b.source, Decision: "skip_estimate", EffectiveOutput: b.effectiveOutput}
	if b.source == "upstream" {
		d.Decision = "metered"
	} else if !b.skipEstimate() {
		d.Decision = "preserve_partial"
		if estimated {
			d.UsageSource = "estimated"
		}
	}
	if !b.overloaded && !b.confirmedInterruption() || b.uncertain && !b.effectiveOutput {
		d.ReviewRequired = true
		if d.Decision == "preserve_partial" {
			d.Decision = "preserve_existing"
		}
	}
	return d
}

// Keep diagnostics for every rejected attempt, including ones that may
// safely fail over. Metering and business output independently block replay.
func openAIHTTPOverloadEvidence(account *Account, body []byte) *openAIOverloadBilling {
	billing := newOpenAIOverloadBilling(account)
	if !billing.enabled || !isOpenAIUpstreamCapacityShedEvent(body) {
		return nil
	}
	if hit, _, _ := detectOpenAICyberPolicy(body); hit {
		return nil
	}
	billing.overloaded = true
	billing.observeOutput(body, "response.failed")
	if !billing.effectiveOutput {
		billing.effectiveOutput = openAIChatChoicesHaveOutput(gjson.GetBytes(body, "choices"))
	}
	billing.observeUsage(body, "response.failed")
	return &billing
}

func openAIHTTPOverloadBilling(account *Account, body []byte) *openAIOverloadBilling {
	billing := openAIHTTPOverloadEvidence(account, body)
	if billing == nil || (billing.source != "upstream" && !billing.effectiveOutput) {
		return nil
	}
	return billing
}

// Include only the last event from this attempt. An earlier overload on
// the same account must not hide a later, unrelated account failure.
func OpenAIAttemptEvents(c *gin.Context) int {
	if c == nil {
		return 0
	}
	v, _ := c.Get(OpsUpstreamErrorsKey)
	events, _ := v.([]*OpsUpstreamErrorEvent)
	return len(events)
}

func OpenAIAttemptOverloaded(c *gin.Context, start int, accountID int64) bool {
	if c == nil || start < 0 {
		return false
	}
	v, _ := c.Get(OpsUpstreamErrorsKey)
	events, _ := v.([]*OpsUpstreamErrorEvent)
	if len(events) <= start {
		return false
	}
	last := events[len(events)-1]
	return last != nil && last.AccountID == accountID && last.Billing != nil && last.Billing.Terminal == "overload"
}

// Native WS uses observed counters only. Snapshot the decision before
// MarkOpsStreamFailure freezes a copy of the upstream event list.
func (b *openAIOverloadBilling) recordWS(c *gin.Context, account *Account, requestID, responseID string, usage *OpenAIUsage) {
	if !b.overloaded || account == nil {
		return
	}
	if openAIUsageHasTokens(usage) {
		b.source = "upstream"
	}
	appendOpsUpstreamError(c, OpsUpstreamErrorEvent{
		ProxyID: opsUpstreamProxyID(account), ProxyName: opsUpstreamProxyName(account),
		Platform: account.Platform, AccountID: account.ID, AccountName: account.Name,
		UpstreamStatusCode: http.StatusServiceUnavailable, UpstreamRequestID: requestID,
		Kind: "ws_error", Message: "Upstream is overloaded", Billing: b.wsDiagnostic(responseID, usage),
	})
}

// A transport error with explicit consumption is terminal. Settle the same
// partial result as a failed SSE turn before any account/field fallback.
func (s *OpenAIGatewayService) meteredOpenAIHTTPOverload(c *gin.Context, resp *http.Response, account *Account, body []byte, model, protocol string) (*OpenAIForwardResult, error) {
	billing := openAIHTTPOverloadBilling(account, body)
	if billing == nil {
		return nil, nil
	}
	partial := openAIMeteredErrorPartialResult(c, resp, body, model, &billing.metered)
	partial.ProviderOverloaded = true
	_ = s.handleOpenAIInferenceHTTPError(c.Request.Context(), account, resp, body, model)
	body = s.redactAgentIdentitySensitiveBody(c.Request.Context(), account, body)
	msg := sanitizeUpstreamErrorMessage(strings.TrimSpace(extractUpstreamErrorMessage(body)))
	if msg == "" {
		msg = "Upstream is overloaded"
	}
	setOpsUpstreamError(c, resp.StatusCode, msg, "")
	appendOpsUpstreamError(c, OpsUpstreamErrorEvent{
		ProxyID: opsUpstreamProxyID(account), ProxyName: opsUpstreamProxyName(account),
		Platform: account.Platform, AccountID: account.ID, AccountName: account.Name,
		UpstreamStatusCode: resp.StatusCode, UpstreamRequestID: resp.Header.Get("x-request-id"),
		Kind: "http_error", Message: msg, Billing: billing.diagnostic(false),
	})
	status, typ, clientMsg, matched := applyErrorPassthroughRule(c, account.Platform, resp.StatusCode, body, resp.StatusCode, "upstream_error", "Upstream is overloaded")
	if !matched {
		status, typ, clientMsg = resp.StatusCode, "upstream_error", "Upstream is overloaded"
		if !account.ShouldHandleErrorCode(status) {
			status, clientMsg = http.StatusInternalServerError, "Upstream gateway error"
		}
	}
	MarkResponseCommitted(c)
	SetUpstreamRateLimitRetryAfter(c, resp.StatusCode, resp.Header, body, s.cfg)
	switch protocol {
	case openAIModelErrorChat:
		writeChatCompletionsCompatError(c, status, typ, clientMsg)
	case openAIModelErrorMessages:
		if !matched {
			typ = "overloaded_error"
			if status != resp.StatusCode {
				typ = "api_error"
			}
		}
		writeAnthropicCompatError(c, status, typ, clientMsg)
	default:
		writeOpenAIResponsesErrorJSON(c, status, gin.H{"error": gin.H{"type": typ, "message": clientMsg}})
	}
	return partial, fmt.Errorf("upstream overloaded: HTTP %d", resp.StatusCode)
}

// A Chat error may carry output in the same envelope. Inspect only provider
// choices, never the error message or echoed request. A role alone is empty.
func openAIRawChatEffectiveOutput(payload string) bool {
	return openAIChatChoicesHaveOutput(gjson.Get(payload, "choices"))
}

func openAIChatChoicesHaveOutput(choices gjson.Result) bool {
	for _, choice := range choices.Array() {
		if openAIChatMessageHasOutput(choice.Get("delta")) || openAIChatMessageHasOutput(choice.Get("message")) {
			return true
		}
	}
	return false
}

func openAIChatMessageHasOutput(message gjson.Result) bool {
	if !message.IsObject() {
		return false
	}
	for _, field := range []string{"content", "reasoning_content", "reasoning", "reasoning_text", "refusal", "audio.data", "audio.transcript", "function_call.name", "function_call.arguments"} {
		if strings.TrimSpace(message.Get(field).Str) != "" {
			return true
		}
	}
	for _, part := range message.Get("content").Array() {
		if openAIBillingMediaPart(part) || strings.TrimSpace(part.Get("text").Str) != "" || strings.TrimSpace(part.Get("refusal").Str) != "" {
			return true
		}
	}
	for _, image := range message.Get("images").Array() {
		if openAIBillingMediaPart(image) {
			return true
		}
	}
	for _, call := range message.Get("tool_calls").Array() {
		if call.Get("function.name").Str != "" || call.Get("function.arguments").Str != "" || call.Get("custom.name").Str != "" || call.Get("custom.input").Str != "" {
			return true
		}
	}
	return false
}
