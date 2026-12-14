package apicompat

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
)

type chatMessageContent struct {
	Text  *string
	Parts []ChatContentPart
}

// ChatCompletionsToResponses converts a Chat Completions request into a
// Responses API request. The upstream always streams, so Stream is forced to
// true. store is always false and reasoning.encrypted_content is always
// included so that the response translator has full context.
func ChatCompletionsToResponses(req *ChatCompletionsRequest) (*ResponsesRequest, error) {
	return ChatCompletionsToResponsesWithMinOutputTokens(req, DefaultMinMaxOutputTokens)
}

// ChatCompletionsToResponsesWithMinOutputTokens converts a Chat Completions
// request using the supplied max_output_tokens floor.
func ChatCompletionsToResponsesWithMinOutputTokens(req *ChatCompletionsRequest, minOutputTokens int) (*ResponsesRequest, error) {
	return chatCompletionsToResponses(req, minOutputTokens, false)
}

// ChatCompletionsToResponsesWithToolContract is the explicit strict bridge for
// callers that must reject unsupported tool declarations instead of losing
// them. The generic converter retains its established cross-provider policy.
func ChatCompletionsToResponsesWithToolContract(req *ChatCompletionsRequest, minOutputTokens int) (*ResponsesRequest, error) {
	return chatCompletionsToResponses(req, minOutputTokens, true)
}

func chatCompletionsToResponses(req *ChatCompletionsRequest, minOutputTokens int, rejectUnsupportedTools bool) (*ResponsesRequest, error) {
	if err := openai.ValidateGPT61ReasoningEffort(req.Model, req.ReasoningEffort); err != nil {
		return nil, err
	}
	input, err := convertChatMessagesToResponsesInput(req.Messages)
	if err != nil {
		return nil, err
	}

	inputJSON, err := json.Marshal(input)
	if err != nil {
		return nil, err
	}

	out := &ResponsesRequest{
		Model:              req.Model,
		Instructions:       req.Instructions,
		Input:              inputJSON,
		Stream:             true, // upstream always streams
		Include:            []string{"reasoning.encrypted_content"},
		ServiceTier:        req.ServiceTier,
		ParallelToolCalls:  req.ParallelToolCalls,
		PromptCacheOptions: req.PromptCacheOptions,
	}

	// Reasoning models (gpt-5.x) do not accept sampling parameters.
	// See isReasoningModel in anthropic_to_responses.go.
	if !isReasoningModel(req.Model) || (openai.IsGPT6SolOrLunaModelSpelling(req.Model) && req.ReasoningEffort == "none") {
		out.Temperature = req.Temperature
		out.TopP = req.TopP
	}

	storeFalse := false
	out.Store = &storeFalse

	// max_tokens / max_completion_tokens → max_output_tokens, prefer max_completion_tokens
	maxTokens := 0
	if req.MaxTokens != nil {
		maxTokens = *req.MaxTokens
	}
	if req.MaxCompletionTokens != nil {
		maxTokens = *req.MaxCompletionTokens
	}
	if maxTokens > 0 {
		v := maxTokens
		if v < minOutputTokens {
			v = minOutputTokens
		}
		out.MaxOutputTokens = &v
	}

	// reasoning_effort → reasoning.effort + reasoning.summary="auto"
	if req.ReasoningEffort != "" {
		out.Reasoning = &ResponsesReasoning{
			Effort:  req.ReasoningEffort,
			Summary: "auto",
		}
	}

	format, err := chatResponseFormatToResponsesTextFormat(req.ResponseFormat)
	if err != nil {
		return nil, err
	}
	if len(format) > 0 {
		if out.Text == nil {
			out.Text = &ResponsesText{}
		}
		out.Text.Format = format
	}

	// tools[] and legacy functions[] → ResponsesTool[]
	if len(req.Tools) > 0 || len(req.Functions) > 0 {
		out.Tools, err = convertChatToolsToResponses(req.Tools, req.Functions, rejectUnsupportedTools)
		if err != nil {
			return nil, err
		}
	}
	if hasChatWebSearchOptions(req.WebSearchOptions) && !hasResponsesWebSearchTool(out.Tools) {
		out.Tools = append(out.Tools, ResponsesTool{Type: "web_search"})
	}

	// tool_choice: strings and Responses-shaped objects pass through; a named
	// Chat choice nests the name under "function" and must be flattened.
	// Legacy function_call needs mapping.
	if len(req.ToolChoice) > 0 {
		out.ToolChoice, err = convertChatToolChoiceToResponses(req.ToolChoice)
		if err != nil {
			return nil, err
		}
	} else if len(req.FunctionCall) > 0 {
		tc, err := convertChatFunctionCallToToolChoice(req.FunctionCall)
		if err != nil {
			return nil, fmt.Errorf("convert function_call: %w", err)
		}
		out.ToolChoice = tc
	}

	return out, nil
}

