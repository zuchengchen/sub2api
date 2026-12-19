package siwc

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"regexp"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/pkg/apicompat"
	"github.com/gin-gonic/gin"
)

// Format selects the API dialect used by the caller.
type Format uint8

const (
	Responses Format = iota
	ChatCompletions
	Messages
)

const (
	maxRequestBytes = 32 << 20
	maxEventBytes   = 16 << 20
	maxBufferBytes  = 64 << 20
)

type gatewayError struct {
	status  int
	code    string
	message string
}

// RequestError lets the SIWC sender report a caller-safe local failure. The
// gateway treats other sender errors as transport failures and hides details.
func RequestError(status int, code, message string) error {
	return gatewayError{status: status, code: code, message: message}
}

func (e gatewayError) Error() string { return e.message }

var (
	invalidRequest     = gatewayError{http.StatusBadRequest, "invalid_request", "Invalid SIWC inference request."}
	unsupportedContext = gatewayError{http.StatusBadRequest, "unsupported_context", "SIWC requires the full conversation in input."}
	unsupportedTool    = gatewayError{http.StatusBadRequest, "unsupported_tool", "This tool is unavailable through SIWC."}
	upstreamFailure    = gatewayError{http.StatusBadGateway, "siwc_upstream_error", "The SIWC upstream request failed."}
	incompleteStream   = gatewayError{http.StatusBadGateway, "siwc_incomplete_stream", "The SIWC upstream stream ended without a completed response."}
)

// Forward exchanges an owner-authorized request for a direct SIWC Responses
// stream. The caller must check the account and operation before invoking it.
// send receives a normalized Responses body and supplies the authenticated
// upstream HTTP response.
func Forward(c *gin.Context, format Format, send func(context.Context, []byte) (*http.Response, error)) {
	c.Header("Cache-Control", "no-store")
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, maxRequestBytes)
	body, err := io.ReadAll(c.Request.Body)
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeGatewayError(c, format, gatewayError{http.StatusRequestEntityTooLarge, "request_too_large", "The SIWC request is too large."})
		} else {
			writeGatewayError(c, format, invalidRequest)
		}
		return
	}

	body, stream, usage, err := prepareRequest(body, format)
	if err != nil {
		var detail gatewayError
		if !errors.As(err, &detail) {
			detail = invalidRequest
		}
		writeGatewayError(c, format, detail)
		return
	}

	resp, err := send(c.Request.Context(), body)
	if resp != nil && resp.Body != nil {
		defer resp.Body.Close()
	}
	if err != nil {
		var detail gatewayError
		if !errors.As(err, &detail) {
			detail = upstreamFailure
		}
		writeGatewayError(c, format, detail)
		return
	}
	if resp == nil || resp.Body == nil {
		writeGatewayError(c, format, upstreamFailure)
		return
	}
	if id := resp.Header.Get("X-Request-Id"); validRequestID(id) {
		c.Header("X-Request-Id", id)
	}
	if resp.StatusCode != http.StatusOK {
		prefix, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		writeGatewayError(c, format, classifyGatewayError(resp.StatusCode, prefix))
		return
	}
	if mediaType, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type")); mediaType != "text/event-stream" {
		writeGatewayError(c, format, upstreamFailure)
		return
	}
	forwardStream(c, resp.Body, format, stream, usage)
}

