package service

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

const (
	openAIMissingReasoningMessage = "历史推理上下文已失效，请重新发送完整上下文或新建会话。"
	openAIMissingReasoningCode    = "continuation_context_missing"
)

var (
	errOpenAIMissingReasoning = errors.New(openAIMissingReasoningMessage)
	// Match the provider's complete store=false diagnostic. A generic 404,
	// a quoted item ID or a missing previous_response_id is a different error.
	openAIMissingReasoningPattern      = regexp.MustCompile("^Item with id '(rs_[a-zA-Z0-9_-]{1,256})' not found\\. Items are not persisted when `store` is set to false\\.(?: Try again with `store` set to true, or remove this item from your input\\.)?$")
	openAIMissingReasoningParamPattern = regexp.MustCompile(`^input(?:\[([0-9]{1,6})\](?:\.id)?)?$`)
)

func openAIMissingReasoningError() error { return errOpenAIMissingReasoning }

// IsOpenAIMissingReasoningError distinguishes client history failures from
// scheduling failures, including in wrapped WebSocket close errors.
func IsOpenAIMissingReasoningError(err error) bool { return errors.Is(err, errOpenAIMissingReasoning) }

func openAIMissingReasoningItemID(payload []byte) string {
	id, _ := openAIMissingReasoningRejection(0, payload)
	return id
}

func openAIMissingReasoningHTTPItemID(status int, payload []byte) string {
	id, _ := openAIMissingReasoningHTTPRejection(status, payload)
	return id
}

func openAIMissingReasoningHTTPRejection(status int, payload []byte) (string, []byte) {
	if status != http.StatusBadRequest && status != http.StatusNotFound {
		return "", nil
	}
	return openAIMissingReasoningRejection(status, payload)
}

func openAIMissingReasoningRejection(httpStatus int, payload []byte) (string, []byte) {
	upstream, ok := normalizeOpenAIUpstreamError(payload)
	if !ok {
		// Some internal HTTP endpoints provide just a detail or message. Only
		// trust this shape on a real 400/404, with no contradictory fields.
		if httpStatus == 0 || len(payload) > maxOpenAIErrorNormalizationBytes || !openAIUnambiguousJSONObject(payload) {
			return "", nil
		}
		fields := parseRawJSONView(payload).Map()
		if len(fields) != 1 {
			return "", nil
		}
		for _, field := range []string{"detail", "message"} {
			if msg := fields[field]; msg.Type == gjson.String {
				upstream.Message = msg.Str
			}
		}
	}
	id := openAIMissingReasoningIDFromError(httpStatus, payload, upstream)
	if id != "" && !ok {
		// This single string is the entire 400/404 document. Only this
		// shape has no other fields (metering, output or parameters) to
		// preserve. Structured envelopes must reach the guard unchanged.
		payload, _ = json.Marshal(gin.H{"error": gin.H{"message": upstream.Message}})
	}
	return id, payload
}

func openAIMissingReasoningIDFromError(httpStatus int, payload []byte, upstream openAIUpstreamError) string {
	if upstream.StatusCode != 0 && ((httpStatus != 0 && upstream.StatusCode != httpStatus) ||
		(upstream.StatusCode != http.StatusNotFound && upstream.StatusCode != http.StatusBadRequest)) {
		return ""
	}
	switch upstream.Type {
	case "", "invalid_request_error", "not_found_error":
	default:
		return ""
	}
	switch upstream.Code {
	case "", "item_not_found", "not_found", "resource_not_found", "invalid_request_error", "invalid_request", "invalid_value":
	default:
		return ""
	}
	if upstream.Param != "" && !openAIMissingReasoningParamPattern.MatchString(upstream.Param) {
		return ""
	}
	match := openAIMissingReasoningPattern.FindStringSubmatch(strings.TrimSpace(upstream.Message))
	if len(match) != 2 {
		return ""
	}
	// Some providers also set a status on the response object. Do not let a
	// contradictory success, auth or overload override authorize a repair.
	response := gjson.GetBytes(payload, "response")
	if status := response.Get("status"); status.Exists() && status.Type != gjson.Null && status.Str != "failed" {
		return ""
	}
	if code := response.Get("status_code"); code.Exists() && code.Type != gjson.Null {
		if (code.String() != "400" && code.String() != "404") ||
			(httpStatus != 0 && int(code.Int()) != httpStatus) ||
			(upstream.StatusCode != 0 && int(code.Int()) != upstream.StatusCode) {
			return ""
		}
	}
	return match[1]
}