// convertChatMessagesToResponsesInput converts the Chat Completions messages
// array into a Responses API input items array.
func convertChatMessagesToResponsesInput(msgs []ChatMessage) ([]ResponsesInputItem, error) {
	var out []ResponsesInputItem
	legacyIDs := legacyFunctionCallIDs{msgs: msgs}
	customCalls := make(map[string]bool)
	for _, m := range msgs {
		switch {
		case m.Role == "assistant" && m.FunctionCall != nil && len(m.ToolCalls) == 0:
			m.ToolCalls = []ChatToolCall{{
				ID:       legacyIDs.assign(m.FunctionCall.Name),
				Type:     "function",
				Function: *m.FunctionCall,
			}}
		case m.Role == "function" && m.ToolCallID == "":
			m.ToolCallID = legacyIDs.claim(m.Name)
		}
		if m.Role == "tool" && customCalls[m.ToolCallID] {
			output, err := parseChatContent(m.Content)
			if err != nil {
				return nil, err
			}
			out = append(out, ResponsesInputItem{Type: "custom_tool_call_output", CallID: m.ToolCallID, Output: output})
			continue
		}
		items, err := chatMessageToResponsesItems(m)
		if err != nil {
			return nil, err
		}
		if m.Role == "assistant" {
			for _, call := range m.ToolCalls {
				customCalls[call.ID] = call.Type == "custom"
			}
		}
		out = append(out, items...)
	}
	return out, nil
}

// legacyFunctionCallIDs pairs legacy function calls with their results. Legacy
// function calling carries no call IDs: the assistant turn has function_call
// and the role=function result refers to it only by name, while the Responses
// API pairs function_call and function_call_output by call_id. IDs follow
// message order, so a replayed history converts to the same input, and skip
// IDs already used by tool_calls in the same conversation.
type legacyFunctionCallIDs struct {
	msgs    []ChatMessage
	used    map[string]bool
	next    int
	pending map[string][]string
}

// assign returns a new call ID for a legacy function call and queues it for
// the next result with the same function name.
func (ids *legacyFunctionCallIDs) assign(name string) string {
	if ids.used == nil {
		ids.used = make(map[string]bool)
		ids.pending = make(map[string][]string)
		for _, m := range ids.msgs {
			for _, tc := range m.ToolCalls {
				ids.used[tc.ID] = true
			}
			if m.ToolCallID != "" {
				ids.used[m.ToolCallID] = true
			}
		}
	}
	var id string
	for {
		ids.next++
		id = fmt.Sprintf("call_legacy_%d", ids.next)
		if !ids.used[id] {
			break
		}
	}
	ids.used[id] = true
	ids.pending[name] = append(ids.pending[name], id)
	return id
}

// claim returns the oldest unanswered call ID for name, or "" when no legacy
// call with that name precedes the result.
func (ids *legacyFunctionCallIDs) claim(name string) string {
	queue := ids.pending[name]
	if len(queue) == 0 {
		return ""
	}
	ids.pending[name] = queue[1:]
	return queue[0]
}

