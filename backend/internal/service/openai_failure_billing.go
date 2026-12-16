package service

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"io"
	"net"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"golang.org/x/net/http2"
)

func validBillingDigest(digest string) bool {
	if digest == "" {
		return true
	}
	if len(digest) != 64 {
		return false
	}
	for _, c := range digest {
		if !(c >= 'a' && c <= 'f' || c >= '0' && c <= '9') {
			return false
		}
	}
	return true
}

// BillingRequestIDSHA256 is the one-way join key for usage_logs, the billing
// outbox and dedup. Always join on the API key ID as well. A digest on a
// skipped attempt is a reconciliation aid, not evidence of a debit.
func BillingRequestIDSHA256(id string) string {
	id = strings.TrimSpace(id)
	if id == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(id))
	return hex.EncodeToString(sum[:])
}

func decorateOpsBilling(c *gin.Context, d *OpsOverloadBilling, attempt int, retry bool) {
	if d == nil || c == nil || c.Request == nil {
		return
	}
	ctx := c.Request.Context()
	clientID, _ := ctx.Value(ctxkey.ClientRequestID).(string)
	localID, _ := ctx.Value(ctxkey.RequestID).(string)
	turn := c.GetInt(OpsStreamTurnKey)
	if clientID == "" && localID == "" && turn <= 0 && d.UsageRequestIDSHA256 == "" && d.Outcome == "" {
		return
	}
	d.Turn = max(turn, 1)
	d.Attempt = OpenAIRecoveryAttempt(ctx)
	if d.Attempt <= 0 {
		d.Attempt = attempt
	}
	if d.UsageRequestIDSHA256 == "" && (clientID != "" || localID != "") && GetOpenAIClientTransport(c) != OpenAIClientTransportWS && d.Outcome == "" {
		d.UsageRequestIDSHA256 = BillingRequestIDSHA256(resolveUsageBillingRequestID(ctx, ""))
	}
	if d.UsageRequestIDSHA256 == "" && d.Outcome == "partial" && d.UsageSource == "upstream" {
		if GetOpenAIClientTransport(c) == OpenAIClientTransportWS {
			d.UsageRequestIDSHA256 = BillingRequestIDSHA256(meteredWSTurnID(clientID, turn))
		} else if clientID != "" || localID != "" {
			d.UsageRequestIDSHA256 = BillingRequestIDSHA256(resolveUsageBillingRequestID(ctx, ""))
		}
	}
	if retry {
		// A recovered HTTP request shares a downstream ID with the later
		// successful attempt. Never associate that debit with an earlier failure.
		d.Outcome = "not_submitted"
		d.UsageRequestIDSHA256 = ""
	} else if d.Outcome == "" {
		switch {
		case d.Decision == "skip_estimate":
			d.Outcome = "not_submitted"
		case d.UsageSource == "upstream" || d.UsageSource == "estimated":
			d.Outcome = "partial"
		default:
			d.Outcome = "unknown"
		}
	}
}

// WS usage IDs are per response. Never substitute a socket handshake ID,
// a client-visible synthetic failure ID or a previous turn's request ID.
func wsBillingDiagnostic(d *OpsOverloadBilling, responseID string, metered bool) *OpsOverloadBilling {
	if d == nil {
		return nil
	}
	d.UsageRequestIDSHA256 = BillingRequestIDSHA256(responseID)
	if metered {
		d.Outcome = "partial"
		if d.UsageRequestIDSHA256 == "" {
			d.ReviewRequired = true
		}
	} else if d.Decision == "skip_estimate" {
		d.Outcome = "not_submitted"
	} else {
		d.Outcome = "unknown"
	}
	return d
}

func (b *openAIOverloadBilling) confirmedInterruption() bool {
	switch b.terminal {
	case "upstream_truncated", "upstream_reset", "upstream_timeout":
		return true
	}
	return false
}

// net/http does not export its HTTP/2 stream error type. Accept only a
// peer-originated RST_STREAM or the exact transport-level GOAWAY error.
// A generic HTTP/2 read failure alone is not evidence of a remote reset.
func isPeerHTTP2Reset(cause error) bool {
	var goAway http2.GoAwayError
	if errors.As(cause, &goAway) {
		return true
	}
	for err := cause; err != nil; err = errors.Unwrap(err) {
		message, ok := strings.CutPrefix(err.Error(), "stream error: stream ID ")
		if !ok {
			continue
		}
		parts := strings.Split(message, "; ")
		if len(parts) != 3 || parts[2] != "received from peer" || parts[1] == "" {
			continue
		}
		if n, err := strconv.ParseUint(parts[0], 10, 31); err == nil && n > 0 {
			return true
		}
	}
	return false
}