func openAIMissingReasoningErrorFields() gin.H {
	return gin.H{"type": "invalid_request_error", "code": openAIMissingReasoningCode, "param": "input", "message": openAIMissingReasoningMessage}
}

func openAIMissingReasoningErrorBody() []byte {
	body, _ := json.Marshal(gin.H{"error": openAIMissingReasoningErrorFields()})
	return body
}

// Never append a JSON document to an already started SSE response.
func writeOpenAIMissingReasoningError(c *gin.Context) {
	if c == nil || c.Writer == nil {
		return
	}
	keepalive := StopOpenAICompactSSEKeepaliveCommitted(c)
	if c.Writer.Written() || keepalive {
		MarkResponseCommitted(c)
		writeOpenAIResponsesSSEFailure(c, http.StatusBadRequest, openAIMissingReasoningErrorFields())
		return
	}
	c.Writer.Header().Set("Content-Type", "application/json; charset=utf-8")
	writeOpenAIResponsesErrorJSON(c, http.StatusBadRequest, gin.H{"error": openAIMissingReasoningErrorFields()})
}

func openAIMissingReasoningFailedEvent(responseID, model string, original []byte) []byte {
	response := gjson.GetBytes(original, "response")
	if responseID == "" {
		responseID = response.Get("id").Str
	}
	if strings.HasPrefix(responseID, "rs_") {
		responseID = ""
	}
	if model == "" {
		model = response.Get("model").Str
	}
	failed := buildOpenAIResponseFailedEvent(responseID, model, response.Get("created_at").Int(), openAIMissingReasoningErrorBody(), openAIMissingReasoningMessage)
	return openAIMissingReasoningEventMetadata(failed, original, true)
}

func openAIMissingReasoningWSError(original []byte) []byte {
	event, _ := json.Marshal(gin.H{"type": "error", "status": http.StatusBadRequest, "error": openAIMissingReasoningErrorFields()})
	return openAIMissingReasoningEventMetadata(event, original, false)
}

// Construct a fresh public error, retaining only protocol metadata and
// upstream metering. Never copy the rejected ID, request or provider message.
func openAIMissingReasoningEventMetadata(event, original []byte, failed bool) []byte {
	if seq := gjson.GetBytes(original, "sequence_number"); seq.Type == gjson.Number && seq.Int() >= 0 {
		event, _ = sjson.SetBytes(event, "sequence_number", seq.Int())
	}
	for _, name := range []string{"usage", "tool_usage"} {
		value := gjson.GetBytes(original, "response."+name)
		if !value.IsObject() {
			value = gjson.GetBytes(original, name)
		}
		if !value.IsObject() {
			continue
		}
		if failed {
			name = "response." + name
		}
		event, _ = sjson.SetRawBytes(event, name, []byte(value.Raw))
	}
	return event
}

// Preserve the provider status and request ID in diagnostics. Do not store a
// rejected item ID or turn a client history problem into an account failure.
func recordOpenAIMissingReasoning(c *gin.Context, account *Account, passthrough bool, upstreamRequestID, kind string, status int, payload []byte) {
	if c == nil {
		return
	}
	if status == 0 {
		if normalized, ok := normalizeOpenAIUpstreamError(payload); ok {
			status = normalized.StatusCode
		}
		if status == 0 {
			status = http.StatusBadRequest
			if gjson.GetBytes(payload, "response.status_code").String() == "404" {
				status = http.StatusNotFound
			}
		}
	}
	setOpsUpstreamError(c, status, openAIMissingReasoningMessage, "")
	event := OpsUpstreamErrorEvent{
		Platform: PlatformOpenAI, UpstreamStatusCode: status,
		UpstreamRequestID: strings.TrimSpace(upstreamRequestID), Passthrough: passthrough,
		Kind: kind, Message: openAIMissingReasoningMessage,
	}
	if account != nil {
		event.Platform, event.AccountID, event.AccountName = account.Platform, account.ID, account.Name
		event.ProxyID, event.ProxyName = opsUpstreamProxyID(account), opsUpstreamProxyName(account)
	}
	appendOpsUpstreamError(c, event)
}