// chatMessageToResponsesItems converts a single ChatMessage into one or more
// ResponsesInputItem values.
func chatMessageToResponsesItems(m ChatMessage) ([]ResponsesInputItem, error) {
	switch m.Role {
	case "system", "developer":
		return chatSystemToResponses(m)
	case "user":
		return chatUserToResponses(m)
	case "assistant":
		return chatAssistantToResponses(m)
	case "tool":
		return chatToolToResponses(m)
	case "function":
		return chatFunctionToResponses(m)
	default:
		return chatUserToResponses(m)
	}
}

// chatSystemToResponses converts a system or developer message, keeping its
// role: the Responses API accepts both, and developer must not be demoted to
// a user turn.
func chatSystemToResponses(m ChatMessage) ([]ResponsesInputItem, error) {
	parsed, err := parseChatMessageContent(m.Content)
	if err != nil {
		return nil, err
	}
	content, err := marshalChatInputContent(parsed)
	if err != nil {
		return nil, err
	}
	return []ResponsesInputItem{{Type: "message", Role: m.Role, Content: content}}, nil
}

// chatUserToResponses converts a user message, handling both plain strings and
// multi-modal content arrays.
func chatUserToResponses(m ChatMessage) ([]ResponsesInputItem, error) {
	parsed, err := parseChatMessageContent(m.Content)
	if err != nil {
		return nil, fmt.Errorf("parse user content: %w", err)
	}
	content, err := marshalChatInputContent(parsed)
	if err != nil {
		return nil, err
	}
	return []ResponsesInputItem{{Type: "message", Role: "user", Content: content}}, nil
}

// chatAssistantToResponses converts an assistant message. If there is both
// text content and tool_calls, the text is emitted as an assistant message
// first, then each tool_call becomes a function_call item. If the content is
// empty/nil and there are tool_calls, only function_call items are emitted.
func chatAssistantToResponses(m ChatMessage) ([]ResponsesInputItem, error) {
	var items []ResponsesInputItem
	reasoningPrefix := ""

	if m.ReasoningContent != "" {
		reasoningPrefix = "<thinking>" + m.ReasoningContent + "</thinking>"
	}

	var parts []ResponsesContentPart
	if len(m.Content) > 0 {
		var err error
		parts, err = parseAssistantContentParts(m.Content)
		if err != nil {
			return nil, err
		}
	}

	// Preserve the existing reasoning_content rendering while keeping any cache
	// breakpoint attached to the first visible assistant content boundary.
	if reasoningPrefix != "" {
		if len(parts) == 0 {
			parts = []ResponsesContentPart{{Type: "output_text", Text: reasoningPrefix}}
		} else {
			parts[0].Text = reasoningPrefix + "\n" + parts[0].Text
		}
	}

	if len(parts) > 0 {
		partsJSON, err := json.Marshal(parts)
		if err != nil {
			return nil, err
		}
		items = append(items, ResponsesInputItem{Type: "message", Role: "assistant", Content: partsJSON})
	}

	// Emit one function_call item per tool_call.
	for _, tc := range m.ToolCalls {
		if tc.Type == "custom" {
			if tc.Custom == nil || tc.Custom.Name == "" {
				return nil, &RequestContractError{Param: "messages", Message: "Custom tool calls require their original custom name and input"}
			}
			input := tc.Custom.Input
			items = append(items, ResponsesInputItem{Type: "custom_tool_call", CallID: tc.ID, Name: tc.Custom.Name, Input: &input})
			continue
		}
		args := tc.Function.Arguments
		if args == "" {
			args = "{}"
		}
		items = append(items, ResponsesInputItem{
			Type:      "function_call",
			CallID:    tc.ID,
			Name:      tc.Function.Name,
			Arguments: args,
		})
	}

	return items, nil
}