// classifyReadFailure is called only by the reader of an incomplete upstream
// stream. Do not infer cancellation or resets from an arbitrary error message.
func (b *openAIOverloadBilling) classifyReadFailure(c *gin.Context, cause error, clientDisconnected bool) {
	if !b.enabled || b.overloaded {
		return
	}
	var netErr net.Error
	switch {
	case clientDisconnected || c != nil && c.Request != nil && c.Request.Context().Err() != nil || errors.Is(cause, context.Canceled):
		b.terminal = "client_cancel"
	case errors.Is(cause, ErrOpenAIUpstreamStreamTruncated), errors.Is(cause, io.ErrUnexpectedEOF), errors.Is(cause, io.EOF):
		b.terminal = "upstream_truncated"
	case errors.Is(cause, syscall.ECONNRESET), errors.Is(cause, syscall.ECONNABORTED), isPeerHTTP2Reset(cause):
		b.terminal = "upstream_reset"
	case errors.Is(cause, errOpenAIWSPassthroughFirstOutputTimeout), errors.Is(cause, errOpenAIWSPassthroughActiveTurnTimeout), errors.As(cause, &netErr) && netErr.Timeout():
		b.terminal = "upstream_timeout"
	default:
		b.terminal = "upstream_read_error"
	}
}

func openAIBillingMediaPart(part gjson.Result) bool {
	switch part.Get("type").Str {
	case "image", "output_image", "image_url", "audio", "output_audio":
		for _, field := range []string{"data", "audio.data", "transcript", "image_url.url", "image_url", "b64_json", "url"} {
			if strings.TrimSpace(part.Get(field).Str) != "" {
				return true
			}
		}
	}
	return false
}

func (b *openAIOverloadBilling) observeOutput(payload []byte, eventType string) {
	if openAIStreamEffectiveOutput(payload, eventType) {
		b.effectiveOutput = true
		return
	}
	// Malformed or unsupported output fragments make a negative assessment
	// unsafe. A valid tool invocation is work even without visible text.
	switch eventType {
	case "response.output_item.added", "response.output_item.done":
		item := gjson.GetBytes(payload, "item")
		switch item.Get("type").Str {
		case "message", "reasoning":
		default:
			b.uncertain = true
		}
	case "response.web_search_call.searching", "response.web_search_call.completed",
		"response.code_interpreter_call.interpreting", "response.code_interpreter_call.completed",
		"response.file_search_call.searching", "response.file_search_call.completed",
		"response.mcp_call.in_progress", "response.mcp_call.completed",
		"response.image_generation_call.generating", "response.image_generation_call.completed":
		b.effectiveOutput = true
	case "response.content_part.added", "response.content_part.done":
		b.effectiveOutput = openAIBillingMediaPart(gjson.GetBytes(payload, "part"))
	case "response.output_audio.delta", "response.output_audio_transcript.delta":
		b.effectiveOutput = strings.TrimSpace(gjson.GetBytes(payload, "delta").Str) != ""
	default:
		if strings.HasSuffix(eventType, ".delta") {
			v := gjson.GetBytes(payload, "delta")
			if v.Type != gjson.String || strings.TrimSpace(v.Str) != "" {
				b.uncertain = true
			}
		}
	}
	if eventType != "error" && (eventType == "response.in_progress" || eventType == "response.created" || eventType == "response.failed") {
		for _, path := range []string{"response.tool_usage.web_search.calls", "tool_usage.web_search.calls"} {
			if v := gjson.GetBytes(payload, path); v.Type == gjson.Number && v.Int() > 0 {
				b.effectiveOutput = true
			}
		}
	}
}

