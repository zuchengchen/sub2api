package service

import (
	"crypto/sha256"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

const maxOpenAIResponsesRejectedFieldRetries = 6

var (
	openAIResponsesRejectedNamespaceParamPattern      = regexp.MustCompile(`(?i)^input\[(\d+)\]\.namespace$`)
	openAIResponsesRejectedStatusParamPattern         = regexp.MustCompile(`(?i)^input\[(\d+)\]\.status$`)
	openAIResponsesRejectedContentParamPattern        = regexp.MustCompile(`(?i)^input\[(\d+)\]\.content$`)
	openAIResponsesRejectedCacheParamPattern          = regexp.MustCompile(`(?i)^input\[(\d+)\]\.prompt_cache_breakpoint$`)
	openAIResponsesRejectedContentCacheParamPattern   = regexp.MustCompile(`(?i)^input\[(\d+)\]\.content\[(\d+)\]\.prompt_cache_breakpoint$`)
	openAIResponsesRejectedCacheMessagePattern        = regexp.MustCompile(`(?i)(?:unknown|unsupported)[ _-]+parameter\s*(?::|=|is)?\s*["']?(prompt_cache_breakpoint|input\[\d+\](?:\.content\[\d+\])?\.prompt_cache_breakpoint)(?:["']|\b)`)
	openAIResponsesRejectedCacheOptionsParamPattern   = regexp.MustCompile(`(?i)^prompt_cache_options(?:\.(?:mode|ttl))?$`)
	openAIResponsesRejectedCacheOptionsMessagePattern = regexp.MustCompile(`(?i)(?:unknown|unsupported)[ _-]+parameter\s*(?::|=|is)?\s*["']?(prompt_cache_options(?:\.(?:mode|ttl))?)(?:["']|\b)`)
	openAIResponsesAnyRejectedMessageParamPattern     = regexp.MustCompile(`(?i)(?:unknown|unsupported)[ _-]+parameter\s*(?::|=|is)?\s*["']?([a-z_][a-z0-9_]*(?:\.[a-z_][a-z0-9_]*)?)(?:["']|\b)`)
	openAIResponsesCacheOptionsModelRejectionPattern  = regexp.MustCompile(`(?i)["']?(prompt_cache_options(?:\.(?:mode|ttl))?)["']?\s+is\s+not\s+supported(?:\s+on\s+this\s+model)?\b`)
	openAIResponsesRejectedMessageParamPattern        = regexp.MustCompile(`(?i)(?:unknown|unsupported)[ _-]+parameter\s*(?::|=|is)?\s*["']?(max_output_tokens|truncation|input\[\d+\]\.(?:namespace|status))(?:["']|\b)`)
	openAIResponsesInvalidTypeMessageParamPattern     = regexp.MustCompile(`(?i)invalid[ _-]+type\s+for\s+["']?(input\[\d+\]\.content)(?:["']|\b)[^\n]*\b(?:got|received)\s+null\b`)
	openAIResponsesMaxZeroContentMessagePattern       = regexp.MustCompile(`(?i)invalid\s+["']?(input\[\d+\]\.content)["']?\s*:\s*array too long\.[^\n]*maximum length 0\b`)
	openAIResponsesCacheModelRejectionPattern         = regexp.MustCompile(`(?i)["']?(prompt_cache_breakpoint|input\[\d+\](?:\.content\[\d+\])?\.prompt_cache_breakpoint)["']?\s+is\s+not\s+supported\s+on\s+this\s+model\b`)
	openAIResponsesToolParametersParamPattern         = regexp.MustCompile(`(?i)^(?:tools|input)\[\d+\](?:\.tools\[\d+\])*(?:\.function)?\.parameters$`)
	openAIResponsesMissingSchemaTypePattern           = regexp.MustCompile(`(?i)\bgot\s+["']?type\s*:\s*["']?none["']?`)
)

type openAIResponsesRejectedFieldRetryState struct {
	initialBody            []byte
	mu                     sync.Mutex
	budget                 *openAIResponsesRejectedFieldRetryBudget
	seenBodyHashes         map[[sha256.Size]byte]struct{}
	missingReasoningSource func() []byte
}

type openAIResponsesRejectedFieldRetryBudget struct {
	mu                      sync.Mutex
	attempts                int
	missingReasoningRetried bool
}

const openAIResponsesRejectedFieldRetryBudgetContextKey = "openai_responses_rejected_field_retry_budget"

// openAIResponsesRejectedFieldRetryStateForRequest returns a fresh loop guard
// for one account attempt backed by the inbound request's shared retry budget.
// A later account may apply the same compatibility transform, while all account
// attempts together remain bounded.
func openAIResponsesRejectedFieldRetryStateForRequest(c *gin.Context, initialBody []byte) *openAIResponsesRejectedFieldRetryState {
	var budget *openAIResponsesRejectedFieldRetryBudget
	if c != nil {
		if existing, ok := c.Get(openAIResponsesRejectedFieldRetryBudgetContextKey); ok {
			budget, _ = existing.(*openAIResponsesRejectedFieldRetryBudget)
		}
	}
	if budget == nil {
		budget = &openAIResponsesRejectedFieldRetryBudget{}
		if c != nil {
			c.Set(openAIResponsesRejectedFieldRetryBudgetContextKey, budget)
		}
	}
	return newOpenAIResponsesRejectedFieldRetryStateWithBudget(initialBody, budget)
}

func newOpenAIResponsesRejectedFieldRetryState(initialBody []byte) *openAIResponsesRejectedFieldRetryState {
	return newOpenAIResponsesRejectedFieldRetryStateWithBudget(initialBody, &openAIResponsesRejectedFieldRetryBudget{})
}

func newOpenAIResponsesRejectedFieldRetryStateWithBudget(initialBody []byte, budget *openAIResponsesRejectedFieldRetryBudget) *openAIResponsesRejectedFieldRetryState {
	return &openAIResponsesRejectedFieldRetryState{
		budget:      budget,
		initialBody: initialBody,
	}
}

func (s *openAIResponsesRejectedFieldRetryState) ensureInitialHashLocked() {
	if len(s.initialBody) == 0 {
		return
	}
	s.rememberLocked(s.initialBody)
	s.initialBody = nil
}

func (s *openAIResponsesRejectedFieldRetryState) Allow(nextBody []byte) bool {
	return s.allow(nextBody, false)
}

func (s *openAIResponsesRejectedFieldRetryState) allow(nextBody []byte, missingReasoning bool) bool {
	if s == nil || s.budget == nil || len(nextBody) == 0 {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ensureInitialHashLocked()
	bodyHash := sha256.Sum256(nextBody)
	if _, seen := s.seenBodyHashes[bodyHash]; seen {
		return false
	}
	s.budget.mu.Lock()
	defer s.budget.mu.Unlock()
	if s.budget.attempts >= maxOpenAIResponsesRejectedFieldRetries || (missingReasoning && s.budget.missingReasoningRetried) {
		return false
	}
	if missingReasoning {
		s.budget.missingReasoningRetried = true
	}
	s.seenBodyHashes[bodyHash] = struct{}{}
	s.budget.attempts++
	return true
}

func (s *openAIResponsesRejectedFieldRetryState) remember(body []byte) {
	if s == nil || len(body) == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ensureInitialHashLocked()
	s.rememberLocked(body)
}

func (s *openAIResponsesRejectedFieldRetryState) rememberLocked(body []byte) {
	if s.seenBodyHashes == nil {
		s.seenBodyHashes = make(map[[sha256.Size]byte]struct{}, maxOpenAIResponsesRejectedFieldRetries+1)
	}
	s.seenBodyHashes[sha256.Sum256(body)] = struct{}{}
}

func normalizeOpenAIResponsesRejectedFieldRetryBody(statusCode int, body, responseBody []byte) ([]byte, string, bool, error) {
	if statusCode != http.StatusBadRequest || len(body) == 0 || len(responseBody) == 0 {
		return nil, "", false, nil
	}

	// A validation status alone cannot authorize replay when the same
	// response carries metered work, model output, or a hosted tool result.
	var replayGuard openAIResponseReplayGuard
	replayGuard.Observe(responseBody, "error")
	if replayGuard.progressed {
		return nil, "", false, nil
	}

	upstreamError, ok := normalizeOpenAIUpstreamError(responseBody)
	if !ok || (upstreamError.StatusCode != 0 && upstreamError.StatusCode != http.StatusBadRequest) {
		return nil, "", false, nil
	}
	code := strings.ToLower(strings.TrimSpace(upstreamError.Code))
	message := strings.ToLower(strings.TrimSpace(upstreamError.Message))
	param := strings.ToLower(strings.TrimSpace(upstreamError.Param))
	if retryBody, reason, changed, err := removeOpenAIResponsesRejectedMessageID(body, responseBody); changed || err != nil {
		return retryBody, reason, changed, err
	}
	if code == "invalid_function_parameters" &&
		openAIResponsesToolParametersParamPattern.MatchString(param) &&
		openAIResponsesMissingSchemaTypePattern.MatchString(message) {
		retryBody, changed, err := sanitizeOpenAIResponsesToolParameterTypes(body)
		if err != nil {
			return nil, "", false, fmt.Errorf("repair rejected tool parameter root type: %w", err)
		}
		if changed {
			return retryBody, "tool parameter root type rejection", true, nil
		}
	}
	cacheOptionsMessageParam := openAIResponsesPromptCacheOptionsParamFromMessage(message)
	anyRejectedMessageParam := openAIResponsesAnyRejectedParamFromMessage(message)
	cacheOptionsParam := ""
	if openAIResponsesRejectedCacheOptionsParamPattern.MatchString(param) {
		if anyRejectedMessageParam == "" || anyRejectedMessageParam == param {
			cacheOptionsParam = param
		}
	} else if param == "" {
		cacheOptionsParam = cacheOptionsMessageParam
	}
	cacheOptionsRejected := code == "invalid_parameter" ||
		isExplicitOpenAIResponsesFieldRejection(code, message) ||
		cacheOptionsMessageParam != ""
	if cacheOptionsParam != "" && cacheOptionsRejected && gjson.GetBytes(body, "prompt_cache_options").Exists() {
		retryBody, changed, err := removeOpenAIPromptCacheConfiguration(body)
		if err != nil {
			return nil, "", false, fmt.Errorf("delete rejected prompt cache configuration: %w", err)
		}
		if !changed {
			return nil, "", false, nil
		}
		return retryBody, "prompt_cache_options parameter rejection", true, nil
	}
	cacheMessageParam := openAIResponsesCacheModelRejectionParamFromMessage(message)
	cacheParam := param
	if cacheParam == "" {
		cacheParam = cacheMessageParam
	}
	cacheParamMatchesMessage := cacheMessageParam == "" || cacheParam == cacheMessageParam
	cacheModelRejection := code == "invalid_parameter" || cacheMessageParam != ""
	if cacheParam != "" && cacheParamMatchesMessage && cacheModelRejection {
		if cacheParam == "prompt_cache_breakpoint" {
			retryBody, changed, err := removeOpenAIPromptCacheConfiguration(body)
			if err != nil {
				return nil, "", false, fmt.Errorf("delete rejected prompt_cache_breakpoint: %w", err)
			}
			if !changed {
				return nil, "", false, nil
			}
			return retryBody, "prompt_cache_breakpoint parameter rejection", true, nil
		}
		if index, ok := openAIResponsesRejectedCacheIndex(cacheParam); ok {
			return removeOpenAIResponsesRejectedCacheAtIndex(body, index)
		}
		if inputIndex, contentIndex, ok := openAIResponsesRejectedContentCacheIndex(cacheParam); ok {
			return removeOpenAIResponsesRejectedContentCacheAtIndex(body, inputIndex, contentIndex)
		}
	}
	if isExplicitOpenAIResponsesFieldRejection(code, message) {
		messageParam := openAIResponsesRejectedParamFromMessage(message)
		if param != "" && messageParam != "" && param != messageParam {
			return nil, "", false, nil
		}
		if param == "" {
			param = messageParam
		}
		if index, ok := openAIResponsesRejectedNamespaceIndex(param); ok {
			return removeOpenAIResponsesRejectedNamespaceAtIndex(body, index)
		}
		if index, ok := openAIResponsesRejectedStatusIndex(param); ok {
			return removeOpenAIResponsesRejectedStatusAtIndex(body, index)
		}
		if param == "max_output_tokens" && gjson.GetBytes(body, "max_output_tokens").Exists() {
			retryBody, err := sjson.DeleteBytes(body, "max_output_tokens")
			if err != nil {
				return nil, "", false, fmt.Errorf("delete rejected max_output_tokens: %w", err)
			}
			return retryBody, "max_output_tokens parameter rejection", true, nil
		}
		if param == "truncation" && gjson.GetBytes(body, "truncation").Exists() {
			retryBody, err := sjson.DeleteBytes(body, "truncation")
			if err != nil {
				return nil, "", false, fmt.Errorf("delete rejected truncation: %w", err)
			}
			return retryBody, "truncation parameter rejection", true, nil
		}
	}

	messageContentParam := openAIResponsesInvalidTypeParamFromMessage(message)
	contentParam := param
	if contentParam == "" {
		contentParam = messageContentParam
	}
	if index, ok := openAIResponsesRejectedContentIndex(contentParam); ok &&
		contentParam == messageContentParam && isExplicitOpenAIResponsesNullContentRejection(code, message) {
		return normalizeOpenAIResponsesRejectedNullContentAtIndex(body, index)
	}
	return nil, "", false, nil
}

func isExplicitOpenAIResponsesFieldRejection(code, message string) bool {
	switch strings.TrimSpace(code) {
	case "unknown_parameter", "unsupported_parameter":
		return true
	}
	return strings.Contains(message, "unknown parameter") ||
		strings.Contains(message, "unsupported parameter")
}

func openAIResponsesRejectedParamFromMessage(message string) string {
	match := openAIResponsesRejectedMessageParamPattern.FindStringSubmatch(strings.TrimSpace(message))
	if len(match) != 2 {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(match[1]))
}

// An exact length-zero rejection warrants an indexed diagnostic, never
// deleting the field or resending the turn. Only change the client error
// copy. Keep any recorded usage, output and response identifiers intact.
func sanitizeOpenAIRejectedInputArray(status int, payload []byte) ([]byte, bool) {
	if status != http.StatusBadRequest {
		return payload, false
	}
	rejected, ok := normalizeOpenAIUpstreamError(payload)
	if !ok || (rejected.StatusCode != 0 && rejected.StatusCode != http.StatusBadRequest) || rejected.Code != "array_above_max_length" || rejected.Param != openAIResponsesMaxZeroContentParamFromMessage(rejected.Message) {
		return payload, false
	}
	index, ok := openAIResponsesRejectedContentIndex(rejected.Param)
	if !ok {
		return payload, false
	}
	message := fmt.Sprintf("input[%d].content must be empty for this upstream protocol. Use compatible conversation history to preserve all input.", index)
	path := "error"
	if gjson.GetBytes(payload, "response.error").IsObject() {
		path = "response.error"
	}
	sanitized := fmt.Sprintf(`{"type":"invalid_request_error","code":"array_above_max_length","param":"input[%d].content","message":%q}`, index, message)
	updated, err := sjson.SetRawBytes(payload, path, []byte(sanitized))
	if err != nil {
		return payload, false
	}
	if gjson.GetBytes(payload, "message").Exists() {
		updated, err = sjson.SetBytes(updated, "message", message)
		if err != nil {
			return payload, false
		}
	}
	return updated, true
}

func openAIResponsesMaxZeroContentParamFromMessage(message string) string {
	match := openAIResponsesMaxZeroContentMessagePattern.FindStringSubmatch(strings.TrimSpace(message))
	if len(match) != 2 {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(match[1]))
}

func openAIResponsesInvalidTypeParamFromMessage(message string) string {
	match := openAIResponsesInvalidTypeMessageParamPattern.FindStringSubmatch(strings.TrimSpace(message))
	if len(match) != 2 {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(match[1]))
}

func openAIResponsesCacheModelRejectionParamFromMessage(message string) string {
	for _, pattern := range []*regexp.Regexp{
		openAIResponsesCacheModelRejectionPattern,
		openAIResponsesRejectedCacheMessagePattern,
	} {
		match := pattern.FindStringSubmatch(strings.TrimSpace(message))
		if len(match) == 2 {
			return strings.ToLower(strings.TrimSpace(match[1]))
		}
	}
	return ""
}

func openAIResponsesPromptCacheOptionsParamFromMessage(message string) string {
	for _, pattern := range []*regexp.Regexp{
		openAIResponsesRejectedCacheOptionsMessagePattern,
		openAIResponsesCacheOptionsModelRejectionPattern,
	} {
		match := pattern.FindStringSubmatch(strings.TrimSpace(message))
		if len(match) == 2 {
			return strings.ToLower(strings.TrimSpace(match[1]))
		}
	}
	return ""
}

func openAIResponsesAnyRejectedParamFromMessage(message string) string {
	match := openAIResponsesAnyRejectedMessageParamPattern.FindStringSubmatch(strings.TrimSpace(message))
	if len(match) != 2 {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(match[1]))
}

func isExplicitOpenAIResponsesNullContentRejection(code, message string) bool {
	code = strings.TrimSpace(code)
	return (code == "invalid_type" || code == "invalid_request_error" || code == "") &&
		openAIResponsesInvalidTypeMessageParamPattern.MatchString(strings.TrimSpace(message))
}

func openAIResponsesRejectedNamespaceIndex(param string) (int, bool) {
	return openAIResponsesRejectedInputIndex(openAIResponsesRejectedNamespaceParamPattern, param)
}

func openAIResponsesRejectedStatusIndex(param string) (int, bool) {
	return openAIResponsesRejectedInputIndex(openAIResponsesRejectedStatusParamPattern, param)
}

func openAIResponsesRejectedContentIndex(param string) (int, bool) {
	return openAIResponsesRejectedInputIndex(openAIResponsesRejectedContentParamPattern, param)
}

func openAIResponsesRejectedCacheIndex(param string) (int, bool) {
	return openAIResponsesRejectedInputIndex(openAIResponsesRejectedCacheParamPattern, param)
}

func openAIResponsesRejectedContentCacheIndex(param string) (int, int, bool) {
	match := openAIResponsesRejectedContentCacheParamPattern.FindStringSubmatch(strings.TrimSpace(param))
	if len(match) != 3 {
		return 0, 0, false
	}
	inputIndex, inputErr := strconv.Atoi(match[1])
	contentIndex, contentErr := strconv.Atoi(match[2])
	if inputErr != nil || contentErr != nil || inputIndex < 0 || contentIndex < 0 {
		return 0, 0, false
	}
	return inputIndex, contentIndex, true
}

func openAIResponsesRejectedInputIndex(pattern *regexp.Regexp, param string) (int, bool) {
	match := pattern.FindStringSubmatch(strings.TrimSpace(param))
	if len(match) != 2 {
		return 0, false
	}
	index, err := strconv.Atoi(match[1])
	if err == nil && index >= 0 {
		return index, true
	}
	return 0, false
}

// removeOpenAIResponsesRejectedStatusAtIndex drops the status field the
// upstream rejected, and the status of every other input item sharing the
// rejected item's type.
//
// The upstream names one offending index per response, but a replayed
// conversation routinely carries dozens of items of the same type, each with a
// status its schema does not accept. Clearing one index per round trip would
// need one retry per item and exhaust the bounded retry budget long before the
// request could succeed. Items of other types keep their status: the rejection
// only proves that this type has no status field.
func removeOpenAIResponsesRejectedStatusAtIndex(body []byte, index int) ([]byte, string, bool, error) {
	itemPath := fmt.Sprintf("input.%d", index)
	rejected := gjson.GetBytes(body, itemPath)
	if !rejected.IsObject() {
		return nil, "", false, nil
	}
	if !gjson.GetBytes(body, itemPath+".status").Exists() {
		return nil, "", false, nil
	}

	retryBody := body
	cleared := 0
	rejectedType := strings.TrimSpace(rejected.Get("type").String())
	if input := gjson.GetBytes(body, "input"); rejectedType != "" && input.IsArray() {
		// Deleting a field never shifts array indexes, so positions read from
		// the original body stay valid against the rewritten one.
		for itemIndex, item := range input.Array() {
			if !item.IsObject() || strings.TrimSpace(item.Get("type").String()) != rejectedType {
				continue
			}
			statusPath := fmt.Sprintf("input.%d.status", itemIndex)
			if !gjson.GetBytes(retryBody, statusPath).Exists() {
				continue
			}
			next, err := sjson.DeleteBytes(retryBody, statusPath)
			if err != nil {
				return nil, "", false, fmt.Errorf("delete rejected status at input[%d]: %w", itemIndex, err)
			}
			retryBody = next
			cleared++
		}
	}
	if cleared == 0 {
		// The rejected item carries no type to match on; fall back to clearing
		// just the index the upstream named.
		next, err := sjson.DeleteBytes(retryBody, itemPath+".status")
		if err != nil {
			return nil, "", false, fmt.Errorf("delete rejected status at input[%d]: %w", index, err)
		}
		retryBody = next
	}
	return retryBody, "indexed status parameter rejection", true, nil
}

func removeOpenAIResponsesRejectedCacheAtIndex(body []byte, index int) ([]byte, string, bool, error) {
	itemPath := fmt.Sprintf("input.%d", index)
	if !gjson.GetBytes(body, itemPath).IsObject() {
		return nil, "", false, nil
	}
	cachePath := itemPath + ".prompt_cache_breakpoint"
	if !gjson.GetBytes(body, cachePath).Exists() {
		return nil, "", false, nil
	}
	retryBody, err := sjson.DeleteBytes(body, cachePath)
	if err != nil {
		return nil, "", false, fmt.Errorf("delete rejected prompt_cache_breakpoint at input[%d]: %w", index, err)
	}
	return retryBody, "indexed prompt_cache_breakpoint parameter rejection", true, nil
}

func removeOpenAIResponsesRejectedContentCacheAtIndex(body []byte, inputIndex, contentIndex int) ([]byte, string, bool, error) {
	contentPath := fmt.Sprintf("input.%d.content.%d", inputIndex, contentIndex)
	if !gjson.GetBytes(body, contentPath).IsObject() {
		return nil, "", false, nil
	}
	cachePath := contentPath + ".prompt_cache_breakpoint"
	if !gjson.GetBytes(body, cachePath).Exists() {
		return nil, "", false, nil
	}
	retryBody, err := sjson.DeleteBytes(body, cachePath)
	if err != nil {
		return nil, "", false, fmt.Errorf(
			"delete rejected prompt_cache_breakpoint at input[%d].content[%d]: %w",
			inputIndex,
			contentIndex,
			err,
		)
	}
	return retryBody, "nested prompt_cache_breakpoint parameter rejection", true, nil
}

func normalizeOpenAIResponsesRejectedNullContentAtIndex(body []byte, index int) ([]byte, string, bool, error) {
	itemPath := fmt.Sprintf("input.%d", index)
	item := gjson.GetBytes(body, itemPath)
	content := gjson.GetBytes(body, itemPath+".content")
	if !item.IsObject() || !content.Exists() || content.Type != gjson.Null {
		return nil, "", false, nil
	}

	itemType := strings.ToLower(strings.TrimSpace(item.Get("type").String()))
	role := strings.TrimSpace(item.Get("role").String())
	contentPath := itemPath + ".content"
	switch {
	case itemType == "reasoning":
		retryBody, err := sjson.DeleteBytes(body, contentPath)
		if err != nil {
			return nil, "", false, fmt.Errorf("delete rejected null content at input[%d]: %w", index, err)
		}
		return retryBody, "indexed reasoning null content rejection", true, nil
	case itemType == "message" || role != "":
		retryBody, err := sjson.SetBytes(body, contentPath, "")
		if err != nil {
			return nil, "", false, fmt.Errorf("normalize rejected null content at input[%d]: %w", index, err)
		}
		return retryBody, "indexed message null content rejection", true, nil
	default:
		return nil, "", false, nil
	}
}

func removeOpenAIResponsesRejectedNamespaceAtIndex(body []byte, index int) ([]byte, string, bool, error) {
	itemPath := fmt.Sprintf("input.%d", index)
	item := gjson.GetBytes(body, itemPath)
	itemType := strings.ToLower(strings.TrimSpace(item.Get("type").String()))
	switch itemType {
	case "function_call", "tool_call", "custom_tool_call", "mcp_tool_call":
	case "function_call_output":
		if !isCodexExternalMessageOutputItem(item) {
			return nil, "", false, nil
		}
	default:
		return nil, "", false, nil
	}

	namespacePath := itemPath + ".namespace"
	if !gjson.GetBytes(body, namespacePath).Exists() {
		return nil, "", false, nil
	}
	retryBody, err := sjson.DeleteBytes(body, namespacePath)
	if err != nil {
		return nil, "", false, fmt.Errorf("delete rejected namespace at input[%d]: %w", index, err)
	}
	return retryBody, "indexed namespace parameter rejection", true, nil
}