// parseAssistantContentParts renders assistant content using the legacy text
// concatenation rules, but splits output_text parts at explicit cache
// breakpoints so each client-provided boundary survives the Chat -> Responses
// conversion.
func parseAssistantContentParts(raw json.RawMessage) ([]ResponsesContentPart, error) {
	if len(raw) == 0 {
		return nil, nil
	}

	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		if s == "" {
			return nil, nil
		}
		return []ResponsesContentPart{{Type: "output_text", Text: s}}, nil
	}

	var wireParts []map[string]any
	if err := json.Unmarshal(raw, &wireParts); err != nil {
		// Keep compatibility with prior behavior: unsupported assistant content
		// formats are ignored instead of failing the whole request conversion.
		return nil, nil
	}

	var b strings.Builder
	responseParts := make([]ResponsesContentPart, 0, len(wireParts))
	flush := func(breakpoint *PromptCacheBreakpoint) {
		if b.Len() == 0 {
			return
		}
		responseParts = append(responseParts, ResponsesContentPart{
			Type:                  "output_text",
			Text:                  b.String(),
			PromptCacheBreakpoint: breakpoint,
		})
		b.Reset()
	}
	for _, p := range wireParts {
		typ, _ := p["type"].(string)
		text, _ := p["text"].(string)
		thinking, _ := p["thinking"].(string)

		switch typ {
		case "thinking", "reasoning":
			if thinking != "" {
				_, _ = b.WriteString("<thinking>")
				_, _ = b.WriteString(thinking)
				_, _ = b.WriteString("</thinking>")
			} else if text != "" {
				_, _ = b.WriteString("<thinking>")
				_, _ = b.WriteString(text)
				_, _ = b.WriteString("</thinking>")
			}
		default:
			if text != "" {
				_, _ = b.WriteString(text)
			}
		}

		if typ == "text" || typ == "output_text" {
			if breakpoint := assistantPromptCacheBreakpoint(p); breakpoint != nil {
				flush(breakpoint)
			}
		}
	}

	flush(nil)
	return responseParts, nil
}

func assistantPromptCacheBreakpoint(part map[string]any) *PromptCacheBreakpoint {
	raw, ok := part["prompt_cache_breakpoint"].(map[string]any)
	if !ok {
		return nil
	}
	mode, ok := raw["mode"].(string)
	if !ok || mode == "" {
		return nil
	}
	return &PromptCacheBreakpoint{Mode: mode}
}

// chatToolToResponses converts a tool result message (role=tool) into a
// function_call_output item.
func chatToolToResponses(m ChatMessage) ([]ResponsesInputItem, error) {
	output, err := parseChatContent(m.Content)
	if err != nil {
		return nil, err
	}
	if output == "" {
		output = "(empty)"
	}
	return []ResponsesInputItem{{
		Type:   "function_call_output",
		CallID: m.ToolCallID,
		Output: output,
	}}, nil
}

// chatFunctionToResponses converts a legacy function result message
// (role=function) into a function_call_output item. ToolCallID holds the ID
// assigned to the matching legacy call (see legacyFunctionCallIDs); without a
// matching call the Name field is used as call_id.
func chatFunctionToResponses(m ChatMessage) ([]ResponsesInputItem, error) {
	output, err := parseChatContent(m.Content)
	if err != nil {
		return nil, err
	}
	if output == "" {
		output = "(empty)"
	}
	callID := m.ToolCallID
	if callID == "" {
		callID = m.Name
	}
	return []ResponsesInputItem{{
		Type:   "function_call_output",
		CallID: callID,
		Output: output,
	}}, nil
}

// parseChatContent returns the string value of a ChatMessage Content field.
// Content can be a JSON string or an array of typed parts. Array content is
// flattened to text by concatenating text parts and ignoring non-text parts.
func parseChatContent(raw json.RawMessage) (string, error) {
	parsed, err := parseChatMessageContent(raw)
	if err != nil {
		return "", err
	}
	if parsed.Text != nil {
		return *parsed.Text, nil
	}
	return flattenChatContentParts(parsed.Parts), nil
}