func (state *openAIResponsesRejectedFieldRetryState) missingReasoningHTTP(ctx context.Context, c *gin.Context, account *Account, resp *http.Response, body, payload []byte, passthrough bool) (retry []byte, usage *OpenAIUsage, matched bool) {
	id, evidence := openAIMissingReasoningHTTPRejection(resp.StatusCode, payload)
	if id == "" || GetOpsCyberPolicy(c) != nil {
		return nil, nil, false
	}
	if ctx.Err() == nil && state != nil {
		// Reading the error body can invalidate a previously tracked attempt
		// on truncation or I/O failure, even when the prefix is valid JSON.
		state.checkMissingReasoningOwner(account, resp)
		if next := state.repairMissingReasoning(c, body, evidence, id); next != nil {
			return next, nil, true
		}
	}
	recordOpenAIMissingReasoning(c, account, passthrough, resp.Header.Get("x-request-id"), "http_error", resp.StatusCode, payload)
	writeOpenAIMissingReasoningError(c)
	if parsed, ok := extractOpenAIUsageFromJSONBytes(payload); ok && openAIUsageHasTokens(&parsed) {
		usage = &parsed
	}
	return nil, usage, true
}

func finishOpenAIMissingReasoningStream(c *gin.Context, account *Account, passthrough bool, upstreamRequestID, responseID, model string, pending, terminal []byte, disconnected bool) error {
	diagnostic := openAIWSMissingReasoningDiagnosis(pending, terminal)
	recordOpenAIMissingReasoning(c, account, passthrough, upstreamRequestID, "stream_failed", 0, diagnostic)
	if disconnected || (c.Request != nil && c.Request.Context().Err() != nil) {
		return openAIMissingReasoningError()
	}
	keepalive := StopOpenAICompactSSEKeepaliveCommitted(c)
	if !c.Writer.Written() && !keepalive {
		writeOpenAIMissingReasoningError(c)
		return openAIMissingReasoningError()
	}
	if len(terminal) == 0 {
		terminal = pending
	} else {
		terminal = openAIRetainMissingReasoningUsage(pending, terminal)
	}
	failed := openAIMissingReasoningFailedEvent(responseID, model, terminal)
	MarkResponseCommitted(c)
	MarkOpsStreamFailure(c, "invalid_request_error", openAIMissingReasoningCode, openAIMissingReasoningMessage, http.StatusBadRequest)
	_, _ = c.Writer.Write([]byte("event: response.failed\ndata: "))
	_, _ = c.Writer.Write(failed)
	_, _ = c.Writer.Write([]byte("\n\n"))
	c.Writer.Flush()
	return openAIMissingReasoningError()
}

// A streaming POST can receive an ordinary JSON rejection with HTTP 200.
// Recognize one complete bounded document before the SSE scanner discards
// lines without a data prefix. Keep the scanner's original timeout and limits.
func openAIResponsesJSONFailureSplit(header http.Header, maxLine int, next bufio.SplitFunc) bufio.SplitFunc {
	contentType, _, _ := strings.Cut(header.Get("Content-Type"), ";")
	if !strings.EqualFold(strings.TrimSpace(contentType), "application/json") {
		return next
	}
	first := true
	return func(data []byte, atEOF bool) (int, []byte, error) {
		if first && len(data) < maxLine && len(data) <= maxOpenAIErrorNormalizationBytes {
			body := bytes.TrimSpace(data)
			if len(body) == 0 || body[0] == '{' {
				if !atEOF {
					return 0, nil, nil
				}
				if openAIMissingReasoningItemID(body) != "" || isOpenAIUpstreamCapacityShedEvent(body) {
					if gjson.GetBytes(body, "type").Str != "response.failed" {
						body, _ = sjson.SetBytes(body, "type", "error")
					}
					var line bytes.Buffer
					line.WriteString("data: ")
					if json.Compact(&line, body) == nil {
						first = false
						return len(data), line.Bytes(), nil
					}
				}
			}
		}
		first = false
		return next(data, atEOF)
	}
}
