package service

import (
	"bytes"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

// Upstream work and downstream delivery are independent replay boundaries.
// Keep only monotonic evidence and a bounded ID. A later sparse/zero
// terminal cannot erase already observed work or metered usage.
type openAIResponseReplayGuard struct {
	progressed    bool
	repairBlocked bool
	missingItemID string
}

func (g *openAIResponseReplayGuard) Observe(payload []byte, eventType string) {
	if g == nil || g.progressed {
		return
	}
	if trimmed := bytes.TrimSpace(payload); len(trimmed) == 0 || bytes.Equal(trimmed, []byte("[DONE]")) {
		return
	}
	// Malformed fragments and transport heartbeats are not evidence of model
	// work. Downstream commitment is still checked separately by each caller.
	if !gjson.ValidBytes(payload) {
		g.repairBlocked = true
		return
	}
	eventType = strings.TrimSpace(eventType)
	if eventType == "error" || eventType == "response.failed" {
		id := openAIMissingReasoningItemID(payload)
		if id == "" || (g.missingItemID != "" && g.missingItemID != id) {
			g.repairBlocked = true
		} else {
			g.missingItemID = id
		}
	}
	if eventType != "ping" && eventType != "error" && !openAIStreamEventTypeIsTerminal(eventType) &&
		(openAIStreamDataStartsClientOutput(string(payload), eventType) || openAIStreamDataStartsVisibleOutput(string(payload), eventType)) {
		g.progressed = true
		return
	}
	// A function call can be dispatched before any argument bytes arrive.
	if eventType == "response.output_item.added" {
		switch gjson.GetBytes(payload, "item.type").Str {
		case "function_call", "custom_tool_call", "computer_call", "web_search_call", "code_interpreter_call", "file_search_call", "image_generation_call", "mcp_call", "tool_search_call":
			g.repairBlocked = true
		}
	}
	escaped := bytes.Contains(payload, []byte(`\u`))
	if escaped || bytes.Contains(payload, []byte(`"usage"`)) {
		for _, path := range []string{"usage", "response.usage", "data.usage", "data.response.usage"} {
			value := gjson.GetBytes(payload, path)
			if value.Exists() && value.Type != gjson.Null {
				g.repairBlocked = true
			}
			if usage, ok := openAIUsageFromGJSON(value); ok && openAIUsageHasTokens(&usage) {
				g.progressed = true
				return
			}
		}
	}
	// Buffered terminals can contain output that was never sent as deltas.
	if escaped || bytes.Contains(payload, []byte(`"output"`)) {
		for _, path := range []string{"response.output", "output"} {
			if output := gjson.GetBytes(payload, path); output.IsArray() && len(output.Array()) > 0 {
				g.progressed = true
				return
			}
		}
	}
	if escaped || bytes.Contains(payload, []byte(`"tool_usage"`)) {
		for _, path := range []string{"response.tool_usage", "tool_usage"} {
			usage := gjson.GetBytes(payload, path)
			if usage.Exists() && usage.Type != gjson.Null {
				g.repairBlocked = true
			}
			if usage.IsObject() && len(usage.Map()) > 0 {
				g.progressed = true
				return
			}
		}
	}
}

func (g *openAIResponseReplayGuard) CanReplay(c *gin.Context) bool {
	if (g != nil && g.progressed) || GetOpsCyberPolicy(c) != nil {
		return false
	}
	return c == nil || c.Request == nil || c.Request.Context().Err() == nil
}

// Even a zero-valued usage object is settlement evidence. Keep the stricter
// boundary local to missing-history recovery.
func (g *openAIResponseReplayGuard) CanRepairMissingReasoning(c *gin.Context) bool {
	return g != nil && !g.repairBlocked && g.CanReplay(c)
}

func openAIResponseReplayGuardForSSE(body string) openAIResponseReplayGuard {
	var guard openAIResponseReplayGuard
	forEachOpenAISSEFrame(body, func(eventType string, payload []byte) {
		guard.Observe(payload, eventType)
	})
	return guard
}

// Preserve only already known usage. This does not introduce estimates or
// change pricing, and cyber-policy usage keeps its existing settlement path.
func openAICompatPartialForwardResult(c *gin.Context, resp *http.Response, usage OpenAIUsage, responseID, originalModel, billingModel, upstreamModel string, startTime time.Time) *OpenAIForwardResult {
	if !openAIUsageHasTokens(&usage) || GetOpsCyberPolicy(c) != nil {
		return nil
	}
	result := &OpenAIForwardResult{
		ResponseID: responseID, Usage: usage, Model: originalModel,
		BillingModel: billingModel, UpstreamModel: upstreamModel,
		UpstreamResponseModel:         observedUpstreamResponseModel(c),
		UpstreamResponseModelConflict: observedUpstreamResponseModelConflict(c),
		UpstreamResponseServiceTier:   observedUpstreamResponseServiceTier(c),
		Duration:                      time.Since(startTime),
	}
	if resp != nil {
		result.RequestID, result.UpstreamHeaders = resp.Header.Get("x-request-id"), resp.Header
	}
	return result
}

// Record a fixed vocabulary only. Raw transport errors can contain destination
// URLs/addresses; neither they nor response/request payloads belong here.
func recordOpenAIStreamReadFailure(c *gin.Context, account *Account, upstreamRequestID string, cause error, replayBoundary ...OpsReplayBoundary) {
	if c == nil || c.Request == nil || !shouldClassifyOpenAIUpstreamStreamReadError(cause, c.Request.Context()) {
		return
	}
	code, message := classifyOpenAIUpstreamStreamReadError(cause)
	reason := code
	var netErr net.Error
	switch {
	case errors.As(cause, &netErr) && netErr.Timeout():
		reason = "upstream_stream_read_timeout"
	case errors.Is(cause, io.ErrUnexpectedEOF):
		reason = "upstream_stream_unexpected_eof"
	case errors.Is(cause, net.ErrClosed):
		reason = "upstream_stream_connection_closed"
	}
	event := OpsUpstreamErrorEvent{
		ProxyID: opsUpstreamProxyID(account), ProxyName: opsUpstreamProxyName(account),
		Platform: PlatformOpenAI, UpstreamStatusCode: http.StatusBadGateway,
		UpstreamRequestID: strings.TrimSpace(upstreamRequestID),
		Kind:              "stream_read_error", Stage: "response_body", Reason: reason, Message: message,
	}
	if len(replayBoundary) > 0 {
		event.ReplayBoundary = &replayBoundary[0]
	}
	if account != nil {
		event.Platform, event.AccountID, event.AccountName = account.Platform, account.ID, account.Name
	}
	setOpsUpstreamError(c, http.StatusBadGateway, message, "")
	appendOpsUpstreamError(c, event)
}

// Match parseSSEUsageBytesWithType: a zero terminal must not erase metered
// progress from an earlier frame. A nonzero terminal remains authoritative.
func retainOpenAITerminalUsage(dst *OpenAIUsage, terminal OpenAIUsage) {
	if dst != nil && (openAIUsageHasTokens(&terminal) || !openAIUsageHasTokens(dst)) {
		*dst = terminal
	}
}