func parseChatMessageContent(raw json.RawMessage) (chatMessageContent, error) {
	if len(raw) == 0 {
		return chatMessageContent{Text: stringPtr("")}, nil
	}

	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return chatMessageContent{Text: &s}, nil
	}

	var parts []ChatContentPart
	if err := json.Unmarshal(raw, &parts); err == nil {
		return chatMessageContent{Parts: parts}, nil
	}

	return chatMessageContent{}, fmt.Errorf("parse content as string or parts array")
}

func marshalChatInputContent(content chatMessageContent) (json.RawMessage, error) {
	if content.Text != nil {
		return json.Marshal(*content.Text)
	}
	parts := convertChatContentPartsToResponses(content.Parts)
	if len(parts) == 0 {
		// A nil slice marshals to JSON null, which the upstream Responses API
		// rejects ("expected an array of objects or string, but got null").
		// Fall back to an empty string when no usable parts remain.
		return json.Marshal("")
	}
	return json.Marshal(parts)
}

func convertChatContentPartsToResponses(parts []ChatContentPart) []ResponsesContentPart {
	var responseParts []ResponsesContentPart
	for _, p := range parts {
		switch p.Type {
		case "text":
			if p.Text != "" {
				responseParts = append(responseParts, ResponsesContentPart{
					Type:                  "input_text",
					Text:                  p.Text,
					PromptCacheBreakpoint: p.PromptCacheBreakpoint,
				})
			}
		case "image_url":
			if p.ImageURL != nil && p.ImageURL.URL != "" && !isEmptyBase64DataURI(p.ImageURL.URL) {
				responseParts = append(responseParts, ResponsesContentPart{
					Type:                  "input_image",
					ImageURL:              p.ImageURL.URL,
					PromptCacheBreakpoint: p.PromptCacheBreakpoint,
				})
			}
		case "file":
			if p.File != nil && (p.File.FileData != "" || p.File.FileID != "") {
				responseParts = append(responseParts, ResponsesContentPart{
					Type:                  "input_file",
					Filename:              p.File.Filename,
					FileData:              p.File.FileData,
					FileID:                p.File.FileID,
					PromptCacheBreakpoint: p.PromptCacheBreakpoint,
				})
			}
		}
	}
	return responseParts
}

func isEmptyBase64DataURI(raw string) bool {
	if !strings.HasPrefix(raw, "data:") {
		return false
	}
	rest := strings.TrimPrefix(raw, "data:")
	semicolonIdx := strings.Index(rest, ";")
	if semicolonIdx < 0 {
		return false
	}
	rest = rest[semicolonIdx+1:]
	if !strings.HasPrefix(rest, "base64,") {
		return false
	}
	return strings.TrimSpace(strings.TrimPrefix(rest, "base64,")) == ""
}

func flattenChatContentParts(parts []ChatContentPart) string {
	var textParts []string
	for _, p := range parts {
		if p.Type == "text" && p.Text != "" {
			textParts = append(textParts, p.Text)
		}
	}
	return strings.Join(textParts, "")
}

func stringPtr(s string) *string {
	return &s
}