func prepareRequest(body []byte, format Format) ([]byte, bool, bool, error) {
	var (
		request       *apicompat.ResponsesRequest
		stream, usage bool
		err           error
	)
	switch format {
	case Responses:
	case ChatCompletions:
		var chat apicompat.ChatCompletionsRequest
		if err := json.Unmarshal(body, &chat); err != nil {
			return nil, false, false, err
		}
		stream = chat.Stream
		usage = chat.StreamOptions != nil && chat.StreamOptions.IncludeUsage
		request, err = apicompat.ChatCompletionsToResponsesWithToolContract(&chat, apicompat.DefaultMinMaxOutputTokens)
	case Messages:
		var message apicompat.AnthropicRequest
		if err := json.Unmarshal(body, &message); err != nil {
			return nil, false, false, err
		}
		stream = message.Stream
		request, err = apicompat.AnthropicToResponses(&message)
	default:
		return nil, false, false, invalidRequest
	}
	if err != nil {
		return nil, false, false, err
	}
	if request != nil {
		body, err = json.Marshal(request)
		if err != nil {
			return nil, false, false, err
		}
	}
	var payload map[string]any
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.UseNumber()
	if !json.Valid(body) || decoder.Decode(&payload) != nil || payload == nil {
		return nil, false, false, invalidRequest
	}
	model, _ := payload["model"].(string)
	if strings.TrimSpace(model) == "" {
		return nil, false, false, invalidRequest
	}
	if format == Responses {
		if raw, exists := payload["stream"]; exists {
			var ok bool
			stream, ok = raw.(bool)
			if !ok {
				return nil, false, false, invalidRequest
			}
		}
	}
	if value := payload["previous_response_id"]; value != nil && value != "" {
		return nil, false, false, unsupportedContext
	}
	for _, field := range []string{
		"previous_response_id", "background", "conversation", "max_output_tokens",
		"max_tool_calls", "metadata", "moderation", "multi_agent", "prompt",
		"prompt_cache_retention", "prompt_cache_options", "safety_identifier",
		"temperature", "logprobs", "top_logprobs", "top_p", "truncation",
		"user", "client_metadata",
	} {
		delete(payload, field)
	}
	payload["store"] = false
	payload["stream"] = true
	switch input := payload["input"].(type) {
	case string:
		payload["input"] = []any{map[string]any{"type": "message", "role": "user", "content": input}}
	case []any:
		kept := input[:0]
		for _, value := range input {
			item, ok := value.(map[string]any)
			if !ok {
				return nil, false, false, invalidRequest
			}
			switch item["type"] {
			case "configuration_update":
				if update, ok := item["reasoning"].(map[string]any); ok {
					if effort, ok := update["effort"].(string); ok && effort != "" {
						reasoning, ok := payload["reasoning"].(map[string]any)
						if !ok {
							reasoning = make(map[string]any)
							payload["reasoning"] = reasoning
						}
						reasoning["effort"] = effort
					}
				}
				continue
			case "additional_tools":
				if _, err := normalizeToolsFrom(item); err != nil {
					return nil, false, false, err
				}
			}
			if item["role"] == "system" {
				item["role"] = "developer"
			}
			kept = append(kept, item)
		}
		payload["input"] = kept
	case nil:
		payload["input"] = []any{}
	default:
		return nil, false, false, invalidRequest
	}
	if payload["tools"] != nil {
		tools, err := normalizeToolsFrom(payload)
		if err != nil {
			return nil, false, false, err
		}
		payload["tools"] = tools
	}

	body, err = json.Marshal(payload)
	return body, stream, usage, err
}

func normalizeToolsFrom(item map[string]any) ([]any, error) {
	tools, ok := item["tools"].([]any)
	if !ok {
		return nil, invalidRequest
	}
	return normalizeTools(tools)
}

func normalizeTools(tools []any) ([]any, error) {
	var local []any
	grouped := make([]any, 0, len(tools))
	var functions map[string]any
	for _, value := range tools {
		tool, ok := value.(map[string]any)
		if !ok {
			return nil, unsupportedTool
		}
		switch tool["type"] {
		case "function", "custom":
			local = append(local, tool)
		case "namespace":
			children, ok := tool["tools"].([]any)
			if !ok {
				return nil, unsupportedTool
			}
			for _, value := range children {
				child, ok := value.(map[string]any)
				if !ok || (child["type"] != "function" && child["type"] != "custom") {
					return nil, unsupportedTool
				}
			}
			if tool["name"] == "functions" {
				functions = tool
			}
			grouped = append(grouped, tool)
		case "web_search", "web_search_preview":
			grouped = append(grouped, tool)
		default:
			return nil, unsupportedTool
		}
	}

	if len(local) > 0 {
		if functions == nil {
			grouped = append(grouped, map[string]any{"type": "namespace", "name": "functions", "tools": local})
		} else {
			functions["tools"] = append(functions["tools"].([]any), local...)
		}
	}
	return grouped, nil
}

type eventEnvelope struct {
	Type     string          `json:"type"`
	Code     string          `json:"code"`
	Response json.RawMessage `json:"response"`
	Error    *struct {
		Code string `json:"code"`
	} `json:"error"`
}

var eventName = regexp.MustCompile(`^[a-zA-Z0-9_.-]{1,128}$`)