// Attach evidence only to events from this attempt. Do not borrow a previous
// account's error, or change its status or the independently decided replay.
func auditOpenAIReadFailure(c *gin.Context, account *Account, start int, upstreamID string, d *OpsOverloadBilling) {
	if c == nil || account == nil || d == nil || start < 0 {
		return
	}
	v, _ := c.Get(OpsUpstreamErrorsKey)
	events, _ := v.([]*OpsUpstreamErrorEvent)
	if len(events) > start {
		last := events[len(events)-1]
		if last != nil && last.AccountID == account.ID && (last.UpstreamRequestID == "" || upstreamID == "" || last.UpstreamRequestID == upstreamID) {
			if last.Billing == nil {
				snapshot := *last
				snapshot.Billing = cloneOpsOverloadBilling(d)
				decorateOpsBilling(c, snapshot.Billing, len(events), last.Kind == "failover")
				events[len(events)-1] = &snapshot
				c.Set(OpsUpstreamErrorsKey, events)
			}
			return
		}
	}
	event := OpsUpstreamErrorEvent{Platform: account.Platform, AccountID: account.ID, AccountName: account.Name,
		ProxyID: opsUpstreamProxyID(account), ProxyName: opsUpstreamProxyName(account), UpstreamRequestID: upstreamID,
		Kind: "stream_read_error", Stage: "response_body", Reason: d.Terminal, Billing: d, Message: "Upstream response stream was interrupted"}
	if d.Terminal == "client_cancel" {
		// Never turn a downstream cancellation into an upstream failure,
		// rate-limit action or recovered-attempt Ops row. Attach only to an
		// independently accepted error record once its status is final.
		decorateOpsBilling(c, d, len(events)+1, false)
		c.Set(openAIClientCancelBillingKey, &OpsUpstreamErrorEvent{AtUnixMs: time.Now().UnixMilli(), Platform: account.Platform, AccountID: account.ID, Kind: "client_cancel", Stage: "response_body", Reason: "client_cancel", Billing: cloneOpsOverloadBilling(d)})
		return
	}
	appendOpsUpstreamError(c, event)
}

// Defer the audit until the forwarding path has made its retry and settlement
// decision. A pre-existing replay diagnostic must remain the canonical event.
func (b *openAIOverloadBilling) beginReadFailure(c *gin.Context, account *Account, id string, err error, clientDisconnected bool, usage *OpenAIUsage) func() {
	b.classifyReadFailure(c, err, clientDisconnected)
	start := OpenAIAttemptEvents(c)
	return func() {
		auditOpenAIReadFailure(c, account, start, id, b.diagnostic(b.source != "upstream" && openAIUsageHasTokens(usage)))
	}
}

func (b *openAIOverloadBilling) wsDiagnostic(responseID string, usage *OpenAIUsage) *OpsOverloadBilling {
	if openAIUsageHasTokens(usage) {
		b.source = "upstream"
	}
	return wsBillingDiagnostic(b.diagnostic(false), responseID, openAIUsageHasTokens(usage))
}

func markOpenAIBareOverload(c *gin.Context) {
	MarkOpsStreamFailure(c, "upstream_error", "server_is_overloaded", "Upstream is overloaded", 503)
}

// The middleware assigns one UUID per connection. An upstream response ID
// still wins. Without one, independently admitted, metered turns must not
// collide on the connection ID, and duplicate notifications must converge.
func meteredWSTurnID(connection string, turn int) string {
	connection = strings.TrimSpace(connection)
	if connection == "" || turn <= 0 {
		return ""
	}
	// Encode all 256 bits within usage_logs.request_id (VARCHAR(64)).
	digest := sha256.Sum256([]byte(connection + "\x00" + strconv.Itoa(turn)))
	return "ws-turn:" + base64.RawURLEncoding.EncodeToString(digest[:])
}

// OpenAIWSTurnForSettlement makes a private copy for the billing worker. The
// relay must never use a local billing ID as a provider continuation anchor.
func OpenAIWSTurnForSettlement(ctx context.Context, turn int, result *OpenAIForwardResult) *OpenAIForwardResult {
	if ctx == nil || result == nil || !result.OpenAIWSMode || strings.TrimSpace(result.RequestID) != "" || result.EstimatedUsage ||
		result.SkipFailureBilling || !openAIUsageHasTokens(&result.Usage) {
		return result
	}
	clientID, _ := ctx.Value(ctxkey.ClientRequestID).(string)
	id := meteredWSTurnID(clientID, turn)
	if id == "" {
		return result
	}
	copy := *result
	copy.RequestID = id
	return &copy
}