// convertChatToolsToResponses maps Chat Completions tool definitions and legacy
// function definitions to Responses API tool definitions.
func convertChatToolsToResponses(tools []ChatTool, functions []ChatFunction, rejectUnsupported bool) ([]ResponsesTool, error) {
	var out []ResponsesTool

	for index, t := range tools {
		toolType := strings.ToLower(strings.TrimSpace(t.Type))
		if toolType == "custom" {
			custom, err := chatCustomToolToResponses(t, index)
			if err != nil {
				return nil, err
			}
			out = append(out, custom)
			continue
		}
		if toolType == "x_search" {
			out = append(out, ResponsesTool{
				Type:                     "x_search",
				AllowedXHandles:          t.AllowedXHandles,
				ExcludedXHandles:         t.ExcludedXHandles,
				FromDate:                 t.FromDate,
				ToDate:                   t.ToDate,
				EnableImageUnderstanding: t.EnableImageUnderstanding,
				EnableVideoUnderstanding: t.EnableVideoUnderstanding,
			})
			continue
		}
		if toolType == "web_search" || toolType == "code_execution" {
			out = append(out, ResponsesTool{Type: toolType, rawDeclaration: t.rawDeclaration})
			continue
		}
		if t.Type != "function" || t.Function == nil {
			if !rejectUnsupported {
				continue
			}
			return nil, &RequestContractError{Param: fmt.Sprintf("tools[%d].type", index), Message: "This tool cannot be represented by the Chat Completions bridge; use the Responses endpoint to preserve its execution contract"}
		}
		rt := ResponsesTool{
			Type:        "function",
			Name:        t.Function.Name,
			Description: t.Function.Description,
			Parameters:  t.Function.Parameters,
			Strict:      defaultStrictFalse(t.Function.Strict),
		}
		out = append(out, rt)
	}

	// Legacy functions[] are treated as function-type tools.
	for _, f := range functions {
		rt := ResponsesTool{
			Type:        "function",
			Name:        f.Name,
			Description: f.Description,
			Parameters:  f.Parameters,
			Strict:      defaultStrictFalse(f.Strict),
		}
		out = append(out, rt)
	}

	return out, nil
}

func hasChatWebSearchOptions(raw json.RawMessage) bool {
	trimmed := strings.TrimSpace(string(raw))
	return len(trimmed) > 0 && trimmed != "null" && strings.HasPrefix(trimmed, "{")
}

func hasResponsesWebSearchTool(tools []ResponsesTool) bool {
	for _, t := range tools {
		toolType := strings.ToLower(strings.TrimSpace(t.Type))
		if strings.HasPrefix(toolType, "web_search") || toolType == "google_search" {
			return true
		}
	}
	return false
}

func defaultStrictFalse(src *bool) *bool {
	if src == nil {
		value := false
		return &value
	}
	return src
}

// convertChatToolChoiceToResponses maps a Chat Completions tool_choice to the
// Responses API shape.
//
//	{"type":"function","function":{"name":"X"}} → {"type":"function","name":"X"}
//
// Strings ("auto", "none", "required") and objects that already use the
// Responses shape are returned unchanged.
func convertChatToolChoiceToResponses(raw json.RawMessage) (json.RawMessage, error) {
	if choice, ok := uniqueRawObject(raw); ok && rawString(choice["type"]) == "custom" {
		if nested, present := choice["custom"]; present {
			custom, valid := uniqueRawObject(nested)
			_, ambiguous := choice["name"]
			if !valid || len(custom) != 1 || rawString(custom["name"]) == "" || ambiguous {
				return nil, &RequestContractError{Param: "tool_choice", Message: "A named custom tool choice must identify one unambiguous custom name"}
			}
			delete(choice, "custom")
			choice["name"] = custom["name"]
			return json.Marshal(choice)
		}
		return raw, nil
	}
	var choice struct {
		Type     string `json:"type"`
		Function *struct {
			Name string `json:"name"`
		} `json:"function"`
	}
	if err := json.Unmarshal(raw, &choice); err != nil || choice.Type != "function" || choice.Function == nil {
		return raw, nil
	}
	name := strings.TrimSpace(choice.Function.Name)
	if name == "" {
		return raw, nil
	}
	flat, err := json.Marshal(map[string]string{"type": "function", "name": name})
	if err != nil {
		return raw, err
	}
	return flat, nil
}

// convertChatFunctionCallToToolChoice maps the legacy function_call field to a
// Responses API tool_choice value.
//
//	"auto" → "auto"
//	"none" → "none"
//	{"name":"X"} → {"type":"function","name":"X"}
func convertChatFunctionCallToToolChoice(raw json.RawMessage) (json.RawMessage, error) {
	// Try string first ("auto", "none", etc.) — pass through as-is.
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return json.Marshal(s)
	}

	// Object form: {"name":"X"}
	var obj struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal(raw, &obj); err != nil {
		return nil, err
	}
	return json.Marshal(map[string]any{
		"type": "function",
		"name": obj.Name,
	})
}