func forwardStream(c *gin.Context, upstream io.Reader, format Format, stream, includeUsage bool) {
	if stream {
		c.Header("Content-Type", "text/event-stream")
		c.Header("X-Accel-Buffering", "no")
	}
	var accumulator *apicompat.BufferedResponseAccumulator
	if !stream && format != Responses {
		accumulator = apicompat.NewBufferedResponseAccumulator()
	}
	var chat *apicompat.ResponsesEventToChatState
	var messages *apicompat.ResponsesEventToAnthropicState
	if stream {
		switch format {
		case ChatCompletions:
			chat = apicompat.NewResponsesEventToChatState()
			chat.IncludeUsage = includeUsage
		case Messages:
			messages = apicompat.NewResponsesEventToAnthropicState()
		}
	}
	reader := bufio.NewReader(upstream)
	bufferedBytes := 0
	for {
		raw, err := readEvent(reader)
		if err != nil {
			writeGatewayError(c, format, incompleteStream)
			return
		}
		if !stream {
			bufferedBytes += len(raw)
			if bufferedBytes > maxBufferBytes {
				writeGatewayError(c, format, upstreamFailure)
				return
			}
		}

		var envelope eventEnvelope
		if err := json.Unmarshal(raw, &envelope); err != nil || !eventName.MatchString(envelope.Type) {
			writeGatewayError(c, format, incompleteStream)
			return
		}
		var event apicompat.ResponsesStreamEvent
		if err := json.Unmarshal(raw, &event); err != nil {
			writeGatewayError(c, format, upstreamFailure)
			return
		}
		switch envelope.Type {
		case "error", "response.failed":
			code := envelope.Code
			if envelope.Error != nil {
				code = envelope.Error.Code
			} else if event.Response != nil && event.Response.Error != nil {
				code = event.Response.Error.Code
			}
			failure := classifyErrorCode(code, upstreamFailure)
			if stream {
				c.Status(http.StatusOK)
				c.Writer.WriteHeaderNow()
			}
			if stream && format == Responses && event.Type == "response.failed" && event.Response != nil {
				writeFailedResponse(c, &event, failure)
			} else {
				writeGatewayError(c, format, failure)
			}
			return
		case "response.incomplete", "response.cancelled", "response.done":
			writeGatewayError(c, format, incompleteStream)
			return
		case "response.completed":
			if event.Response == nil || event.Response.Status != "completed" || event.Response.Error != nil ||
				event.Response.ID == "" || event.Response.Model == "" {
				writeGatewayError(c, format, incompleteStream)
				return
			}
			if !stream {
				writeBufferedResponse(c, format, envelope.Response, &event, accumulator)
				return
			}
			if err := writeStreamEvent(c, raw, &event, chat, messages); err == nil && chat != nil {
				_, _ = io.WriteString(c.Writer, "data: [DONE]\n\n")
				c.Writer.Flush()
			}
			return
		}

		if stream {
			if err := writeStreamEvent(c, raw, &event, chat, messages); err != nil {
				return
			}
		} else if accumulator != nil {
			accumulator.ProcessEvent(&event)
		}
	}
}

// readEvent joins multiple data lines and discards SSE comments/metadata. An
// unterminated event or [DONE] without a completed event is not success.
func readEvent(reader *bufio.Reader) ([]byte, error) {
	var data []byte
	for {
		line, err := readLine(reader)
		if err != nil {
			return nil, err
		}
		if len(line) == 0 {
			if len(data) != 0 {
				return data, nil
			}
			continue
		}
		if value, ok := bytes.CutPrefix(line, []byte("data:")); ok {
			value, _ = bytes.CutPrefix(value, []byte(" "))
			if len(data)+len(value)+1 > maxEventBytes {
				return nil, errors.New("SIWC event too large")
			}
			data = append(data, value...)
			data = append(data, '\n')
		}
	}
}

func readLine(reader *bufio.Reader) ([]byte, error) {
	var line []byte
	for {
		part, prefix, err := reader.ReadLine()
		if err != nil {
			return nil, err
		}
		if len(line)+len(part) > maxEventBytes {
			return nil, errors.New("SIWC event line too large")
		}
		line = append(line, part...)
		if !prefix {
			return line, nil
		}
	}
}

func writeBufferedResponse(c *gin.Context, format Format, raw json.RawMessage, event *apicompat.ResponsesStreamEvent, accumulator *apicompat.BufferedResponseAccumulator) {
	response := event.Response
	if accumulator != nil {
		accumulator.SupplementResponseOutput(response)
	}
	switch format {
	case ChatCompletions:
		c.JSON(http.StatusOK, apicompat.ResponsesToChatCompletions(response, response.Model))
	case Messages:
		c.JSON(http.StatusOK, apicompat.ResponsesToAnthropic(response, response.Model))
	case Responses:
		// The upstream terminal response contains fields unknown to the
		// compatibility adapters. Keep the complete JSON for Responses clients.
		c.Data(http.StatusOK, "application/json", raw)
	}
}

func writeStreamEvent(c *gin.Context, raw []byte, event *apicompat.ResponsesStreamEvent, chat *apicompat.ResponsesEventToChatState, messages *apicompat.ResponsesEventToAnthropicState) error {
	switch {
	case chat != nil:
		for _, chunk := range apicompat.ResponsesEventToChatChunks(event, chat) {
			frame, err := apicompat.ChatChunkToSSE(chunk)
			if err != nil {
				return err
			}
			if _, err := io.WriteString(c.Writer, frame); err != nil {
				return err
			}
			c.Writer.Flush()
		}
	case messages != nil:
		for _, chunk := range apicompat.ResponsesEventToAnthropicEvents(event, messages) {
			frame, err := apicompat.ResponsesAnthropicEventToSSE(chunk)
			if err != nil {
				return err
			}
			if _, err := io.WriteString(c.Writer, frame); err != nil {
				return err
			}
			c.Writer.Flush()
		}
	default:
		return writeNativeEvent(c, event.Type, raw)
	}
	return nil
}

func writeNativeEvent(c *gin.Context, kind string, raw []byte) error {
	var body bytes.Buffer
	if err := json.Compact(&body, raw); err != nil {
		return err
	}
	if _, err := fmt.Fprintf(c.Writer, "event: %s\ndata: %s\n\n", kind, body.Bytes()); err != nil {
		return err
	}
	c.Writer.Flush()
	return nil
}

func writeFailedResponse(c *gin.Context, event *apicompat.ResponsesStreamEvent, failure gatewayError) {
	safe := &apicompat.ResponsesStreamEvent{
		Type: "response.failed",
		Response: &apicompat.ResponsesResponse{
			ID: event.Response.ID, Object: "response", CreatedAt: event.Response.CreatedAt,
			Model: event.Response.Model, Status: "failed", Output: []apicompat.ResponsesOutput{},
			Error: &apicompat.ResponsesError{Code: failure.code, Message: failure.message},
		},
	}
	raw, err := json.Marshal(safe)
	if err == nil {
		_ = writeNativeEvent(c, safe.Type, raw)
	}
}

func writeGatewayError(c *gin.Context, format Format, failure gatewayError) {
	errType := "api_error"
	switch failure.status {
	case http.StatusBadRequest, http.StatusRequestEntityTooLarge:
		errType = "invalid_request_error"
	case http.StatusUnauthorized:
		errType = "authentication_error"
	case http.StatusForbidden:
		errType = "permission_error"
	case http.StatusTooManyRequests:
		errType = "rate_limit_error"
	}
	errData := gin.H{"type": errType, "code": failure.code, "message": failure.message}
	envelope := gin.H{"error": errData}
	if format == Messages {
		envelope["type"] = "error"
	}
	if !c.Writer.Written() {
		c.Header("Content-Type", "application/json; charset=utf-8")
		c.JSON(failure.status, envelope)
		return
	}
	switch format {
	case Responses:
		envelope["type"] = "error"
		envelope["code"] = failure.code
		envelope["message"] = failure.message
		_, _ = io.WriteString(c.Writer, "event: error\n")
	case Messages:
		_, _ = io.WriteString(c.Writer, "event: error\n")
	}
	if data, err := json.Marshal(envelope); err == nil {
		_, _ = fmt.Fprintf(c.Writer, "data: %s\n\n", data)
		c.Writer.Flush()
	}
}

func classifyGatewayError(status int, raw []byte) gatewayError {
	failure := upstreamFailure
	switch status {
	case http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden,
		http.StatusNotFound, http.StatusTooManyRequests, http.StatusServiceUnavailable:
		failure.status = status
	}
	var envelope eventEnvelope
	if json.Unmarshal(raw, &envelope) != nil || envelope.Error == nil {
		return failure
	}
	return classifyErrorCode(envelope.Error.Code, failure)
}

func classifyErrorCode(code string, fallback gatewayError) gatewayError {
	switch code {
	case accountIneligibleCode:
		return gatewayError{http.StatusForbidden, code, errAccountIneligible.Error() + "."}
	case "subscription_sharing_usage_limit_exceeded":
		return gatewayError{http.StatusTooManyRequests, code, "The applicable ChatGPT usage limit was reached."}
	case "subscription_sharing_usage_unavailable", "subscription_sharing_user_unavailable":
		return gatewayError{http.StatusServiceUnavailable, code, "ChatGPT plan usage is currently unavailable."}
	case "subscription_sharing_unsupported_capability":
		return gatewayError{http.StatusBadRequest, code, "This request uses an unsupported SIWC capability."}
	case "invalid_prompt":
		return gatewayError{http.StatusBadRequest, code, "The SIWC upstream rejected the prompt."}
	default:
		return fallback
	}
}

func validRequestID(id string) bool {
	if len(id) == 0 || len(id) > 128 {
		return false
	}
	for _, ch := range id {
		if !(ch >= 'a' && ch <= 'z' || ch >= 'A' && ch <= 'Z' || ch >= '0' && ch <= '9' || ch == '-' || ch == '_') {
			return false
		}
	}
	return true
}
