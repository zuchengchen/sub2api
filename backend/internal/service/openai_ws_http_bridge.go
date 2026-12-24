package service

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/apicompat"
	"github.com/Wei-Shaw/sub2api/internal/pkg/codextransport"
	coderws "github.com/coder/websocket"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

const (
	openAIWSClientReadLimitBytesDefault     int64 = 64 * 1024 * 1024
	openAIWSHTTPBridgeThresholdBytesDefault int64 = 15 * 1024 * 1024
	openAIWSHTTPBridgeErrorBodyLimitBytes         = 64 * 1024
)

const openAIWSHTTPBridgeToolStateContextKey = "openai_ws_http_bridge_tool_state"

type openAIWSHTTPBridgeToolState struct {
	ClientMapping apicompat.ResponsesClientToolMapping
	LoweredTools  json.RawMessage
}

func openAIWSHTTPBridgeToolStateFromContext(c *gin.Context) (openAIWSHTTPBridgeToolState, bool) {
	if c == nil {
		return openAIWSHTTPBridgeToolState{}, false
	}
	value, ok := c.Get(openAIWSHTTPBridgeToolStateContextKey)
	state, typed := value.(openAIWSHTTPBridgeToolState)
	return state, ok && typed
}

func setOpenAIWSHTTPBridgeToolState(c *gin.Context, state openAIWSHTTPBridgeToolState) {
	if c == nil {
		return
	}
	state.LoweredTools = append(json.RawMessage(nil), state.LoweredTools...)
	c.Set(openAIWSHTTPBridgeToolStateContextKey, state)
}

func decodeOpenAIWSHTTPBridgeLoweredTools(raw json.RawMessage) []any {
	if len(raw) == 0 {
		return nil
	}
	var tools []any
	if err := json.Unmarshal(raw, &tools); err != nil {
		return nil
	}
	return tools
}

func openAIWSHTTPBridgeRawField(body []byte, name string) (json.RawMessage, bool) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		return nil, false
	}
	raw, present := fields[name]
	return append(json.RawMessage(nil), raw...), present
}

func openAIWSHTTPBridgeToolUpstreamName(account *Account) string {
	if account != nil && account.Platform == PlatformGrok {
		return "Grok WS HTTP bridge"
	}
	return "OpenAI WS HTTP bridge"
}

// ResolveOpenAIWSClientFirstMessageTimeout returns the effective client ingress deadline.
func ResolveOpenAIWSClientFirstMessageTimeout(cfg *config.Config) time.Duration {
	seconds := config.DefaultOpenAIWSClientFirstMessageTimeoutSeconds
	if cfg != nil && cfg.Gateway.OpenAIWS.ClientFirstMessageTimeoutSeconds > 0 {
		seconds = cfg.Gateway.OpenAIWS.ClientFirstMessageTimeoutSeconds
	}
	return time.Duration(seconds) * time.Second
}

func ResolveOpenAIWSClientReadLimitBytes(cfg *config.Config) int64 {
	if cfg == nil || cfg.Gateway.OpenAIWS.ClientReadLimitBytes <= 0 {
		return openAIWSClientReadLimitBytesDefault
	}
	return cfg.Gateway.OpenAIWS.ClientReadLimitBytes
}

func (s *OpenAIGatewayService) openAIWSHTTPBridgeEnabled() bool {
	return s != nil && s.cfg != nil && s.cfg.Gateway.OpenAIWS.HTTPBridgeEnabled
}

func (s *OpenAIGatewayService) shouldBridgeOpenAIWSHTTP(account *Account, payloadBytes int, previousResponseID string) bool {
	if account != nil && account.Platform == PlatformGrok {
		return true
	}
	if !s.openAIWSHTTPBridgeEnabled() {
		return false
	}
	if strings.TrimSpace(previousResponseID) != "" {
		return false
	}
	threshold, _ := s.openAIWSHTTPBridgeThreshold(account)
	return threshold > 0 && int64(payloadBytes) >= threshold
}

func (s *OpenAIGatewayService) shouldBridgeOpenAIWSPassthroughFirstMessage(account *Account, payload []byte) bool {
	if account != nil && account.Platform == PlatformGrok {
		return true
	}
	if !s.openAIWSHTTPBridgeEnabled() {
		return false
	}
	if threshold, _ := s.openAIWSHTTPBridgeThreshold(account); int64(len(payload)) < threshold {
		return false
	}
	if !json.Valid(payload) {
		return false
	}

	i := skipOpenAIWSJSONSpace(payload, 0)
	if i >= len(payload) || payload[i] != '{' {
		return false
	}
	i++
	eventType := "response.create"
	previousResponseID := ""
	typeSeen, previousResponseIDSeen := false, false
	for {
		i = skipOpenAIWSJSONSpace(payload, i)
		if payload[i] == '}' {
			break
		}
		keyStart := i
		keyEnd := scanOpenAIWSJSONString(payload, keyStart)
		i = skipOpenAIWSJSONSpace(payload, keyEnd)
		i++ // json.Valid guarantees the colon.
		i = skipOpenAIWSJSONSpace(payload, i)
		valueStart := i
		i = skipOpenAIWSJSONValue(payload, i)

		key := ""
		// A critical key is at most 20 decoded bytes. The generous encoded bound
		// covers escaped spellings without allocating attacker-sized key strings.
		if keyEnd-keyStart <= 128 {
			_ = json.Unmarshal(payload[keyStart:keyEnd], &key)
		}
		switch key {
		case "type":
			if typeSeen {
				return false
			}
			typeSeen = true
			var value *string
			if err := json.Unmarshal(payload[valueStart:i], &value); err != nil {
				return false
			}
			if value == nil || strings.TrimSpace(*value) == "" {
				eventType = "response.create"
			} else {
				eventType = strings.TrimSpace(*value)
			}
		case "previous_response_id":
			if previousResponseIDSeen {
				return false
			}
			previousResponseIDSeen = true
			var value *string
			if err := json.Unmarshal(payload[valueStart:i], &value); err != nil {
				return false
			}
			if value != nil {
				previousResponseID = strings.TrimSpace(*value)
			}
		}
		i = skipOpenAIWSJSONSpace(payload, i)
		if payload[i] == ',' {
			i++
		}
	}
	return eventType == "response.create" && previousResponseID == ""
}

func skipOpenAIWSJSONSpace(payload []byte, i int) int {
	for i < len(payload) {
		switch payload[i] {
		case ' ', '\t', '\r', '\n':
			i++
		default:
			return i
		}
	}
	return i
}

func scanOpenAIWSJSONString(payload []byte, i int) int {
	for i++; i < len(payload); i++ {
		switch payload[i] {
		case '\\':
			i++
		case '"':
			return i + 1
		}
	}
	return len(payload)
}

func skipOpenAIWSJSONValue(payload []byte, i int) int {
	if payload[i] == '"' {
		return scanOpenAIWSJSONString(payload, i)
	}
	if payload[i] != '{' && payload[i] != '[' {
		for i < len(payload) && payload[i] != ',' && payload[i] != '}' {
			i++
		}
		return i
	}
	depth := 0
	for ; i < len(payload); i++ {
		switch payload[i] {
		case '"':
			i = scanOpenAIWSJSONString(payload, i) - 1
		case '{', '[':
			depth++
		case '}', ']':
			depth--
			if depth == 0 {
				return i + 1
			}
		}
	}
	return len(payload)
}

func prepareOpenAIWSHTTPBridgeBody(account *Account, payload []byte) ([]byte, error) {
	var body map[string]any
	if err := decodeOpenAIJSONUseNumber(payload, &body); err != nil {
		return nil, err
	}
	if body == nil {
		return nil, errors.New("response.create payload must be a JSON object")
	}
	delete(body, "type")
	delete(body, "generate")
	if account != nil && account.IsOpenAI() {
		delete(body, "stop")
	}
	if account != nil && account.Platform == PlatformOpenAI && !account.IsOpenAIApiKey() &&
		strings.TrimSpace(firstNonEmptyString(body["previous_response_id"])) != "" {
		return nil, &OpenAIContinuationContextError{Param: "previous_response_id"}
	}
	if account == nil || account.Platform != PlatformOpenAI {
		delete(body, "previous_response_id")
	}
	if isCodexOAuthAccount(account) {
		if metadata, ok := body["client_metadata"].(map[string]any); ok {
			delete(metadata, "x-codex-ws-stream-request-start-ms")
		}
	}
	deleteOpenAIResponsesNoneReasoningEffortFromObject(account, body)
	body["stream"] = true
	encoded, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	if isCodexOAuthAccount(account) {
		encoded, _ = reorderCodexRequestTopLevelJSON(encoded)
	}
	return encoded, nil
}

type openAIWSToolCallReplayCollector struct {
	reserve            func(int) bool
	disabled, overflow bool
	items              []json.RawMessage
	seen               map[string]struct{}
	allItems           []json.RawMessage
	allSeen            map[string]int
	allBytes           int
	pendingOutput      map[string]struct{}
	unidentifiedOutput bool
	terminalOutput     bool
	terminalSeen       bool
	invalidOutput      bool
	outputPositions    map[int]string
	itemPositions      map[string]int
	unindexedDone      bool
}

func (c *openAIWSToolCallReplayCollector) AddEvent(eventType string, message []byte) {
	if c.disabled || c.overflow {
		return
	}
	if len(message) > openAIContinuationProofMaxBytes {
		c.invalidOutput = true
		return
	}
	if strings.HasSuffix(eventType, ".delta") || eventType == "response.output_item.added" {
		if !openAIUnambiguousJSONObject(message) {
			c.invalidOutput = true
			return
		}
		id := gjson.GetBytes(message, "item_id").String()
		if id == "" {
			id = gjson.GetBytes(message, "item.id").String()
		}
		if id == "" {
			c.unidentifiedOutput = true
		} else {
			if c.pendingOutput == nil {
				c.pendingOutput = make(map[string]struct{})
			}
			if len(c.pendingOutput) >= openAIContinuationProofMaxItems || len(id) > openAIContinuationProofMaxID {
				c.invalidOutput = true
			} else {
				c.pendingOutput[id] = struct{}{}
				c.observeOutputPosition(message, id, false)
			}
		}
	}
	switch strings.TrimSpace(eventType) {
	case "response.output_item.done":
		if !openAIUnambiguousJSONObject(message) {
			c.invalidOutput = true
			return
		}
		item := gjson.GetBytes(message, "item")
		delete(c.pendingOutput, item.Get("id").String())
		c.observeOutputPosition(message, openAIReplayItemKey(item), true)
		c.addAllItem(item)
		c.addItem(item)
	case "response.completed", "response.done":
		c.terminalSeen = true
		if !openAIUnambiguousJSONObject(message) {
			c.invalidOutput = true
			return
		}
		output := gjson.GetBytes(message, "response.output")
		if !output.IsArray() {
			return
		}
		c.terminalOutput = true
		// An unrelated terminal item cannot account for an earlier output
		// event whose identity was missing. Preserve that uncertainty.
		for i, item := range output.Array() {
			key := openAIReplayItemKey(item)
			if position, found := c.itemPositions[key]; found && position != i {
				c.invalidOutput = true
			}
			if observed, found := c.outputPositions[i]; found && observed != key {
				c.invalidOutput = true
			}
			delete(c.pendingOutput, item.Get("id").String())
			c.addAllItem(item)
			c.addItem(item)
		}
		if len(output.Array()) != len(c.allItems) {
			// A terminal array that omits an observed item (or repeats an item)
			// cannot prove that the accumulated output is a complete sequence.
			c.invalidOutput = true
		} else if !c.invalidOutput {
			// The terminal output array defines conversation order even when
			// parallel output_item.done events arrived in another order.
			for i, item := range output.Array() {
				c.allItems[i] = json.RawMessage(append([]byte(nil), item.Raw...))
				c.allSeen[openAIReplayItemKey(item)] = i
			}
		}
	}
}

func (c *openAIWSToolCallReplayCollector) Complete() bool {
	return !c.disabled && !c.overflow && c.terminalSeen && (c.terminalOutput || c.completeSparseOutputPositions()) && len(c.pendingOutput) == 0 && !c.unidentifiedOutput && !c.invalidOutput
}

// A sparse terminal has no canonical array. Only a bounded, continuous series
// of indexed done items establishes its order. Arrival order is insufficient.
func (c *openAIWSToolCallReplayCollector) completeSparseOutputPositions() bool {
	if c.unindexedDone || len(c.allItems) == 0 || len(c.outputPositions) != len(c.allItems) {
		return false
	}
	for position := range c.allItems {
		key, found := c.outputPositions[position]
		if !found {
			return false
		}
		if _, found := c.allSeen[key]; !found {
			return false
		}
	}
	return true
}

func (c *openAIWSToolCallReplayCollector) observeOutputPosition(message []byte, key string, done bool) {
	value := gjson.GetBytes(message, "output_index")
	if !value.Exists() {
		if done {
			c.unindexedDone = true
		}
		return
	}
	position, err := strconv.Atoi(value.Raw)
	if value.Type != gjson.Number || err != nil || position < 0 || position >= openAIContinuationProofMaxItems || key == "" {
		c.invalidOutput = true
		return
	}
	if c.outputPositions == nil {
		c.outputPositions = make(map[int]string)
		c.itemPositions = make(map[string]int)
	}
	if previous, exists := c.outputPositions[position]; exists && previous != key {
		c.invalidOutput = true
		return
	}
	if previous, exists := c.itemPositions[key]; exists && previous != position {
		c.invalidOutput = true
		return
	}
	c.outputPositions[position], c.itemPositions[key] = key, position
}

func openAIReplayItemKey(item gjson.Result) string {
	key := strings.TrimSpace(item.Get("id").String())
	if key == "" {
		key = strings.TrimSpace(item.Get("call_id").String())
	}
	if key == "" {
		key = strings.TrimSpace(item.Raw)
	}
	return key
}

// Items/AllItems 返回浅拷贝头数组；正文由 collector 独立分配且此后不可变，
// 调用方按 replay 所有权不变式共享持有。
func (c *openAIWSToolCallReplayCollector) Items() []json.RawMessage {
	return slices.Clone(c.items)
}

func (c *openAIWSToolCallReplayCollector) AllItems() []json.RawMessage {
	if !c.terminalOutput && c.completeSparseOutputPositions() && !c.invalidOutput {
		items := make([]json.RawMessage, len(c.allItems))
		for position := range items {
			items[position] = c.allItems[c.allSeen[c.outputPositions[position]]]
		}
		return items
	}
	return slices.Clone(c.allItems)
}

func openAIWSHTTPBridgeReplayOutputItems(items []json.RawMessage) []json.RawMessage {
	replayable := make([]json.RawMessage, 0, len(items))
	for _, item := range items {
		// Stateless HTTP replay needs the reasoning ciphertext; an ID alone
		// refers to upstream state that store=false does not retain.
		if gjson.GetBytes(item, "type").String() == "reasoning" &&
			strings.TrimSpace(gjson.GetBytes(item, "encrypted_content").String()) == "" {
			continue
		}
		replayable = append(replayable, item)
	}
	return replayable
}

// Like Codex's history insertion, attach the originating turn to newly received
// output items. Same-account replay uses projected identity; failover history
// uses the original client identity so the next account can scope it once.
func codexBridgeOutputTurnReferences(items []json.RawMessage, source []byte) ([]json.RawMessage, error) {
	turn := gjson.GetBytes(source, "client_metadata.turn_id").String()
	if len(items) == 0 {
		return items, nil
	}
	result := slices.Clone(items)
	for i, item := range result {
		next := item
		kind := gjson.GetBytes(item, "type").String()
		if kind == "reasoning" {
			// Fixed bfdbf01 models.rs:1112-1120,1790-1796 serializes
			// absent/None content as null, but omits empty typed arrays.
			content := gjson.GetBytes(item, "content")
			var err error
			if !content.Exists() {
				next, err = sjson.SetRawBytes(next, "content", []byte("null"))
			} else if content.IsArray() {
				hasReasoningText, knownContent := false, true
				content.ForEach(func(_, part gjson.Result) bool {
					switch part.Get("type").String() {
					case "reasoning_text":
						hasReasoningText = true
					case "text":
					default:
						knownContent = false
					}
					return true
				})
				if knownContent && !hasReasoningText {
					next, err = sjson.DeleteBytes(next, "content")
				}
			}
			if err != nil {
				return nil, err
			}
		}
		// Compaction is installed by replace_compacted_history rather than
		// ordinary history insertion, so it retains its original metadata.
		if kind != "compaction" && turn != "" && gjson.GetBytes(next, "internal_chat_message_metadata_passthrough.turn_id").String() == "" {
			var err error
			next, err = sjson.SetBytes(next, "internal_chat_message_metadata_passthrough.turn_id", turn)
			if err != nil {
				return nil, err
			}
		}
		result[i] = next
	}
	return result, nil
}

func (c *openAIWSToolCallReplayCollector) addAllItem(item gjson.Result) {
	if !item.Exists() || item.Type != gjson.JSON {
		c.invalidOutput = true
		return
	}
	raw := strings.TrimSpace(item.Raw)
	if raw == "" || !strings.HasPrefix(raw, "{") || strings.TrimSpace(item.Get("type").String()) == "" {
		c.invalidOutput = true
		return
	}
	if len(raw) > openAIContinuationProofMaxBytes || !openAIUnambiguousJSONObject([]byte(raw)) {
		c.invalidOutput = true
		return
	}
	key := openAIReplayItemKey(item)
	if c.allSeen == nil {
		c.allSeen = make(map[string]int)
	}
	if index, ok := c.allSeen[key]; ok {
		if string(c.allItems[index]) != raw && !bytes.Equal(normalizeOpenAIWSJSONForCompareOrRaw(c.allItems[index]), normalizeOpenAIWSJSONForCompareOrRaw([]byte(raw))) {
			c.invalidOutput = true
		}
		return
	}
	if len(c.allItems) >= openAIContinuationProofMaxItems || c.allBytes > openAIContinuationProofMaxBytes-len(raw) {
		c.invalidOutput = true
		return
	}
	if c.overflow || c.disabled {
		return
	}
	if c.reserve != nil && !c.reserve(len(raw)+responsesWSBridgeHistoryItemOverhead) {
		c.overflow = true
		return
	}
	c.allSeen[key] = len(c.allItems)
	c.allBytes += len(raw)
	c.allItems = append(c.allItems, json.RawMessage(raw))
}

func (c *openAIWSToolCallReplayCollector) addItem(item gjson.Result) {
	if c.invalidOutput {
		return
	}
	if !item.Exists() || item.Type != gjson.JSON {
		return
	}
	raw := strings.TrimSpace(item.Raw)
	if raw == "" || !strings.HasPrefix(raw, "{") {
		return
	}
	if !isCodexToolCallContextItemType(item.Get("type").String()) {
		return
	}
	key := strings.TrimSpace(item.Get("id").String())
	if key == "" {
		key = strings.TrimSpace(item.Get("call_id").String())
	}
	if key == "" {
		key = raw
	}
	if _, ok := c.seen[key]; ok {
		return
	}
	if len(c.items) >= openAIContinuationProofMaxItems {
		c.invalidOutput = true
		return
	}
	if c.overflow || c.disabled {
		return
	}
	if c.reserve != nil && !c.reserve(len(raw)+responsesWSBridgeHistoryItemOverhead) {
		c.overflow = true
		return
	}
	if c.seen == nil {
		c.seen = make(map[string]struct{})
	}
	c.seen[key] = struct{}{}
	c.items = append(c.items, json.RawMessage(raw))
}

func buildOpenAIWSHTTPBridgeErrorEvent(statusCode int, message string) []byte {
	message = strings.TrimSpace(message)
	if message == "" {
		message = http.StatusText(statusCode)
	}
	if message == "" {
		message = "upstream request failed"
	}
	event := map[string]any{
		"type":            "error",
		"sequence_number": 0,
		"status":          statusCode,
		"error": map[string]any{
			"type":    "upstream_error",
			"message": message,
		},
	}
	body, err := json.Marshal(event)
	if err != nil {
		return []byte(`{"type":"error","sequence_number":0,"error":{"type":"upstream_error","message":"upstream request failed"}}`)
	}
	return body
}

// buildOpenAIWSHTTPBridgeFailedEvent synthesizes response.failed for a turn that
// ended on a bare error. created_at and sequence_number are always written:
// strict clients (grok-build, Codex) reject the frame without them.
func buildOpenAIWSHTTPBridgeFailedEvent(responseID, model string, createdAt int64, source []byte, fallbackMessage string) []byte {
	if isOpenAIModelUnavailableTerminalEvent(source) {
		return buildOpenAIResponseFailedEvent(responseID, model, createdAt, source, fallbackMessage)
	}
	errorType := strings.TrimSpace(gjson.GetBytes(source, "error.type").String())
	if errorType == "" {
		errorType = strings.TrimSpace(gjson.GetBytes(source, "response.error.type").String())
	}
	code := strings.TrimSpace(gjson.GetBytes(source, "error.code").String())
	if code == "" {
		code = strings.TrimSpace(gjson.GetBytes(source, "response.error.code").String())
	}
	if code == "" {
		code = "upstream_error"
	}
	message := extractOpenAISSEErrorMessage(source)
	if message == "" {
		message = strings.TrimSpace(fallbackMessage)
	}
	if message == "" {
		message = "Upstream response failed"
	}
	errorBody := map[string]any{"code": code, "message": message}
	if errorType != "" {
		errorBody["type"] = errorType
	}
	if createdAt <= 0 {
		createdAt = time.Now().Unix()
	}
	sequenceNumber := openAIResponsesFailedSequenceNumber(source)
	response := map[string]any{
		"id": responseID, "object": "response", "created_at": createdAt, "status": "failed",
		"output": []any{}, "error": errorBody,
	}
	if model = strings.TrimSpace(model); model != "" {
		response["model"] = model
	}
	body, err := json.Marshal(map[string]any{"type": "response.failed", "sequence_number": sequenceNumber, "response": response})
	if err != nil {
		return []byte(`{"type":"response.failed","sequence_number":` + strconv.FormatInt(sequenceNumber, 10) +
			`,"response":{"object":"response","created_at":` + strconv.FormatInt(createdAt, 10) +
			`,"status":"failed","output":[],"error":{"code":"upstream_error","message":"Upstream response failed"}}}`)
	}
	return body
}

type openAIWSIngressStartKey struct{}

func (s *OpenAIGatewayService) proxyOpenAIWSHTTPBridgeTurn(
	ctx context.Context,
	c *gin.Context,
	account *Account,
	token string,
	payload []byte,
	payloadBytes int,
	originalModel string,
	imageBillingModel string,
	imageSizeTier string,
	imageInputSize string,
	grokCacheIdentity string,
	turn int,
	replayCollector *openAIWSToolCallReplayCollector,
	writeClientMessage func([]byte) error,
) (*OpenAIForwardResult, error) {
	if s == nil {
		return nil, errors.New("service is nil")
	}
	if s.httpUpstream == nil {
		return nil, errors.New("openai http upstream is nil")
	}
	if account == nil {
		return nil, errors.New("account is nil")
	}
	if writeClientMessage == nil {
		return nil, errors.New("client websocket writer is nil")
	}
	// Bridge payloads may already include compatibility rewrites. Clear a
	// previous turn's provenance without guessing that final tools were
	// declared by this client; untracked search is diagnosed as unknown.
	ResetOpenAIResponsesValidationSearchSources(c)
	if c != nil {
		c.Set(openAIClientToolsObservedKey, false)
	}
	setOpenAIImageOutputRequest(c, payload)
	responseModelObserver := &upstreamResponseModelObserver{}

	body, err := prepareOpenAIWSHTTPBridgeBody(account, payload)
	if err != nil {
		return nil, fmt.Errorf("prepare http bridge body: %w", err)
	}
	initialReplayInput := parseRawJSONView(body).Get("input").Raw
	grokIntentSourceBody := append([]byte(nil), body...)
	tools := parseRawJSONView(body).Get("tools")
	explicitTools := tools.Exists()
	grokExplicitToolIntent := account.Platform == PlatformGrok && hasGrokResponsesToolIntent(grokIntentSourceBody)
	var clientToolMapping apicompat.ResponsesClientToolMapping
	functionToolUpstream := (account.Platform == PlatformOpenAI && account.Type == AccountTypeAPIKey) || account.Platform == PlatformGrok
	if functionToolUpstream {
		inheritedState, _ := openAIWSHTTPBridgeToolStateFromContext(c)
		// An explicit tools field replaces the inherited mapping. With no
		// effective declarations the API-key adapter forwards native history.
		lowersHistory := (tools.IsArray() && tools.Get("0").Exists()) || (!explicitTools && hasResponsesClientToolMapping(inheritedState.ClientMapping))
		if account.Platform == PlatformGrok || lowersHistory {
			if validationErr := codexExecNotificationConversionError(body); validationErr != nil {
				setOpsUpstreamError(c, http.StatusBadRequest, validationErr.Error(), "")
				if writeErr := writeClientMessage(buildOpenAIProtocolValidationWSEvent(validationErr)); writeErr != nil {
					return nil, writeErr
				}
				return nil, NewOpenAIWSClientCloseError(coderws.StatusPolicyViolation, "invalid request parameter", validationErr)
			}
		}
		if account.Platform == PlatformGrok {
			body, err = sanitizeGrokResponsesInput(body)
			if err != nil {
				return nil, fmt.Errorf("sanitize Grok WS HTTP bridge input: %w", err)
			}
		}
		inheritedLoweredTools := decodeOpenAIWSHTTPBridgeLoweredTools(inheritedState.LoweredTools)
		body, clientToolMapping, err = adaptResponsesClientToolsForFunctionUpstreamWithMapping(
			body,
			openAIWSHTTPBridgeToolUpstreamName(account),
			account.Platform == PlatformGrok,
			inheritedState.ClientMapping,
			inheritedLoweredTools,
		)
		if err != nil {
			return nil, fmt.Errorf("adapt %s client tools: %w", openAIWSHTTPBridgeToolUpstreamName(account), err)
		}
		if account.Platform == PlatformGrok && !explicitTools && !grokExplicitToolIntent && len(inheritedLoweredTools) > 0 && hasGrokResponsesToolIntent(body) {
			// This continuation omitted tools, so the pre-adapter source cannot
			// represent the effective inherited declarations. Cache routing must
			// see the rehydrated tool intent or it will replace client functions
			// with the native-search tool-free route. Explicit current-turn tool
			// intent still uses the original pre-sanitization source above.
			grokIntentSourceBody = append(grokIntentSourceBody[:0], body...)
		}
		loweredTools := inheritedState.LoweredTools
		if currentTools, present := openAIWSHTTPBridgeRawField(body, "tools"); present {
			loweredTools = currentTools
		}
		setOpenAIWSHTTPBridgeToolState(c, openAIWSHTTPBridgeToolState{
			ClientMapping: clientToolMapping,
			LoweredTools:  loweredTools,
		})
	}
	// The bridge can expand a proven delta before reaching this point. Select
	// the protocol from the actual history that will be sent over HTTP.
	bridgeModel := gjson.GetBytes(body, "model").String()
	if account.IsOpenAIOAuthLike() {
		body, err = prepareOpenAIFinalWSProtocol(c, account, bridgeModel, body, false)
	} else if openAIResponsesLiteForNormalization(account, bridgeModel, "", payload) {
		recordOpenAIFinalProtocolDiagnostic(c, account, bridgeModel, "", body)
		body, _, err = normalizeOpenAIResponsesLitePayloadForAccount(body, account)
	}
	if err != nil {
		setOpsUpstreamError(c, http.StatusBadRequest, err.Error(), "")
		if writeErr := writeClientMessage(buildOpenAIProtocolValidationWSEvent(err)); writeErr != nil {
			return nil, writeErr
		}
		return nil, NewOpenAIWSClientCloseError(coderws.StatusPolicyViolation, "invalid request parameter", err)
	}

	buildUpstreamRequest := func(requestBody []byte) (*http.Request, error) {
		upstreamCtx, releaseUpstreamCtx := detachUpstreamContext(ctx)
		defer releaseUpstreamCtx()
		var upstreamReq *http.Request
		var buildErr error
		if account.Platform == PlatformGrok {
			upstreamReq, buildErr = buildGrokResponsesRequest(upstreamCtx, c, account, requestBody, token, grokCacheIdentity, s.cfg, s.settingService)
		} else {
			upstreamReq, buildErr = s.buildUpstreamRequestOpenAIPassthrough(upstreamCtx, c, account, requestBody, token)
		}
		if buildErr != nil {
			return nil, buildErr
		}
		markerSource := payload
		if account.IsOpenAIOAuthLike() {
			// The HTTP builder removes any inherited Upgrade header for a
			// standard-only attempt. Project this OAuth turn's final declaration.
			markerSource = requestBody
		}
		if account.Platform != PlatformGrok && isOpenAIResponsesLiteWebSocketPayload(markerSource) {
			upstreamReq.Header.Set(responsesLiteHeader, "true")
		}
		return upstreamReq, nil
	}
	if account.Platform == PlatformGrok {
		upstreamModel := resolveGrokWSUpstreamModel(account, body, originalModel)
		body, err = patchGrokResponsesBody(body, upstreamModel)
		if err != nil {
			return nil, err
		}
		grokMixedCacheIntentBody := append([]byte(nil), body...)
		body, err = applyGrokResponsesCacheIdentity(body, grokIntentSourceBody, grokCacheIdentity, account.IsGrokOAuth())
		if err != nil {
			return nil, fmt.Errorf("apply grok prompt cache identity: %w", err)
		}
		body, err = applyGrokFreeRequestToolCacheRoute(c, body, grokMixedCacheIntentBody, account, grokCacheIdentity)
		if err != nil {
			return nil, fmt.Errorf("apply grok Free function-tool cache route: %w", err)
		}
	}
	actualModel := strings.TrimSpace(gjson.GetBytes(body, "model").String())
	if actualModel == "" {
		actualModel = canonicalOpenAIAccountSchedulingModel(account, originalModel)
	}
	if validationErr := validateOpenAIOAuthFinalRequest(c, account, actualModel, "", body); validationErr != nil {
		setOpsUpstreamError(c, http.StatusBadRequest, validationErr.Error(), "")
		if writeErr := writeClientMessage(buildOpenAIProtocolValidationWSEvent(validationErr)); writeErr != nil {
			return nil, writeErr
		}
		return nil, NewOpenAIWSClientCloseError(coderws.StatusPolicyViolation, "invalid request parameter", validationErr)
	}
	SetOpsUpstreamModel(c, actualModel)

	proxyURL := ""
	if account.ProxyID != nil && account.Proxy != nil {
		proxyURL = account.Proxy.URL()
	}
	if c != nil {
		c.Set("openai_passthrough", true)
		c.Set("openai_ws_http_bridge", true)
	}

	turnStart := time.Now()
	receivedAt, ok := ctx.Value(openAIWSIngressStartKey{}).(time.Time)
	if !ok || receivedAt.IsZero() {
		receivedAt = turnStart
	}
	rejectedFieldRetryState := openAIResponsesRejectedFieldRetryStateForRequest(c, body)
	var resp *http.Response
	httpAttempt := 0
	// A terminal-only field repair returns here with its updated wire body.
	// Keep one state/budget across HTTP errors and HTTP-200 SSE rejections.
retryHTTPBridge:
	for {
		upstreamReq, buildErr := buildUpstreamRequest(body)
		if buildErr != nil {
			return nil, buildErr
		}
		httpAttempt++
		resp, err = s.doOpenAIInferenceUpstream(upstreamReq, proxyURL, account, actualModel)
		if err != nil {
			if turn == 1 {
				return nil, s.handleOpenAIUpstreamTransportError(ctx, c, account, err, true)
			}
			safeErr := sanitizeUpstreamErrorMessage(err.Error())
			clientError := buildOpenAIWSHTTPBridgeErrorEvent(http.StatusBadGateway, "Upstream request failed")
			if writeErr := writeClientMessage(clientError); writeErr == nil {
				markOpenAIWSClientVisibleFailure(c, "error", clientError)
			}
			return nil, fmt.Errorf("upstream http bridge request failed: %s", safeErr)
		}
		if resp.StatusCode < 400 {
			responseModelObserver.adoptOpenAICodexTicketWatch(c)
			s.observeOpenAICodexTicketResponseHeader(c, resp.Header)
			break
		}

		respBody, readErr := io.ReadAll(io.LimitReader(resp.Body, openAIWSHTTPBridgeErrorBodyLimitBytes+1))
		completeBody := readErr == nil && len(respBody) <= openAIWSHTTPBridgeErrorBodyLimitBytes
		if len(respBody) > openAIWSHTTPBridgeErrorBodyLimitBytes {
			respBody = respBody[:openAIWSHTTPBridgeErrorBodyLimitBytes]
		}
		_ = resp.Body.Close()
		if completeBody && account.Platform == PlatformOpenAI && openAIMissingReasoningHTTPItemID(resp.StatusCode, respBody) != "" {
			var partial *OpenAIForwardResult
			if usage, ok := extractOpenAIUsageFromJSONBytes(respBody); ok && openAIUsageHasTokens(&usage) {
				partial = openAIMeteredErrorPartialResult(c, resp, respBody, originalModel, &usage)
				stampOpenAIModelErrorPartialResult(c, partial, body, originalModel, originalModel, actualModel, true, turnStart)
				partial.OpenAIWSMode = true
			}
			if canceled := openAINativeWSCanceled(ctx); canceled != nil {
				return partial, canceled
			}
			recordOpenAIMissingReasoning(c, account, true, resp.Header.Get("x-request-id"), "http_error", resp.StatusCode, respBody)
			missing := openAINativeWSMissingContext{raw: respBody}
			return partial, missing.finish(c, "", originalModel, false, false, writeClientMessage)
		}
		appendOpenAIResponsesValidationDiagnostic(c, account, body, respBody, resp, httpAttempt)
		markOpenAICyberPolicyEvent(c, respBody, resp.StatusCode, nil)
		// Explicit usage and tool/output evidence independently prevent a
		// replay. Only actual usage creates a billable partial result.
		if billing := openAIHTTPOverloadBilling(account, respBody); completeBody && billing != nil {
			var partial *OpenAIForwardResult
			var usageID string
			if billing.source == "upstream" {
				partial = openAIMeteredErrorPartialResult(c, resp, respBody, originalModel, &billing.metered)
				stampOpenAIModelErrorPartialResult(c, partial, body, originalModel, originalModel, actualModel, true, turnStart)
				partial.OpenAIWSMode = true
				partial.ProviderOverloaded = true
				usageID = partial.RequestID
			}
			_ = s.handleOpenAIInferenceHTTPError(ctx, account, resp, respBody, actualModel)
			const msg = "Upstream is overloaded"
			setOpsUpstreamError(c, resp.StatusCode, msg, "")
			appendOpsUpstreamError(c, OpsUpstreamErrorEvent{
				ProxyID: opsUpstreamProxyID(account), ProxyName: opsUpstreamProxyName(account),
				Platform: account.Platform, AccountID: account.ID, AccountName: account.Name,
				UpstreamStatusCode: resp.StatusCode, UpstreamRequestID: resp.Header.Get("x-request-id"),
				Kind: "http_error", Message: msg, Billing: billing.wsDiagnostic(usageID, &billing.metered), Passthrough: true,
			})
			if canceled := openAINativeWSCanceled(ctx); canceled != nil {
				return partial, canceled
			}
			responseID := firstNonEmpty(gjson.GetBytes(respBody, "response.id").String(), gjson.GetBytes(respBody, "id").String())
			clientError := buildOpenAIResponseFailedEvent(responseID, originalModel, 0, []byte(`{"error":{"code":"server_error","message":"Upstream is overloaded"}}`), msg)
			if writeErr := writeClientMessage(clientError); writeErr == nil {
				markOpenAIWSClientVisibleFailure(c, "response.failed", clientError)
			}
			return partial, fmt.Errorf("upstream http bridge overloaded: status=%d", resp.StatusCode)
		}
		if err := rustCodexIncompleteRejection(resp, completeBody); err != nil {
			return nil, err
		}
		if resp.StatusCode == http.StatusBadRequest &&
			extractUpstreamErrorCode(respBody) == openAIWSFallbackReasonInvalidEncryptedContent {
			s.markOpenAIWSInvalidEncryptedContentLineageFromPayload(
				c, body, "ingress_ws_http_bridge_invalid_encrypted_lineage_mark", account.ID, turn,
			)
		}
		retryBody, retryReason, changed, retryErr := normalizeOpenAIResponsesRejectedFieldRetryBody(resp.StatusCode, body, respBody)
		if retryErr != nil {
			return nil, fmt.Errorf("normalize websocket http bridge rejected field retry: %w", retryErr)
		}
		if changed && ctx.Err() == nil && rejectedFieldRetryState.Allow(retryBody) {
			logOpenAIWSModeInfo(
				"ingress_ws_http_bridge_rejected_field_retry account_id=%d turn=%d reason=%s",
				account.ID,
				turn,
				truncateOpenAIWSLogValue(retryReason, openAIWSLogValueMaxLen),
			)
			body = retryBody
			payloadBytes = len(body)
			continue
		}

		upstreamMsg := sanitizeUpstreamErrorMessage(strings.TrimSpace(extractUpstreamErrorMessage(respBody)))
		if upstreamMsg == "" {
			upstreamMsg = http.StatusText(resp.StatusCode)
		}
		shouldFailover := s.shouldFailoverOpenAIUpstreamResponse(account, resp.StatusCode, upstreamMsg, respBody)
		if account.Platform == PlatformGrok {
			shouldFailover = s.shouldFailoverGrokUpstreamError(resp.StatusCode, respBody)
			s.handleGrokAccountUpstreamError(withGrokTeamRateLimitModel(ctx, resolveGrokWSUpstreamModel(account, body, originalModel)), account, resp.StatusCode, resp.Header, respBody)
			if shouldFailover && (turn == 1 || resp.StatusCode == http.StatusTooManyRequests) {
				failure := newOpenAIUpstreamFailoverError(resp.StatusCode, resp.Header, respBody, upstreamMsg, false)
				if completeBody && IsOpenAIModelUnavailableFailover(failure) {
					s.cooldownOpenAIHTTPModelUnavailable(resp)
				}
				return nil, failure
			}
		} else if shouldFailover && (turn == 1 || resp.StatusCode == http.StatusTooManyRequests) {
			return nil, s.handleFailoverErrorResponsePassthrough(ctx, resp, c, account, body, respBody)
		}
		inference401 := s.recordOpenAIInferenceHTTPUnauthorized(ctx, resp, respBody)
		if account.Platform == PlatformOpenAI && isOpenAIRequestScopedModelError(resp.StatusCode, respBody) {
			if completeBody {
				s.cooldownOpenAIHTTPModelUnavailable(resp)
			}
			MarkOpenAIRequestModelRejection(c)
			setOpsUpstreamError(c, resp.StatusCode, OpenAIModelUnavailableClientMessage, "")
			var progress openAIResponseReplayGuard
			progress.Observe(respBody, "response.failed")
			eventType := "error"
			var clientError []byte
			if progress.progressed {
				eventType = "response.failed"
				clientError = buildOpenAIResponseFailedEvent("", originalModel, 0, OpenAIModelUnavailableClientErrorBody(), OpenAIModelUnavailableClientMessage)
			} else {
				clientError, _ = marshalOpenAIUpstreamJSON(gin.H{"type": eventType, "status": http.StatusBadRequest, "error": openAIModelUnavailableErrorObject()})
			}
			if writeErr := writeClientMessage(clientError); writeErr == nil {
				markOpenAIWSClientVisibleFailure(c, eventType, clientError)
			}
			partial := openAIModelUnavailablePartialResult(c, resp, respBody, originalModel)
			stampOpenAIModelErrorPartialResult(c, partial, body, originalModel, originalModel, actualModel, true, turnStart)
			if partial != nil {
				partial.OpenAIWSMode = true
			}
			return partial, NewOpenAIWSClientCloseError(coderws.StatusPolicyViolation, OpenAIModelUnavailableClientMessage, nil)
		}
		if !inference401 && account.Platform != PlatformGrok && (shouldFailover || shouldCooldownOpenAITransientUpstreamError(resp.StatusCode, respBody)) {
			s.handleOpenAIHTTPAccountUpstreamError(ctx, account, resp, respBody, actualModel)
		}
		if completeBody && upstreamMsg == OpenAIModelUnavailableClientMessage {
			s.cooldownOpenAIHTTPModelUnavailable(resp)
		}
		if completeBody {
			if evidence := openAIHTTPOverloadEvidence(account, respBody); evidence != nil {
				s.recordOpenAIStreamBillingError(c, account, true, resp.Header.Get("x-request-id"), "http_error", respBody, upstreamMsg, evidence.wsDiagnostic("", nil))
			}
		}
		clientError := buildOpenAIWSHTTPBridgeErrorEvent(resp.StatusCode, upstreamMsg)
		if writeErr := writeClientMessage(clientError); writeErr == nil {
			markOpenAIWSClientVisibleFailure(c, "error", clientError)
		}
		return nil, fmt.Errorf("upstream http bridge error: status=%d message=%s", resp.StatusCode, upstreamMsg)
	}
	defer func() { _ = resp.Body.Close() }()
	stopCancelBody := context.AfterFunc(ctx, func() { _ = resp.Body.Close() })
	defer stopCancelBody()
	if account.Platform == PlatformGrok {
		s.updateGrokUsageFromResponse(withGrokTeamRateLimitModel(ctx, resolveGrokWSUpstreamModel(account, body, originalModel)), account, resp.Header, resp.StatusCode)
	}

	responseID := ""
	boundHTTPResponseID := ""
	usage := OpenAIUsage{}
	billing := newOpenAIOverloadBilling(account)
	var replayGuard openAIResponseReplayGuard
	imageCounter := newOpenAIImageOutputCounter()
	var firstTokenMs *int
	var observedFirstOutput bool
	reqStream := openAIWSPayloadBoolFromRaw(body, "stream", true)
	eventCount := 0
	tokenEventCount := 0
	terminalEventCount := 0
	if replayCollector == nil {
		replayCollector = &openAIWSToolCallReplayCollector{}
	}
	firstEventType := ""
	lastEventType := ""
	upstreamTerminalEvent := ""
	sawDone := false
	wroteDownstream := false
	pendingClientMessages := make([][]byte, 0, 4)
	pendingClientMessageBytes := int64(0)
	capacityFailoverSuppressedLogged := false
	clientDisconnected := false
	officialOpenAIResponses := account != nil && account.Platform == PlatformOpenAI
	bareErrorPending := false
	var bareErrorPayload []byte
	var createdAtStamper responsesCreatedAtStamper
	bareErrorMessage := ""
	failureAccountSideEffectsApplied := false
	mappedModel := actualModel
	needModelReplace := false
	var mappedModelBytes []byte
	if originalModel != "" {
		needModelReplace = mappedModel != "" && mappedModel != originalModel
		if needModelReplace {
			mappedModelBytes = []byte(mappedModel)
		}
	}

	// This is an independent HTTP request per turn. Its request ID is a
	// valid fallback when a metered failure lacks a response ID. Never use a
	// shared WS handshake ID to identify a charge.
	settlementID := func() string {
		if billing.overloaded || billing.terminal != "" {
			return firstNonEmpty(responseID, resp.Header.Get("x-request-id"))
		}
		return responseID
	}
	resultWithUsage := func() *OpenAIForwardResult {
		imageCount := imageCounter.Count()
		result := &OpenAIForwardResult{
			RequestID:                     settlementID(),
			Usage:                         usage,
			Model:                         originalModel,
			UpstreamModel:                 mappedModel,
			UpstreamResponseModel:         responseModelObserver.Model(),
			UpstreamResponseModelConflict: responseModelObserver.Conflict(),
			UpstreamResponseServiceTier:   responseModelObserver.ServiceTier(),
			ServiceTier:                   resolvedOpenAIUpstreamServiceTierFromObserver(responseModelObserver, extractOpenAIServiceTierFromBody(body)),
			ReasoningEffort:               ApplyThinkingEnabledFallback(extractOpenAIReasoningEffortFromBody(body, mappedModel, originalModel), body, mappedModel),
			Stream:                        reqStream,
			OpenAIWSMode:                  true,
			UpstreamTerminalEvent:         upstreamTerminalEvent,
			ProviderOverloaded:            billing.overloaded,
			SkipFailureBilling:            billing.skipEstimate() && !openAIUsageHasTokens(&usage) && imageCount == 0,
			ResponseHeaders:               cloneHeader(resp.Header),
			Duration:                      time.Since(turnStart),
			FirstTokenMs:                  firstTokenMs,
			wsHTTPResponseOwnerID:         boundHTTPResponseID,
		}
		allItems := replayCollector.AllItems()
		// previous_response_id is removed by the HTTP bridge, so same-account
		// replay must carry assistant messages and encrypted reasoning as well
		// as tool calls. Failover keeps the unfiltered history.
		if replayInput := openAIWSHTTPBridgeReplayOutputItems(allItems); len(replayInput) > 0 {
			result.wsReplayInput = replayInput
			result.wsReplayInputExists = true
		}
		result.wsReplayInputComplete = replayCollector.Complete() && len(result.wsReplayInput) == len(allItems) &&
			initialReplayInput == parseRawJSONView(body).Get("input").Raw
		result.wsAccountFailoverReplayInput = allItems
		if imageCount > 0 {
			result.ImageCount = imageCount
			result.ImageSize = imageSizeTier
			result.ImageInputSize = imageInputSize
			result.ImageOutputSizes = imageCounter.Sizes()
			result.BillingModel = imageBillingModel
		}
		return result
	}

	// A downstream write error or exhausted staging buffer must not lose
	// metering already parsed from the current frame or an earlier one.
	hasMeteredUsage := func() bool {
		return openAIUsageHasTokens(&usage) || imageCounter.Count() > 0
	}
	partialResultWithUsage := func() *OpenAIForwardResult {
		if !hasMeteredUsage() || GetOpsCyberPolicy(c) != nil {
			return nil
		}
		partial := resultWithUsage()
		partial.RequestID = firstNonEmpty(partial.RequestID, resp.Header.Get("x-request-id"))
		if isOpenAIWSTerminalEvent(lastEventType) {
			partial.UpstreamTerminalEvent = lastEventType
		}
		return partial
	}

	maxLineSize := defaultMaxLineSize
	if s.cfg != nil && s.cfg.Gateway.MaxLineSize > 0 {
		maxLineSize = s.cfg.Gateway.MaxLineSize
	}
	if hasResponsesClientToolMapping(clientToolMapping) {
		resp.Body = newResponsesClientToolStreamBody(resp.Body, clientToolMapping, maxLineSize, s.cfg)
	}
	scanner := bufio.NewScanner(resp.Body)
	scanBuf := getSSEScannerBuf64K()
	scanner.Buffer(scanBuf[:0], maxLineSize)
	scanner.Split(newBoundedSSESplit(s.cfg, maxLineSize, nil))
	defer putSSEScannerBuf64K(scanBuf)

	pendingSSEEventType := ""
	var missingContext openAINativeWSMissingContext
	var missingTimer *time.Timer
	canReplayTurn := func() bool {
		return !missingContext.seen && !clientDisconnected && !wroteDownstream && ctx.Err() == nil && !hasMeteredUsage() && replayGuard.CanReplay(c)
	}
	finishMissingContext := func() (*OpenAIForwardResult, error) {
		if canceled := openAINativeWSCanceled(ctx); canceled != nil {
			return resultWithUsage(), canceled
		}
		recordOpenAIMissingReasoning(c, account, true, resp.Header.Get("x-request-id"), "stream_error", 0, missingContext.diagnosis)
		upstreamTerminalEvent = "response.failed"
		return resultWithUsage(), missingContext.finish(c, responseID, originalModel, wroteDownstream, clientDisconnected, writeClientMessage)
	}
	handleFailureAccountSideEffects := func(payload []byte) bool {
		if account.IsOpenAIOAuthLike() && openAIReportsFreePlan(http.StatusTooManyRequests, payload) {
			_, handled := s.handleOpenAIStreamTerminalAccountSideEffectsForResponse(c, account, payload, extractOpenAISSEErrorMessage(payload), resp, resp.Header, mappedModel)
			return handled
		}
		return s.handleOpenAIWSFailureAccountSideEffects(ctx, account, mappedModel, resp.Header, payload)
	}
	// A bare error can be superseded by a successful terminal. Audit only
	// the final rejection. Retryable attempts are recorded by the failover path.
	recordOverload := func(payload []byte) {
		if !billing.overloaded || GetOpsCyberPolicy(c) != nil {
			return
		}
		if len(bareErrorPayload) != 0 && !isOpenAIUpstreamCapacityShedEvent(payload) {
			payload = bareErrorPayload
		}
		s.recordOpenAIStreamBillingError(c, account, true, resp.Header.Get("x-request-id"), "stream_failed", payload, extractOpenAISSEErrorMessage(payload), billing.wsDiagnostic(settlementID(), &usage))
	}
	finalizeBareError := func() error {
		if !bareErrorPending {
			return nil
		}
		if !failureAccountSideEffectsApplied {
			failureAccountSideEffectsApplied = handleFailureAccountSideEffects(bareErrorPayload)
		}
		upstreamTerminalEvent = "response.failed"
		recordOverload(bareErrorPayload)
		if openAIWSModelUnavailableFrame("error", bareErrorPayload) {
			s.cooldownOpenAIHTTPModelUnavailable(resp)
		}
		if isOpenAIModelUnavailableTerminalEvent(bareErrorPayload) {
			MarkOpenAIRequestModelRejection(c)
			setOpsUpstreamError(c, resp.StatusCode, OpenAIModelUnavailableClientMessage, "")
		}
		if clientDisconnected {
			return nil
		}
		clientMessage := buildOpenAIWSHTTPBridgeFailedEvent(responseID, originalModel, createdAtStamper.Value(), bareErrorPayload, bareErrorMessage)
		if rewritten, changed := sanitizeOpenAICapacityShedErrorCodeForClient(clientMessage); changed {
			clientMessage = rewritten
		}
		messages := append(pendingClientMessages, clientMessage)
		pendingClientMessages = nil
		pendingClientMessageBytes = 0
		for _, message := range messages {
			if err := writeClientMessage(message); err != nil {
				if isOpenAIWSClientDisconnectError(err) {
					clientDisconnected = true
					return nil
				}
				return fmt.Errorf("write synthesized websocket response.failed: %w", err)
			}
			wroteDownstream = true
		}
		markOpenAIWSClientVisibleFailure(c, "response.failed", clientMessage)
		return nil
	}
	for scanner.Scan() {
		line := scanner.Text()
		if eventType, ok := extractOpenAISSEEventLine(line); ok {
			pendingSSEEventType = eventType
			continue
		}
		if strings.TrimSpace(line) == "" {
			pendingSSEEventType = ""
			continue
		}
		data, ok := extractOpenAISSEDataLine(line)
		if !ok {
			continue
		}
		trimmedData := strings.TrimSpace(data)
		if trimmedData == "" {
			continue
		}
		if trimmedData == "[DONE]" {
			sawDone = true
			continue
		}

		upstreamMessage := []byte(openAICompatPayloadWithEventType(trimmedData, pendingSSEEventType))
		if normalized, changed := normalizeCompletedImageGenerationStatus(upstreamMessage); changed {
			upstreamMessage = normalized
		}
		eventType, eventResponseID, _ := parseOpenAIWSEventEnvelope(upstreamMessage)
		responseModelObserver.ObserveOpenAI(upstreamMessage, eventType)
		if responseID == "" && eventResponseID != "" {
			responseID = eventResponseID
		}
		if eventType != "" {
			eventCount++
			if firstEventType == "" {
				firstEventType = eventType
			}
			lastEventType = eventType
		}
		if !observedFirstOutput {
			observedFirstOutput = observeOpenAIWSFirstOutput(eventType, upstreamMessage, time.Since(receivedAt))
		}
		if isOpenAIWSTokenEvent(eventType) {
			tokenEventCount++
			if firstTokenMs == nil {
				ms := int(time.Since(turnStart).Milliseconds())
				firstTokenMs = &ms
			}
		}
		if openAIWSEventShouldParseUsage(eventType) {
			billing.observe(upstreamMessage, eventType)
			if openAIWSMayContainUsage(upstreamMessage) {
				parseOpenAIWSResponseUsageFromCompletedEvent(upstreamMessage, &usage)
			}
		} else if !billing.effectiveOutput {
			billing.observeOutput(upstreamMessage, eventType)
		}
		if officialOpenAIResponses && missingContext.observe(eventType, upstreamMessage) {
			imageCounter.AddSSEData(upstreamMessage)
			replayGuard.Observe(upstreamMessage, eventType)
			if eventType == "response.failed" {
				return finishMissingContext()
			}
			if missingTimer == nil {
				// Bound the wait for an authoritative terminal even if the SSE
				// producer keeps the HTTP connection open after the error.
				stream := resp.Body
				missingTimer = time.AfterFunc(time.Until(missingContext.deadline), func() { _ = stream.Close() })
				defer missingTimer.Stop()
			}
			continue
		}
		if missingTimer != nil && missingContext.raw == nil {
			missingTimer.Stop()
			missingTimer = nil
		}
		if eventType == "error" || eventType == "response.failed" {
			// Official bare errors are held until the authoritative terminal or EOF.
			if (eventType == "response.failed" || !officialOpenAIResponses) && openAIWSModelUnavailableFrame(eventType, upstreamMessage) {
				s.cooldownOpenAIHTTPModelUnavailable(resp)
			}
			markOpenAICyberPolicyEvent(c, upstreamMessage, http.StatusOK, &usage)
		}
		replayGuard.Observe(upstreamMessage, eventType)
		imageCounter.AddSSEData(upstreamMessage)

		if needModelReplace && len(mappedModelBytes) > 0 && openAIWSEventMayContainModel(eventType) && strings.Contains(trimmedData, mappedModel) {
			upstreamMessage = replaceOpenAIWSMessageModel(upstreamMessage, mappedModel, originalModel)
		}
		if s.toolCorrector != nil && openAIWSEventMayContainToolCalls(eventType) && openAIWSMessageLikelyContainsToolCalls(upstreamMessage) {
			if corrected, changed := s.toolCorrector.CorrectToolCallsInSSEBytes(upstreamMessage); changed {
				upstreamMessage = corrected
			}
		}
		if stamped, changed := createdAtStamper.Stamp(upstreamMessage, eventType); changed {
			upstreamMessage = stamped
		}
		replayCollector.AddEvent(eventType, upstreamMessage)

		var upstreamEventErr error
		if officialOpenAIResponses && bareErrorPending && (eventType == "response.completed" || eventType == "response.done") {
			// Some upstreams emit a recoverable bare error before the authoritative
			// successful terminal. Do not replace that terminal with a synthetic
			// failure or retain side effects from the superseded error.
			bareErrorPending = false
			bareErrorPayload = nil
			bareErrorMessage = ""
		}
		suppressClientMessage := officialOpenAIResponses && bareErrorPending && eventType != "response.failed"
		if eventType == "error" || eventType == "response.failed" {
			errMessage := extractOpenAISSEErrorMessage(upstreamMessage)
			if errMessage == "" {
				errMessage = "upstream error event"
			}
			statusCode := openAIStreamFailureStatus(upstreamMessage, errMessage)
			shouldFailover := openAIStreamFailedEventShouldFailover(upstreamMessage, errMessage)
			if eventType == "error" {
				errCodeRaw, errTypeRaw, _ := parseOpenAIWSErrorEventFields(upstreamMessage)
				shouldFailover = openAIStreamErrorEventShouldFailover(upstreamMessage, errMessage)
				if account.Platform == PlatformGrok {
					statusCode = openAIWSErrorHTTPStatusFromRaw(errCodeRaw, errTypeRaw)
				}
				if reason, _ := classifyOpenAIWSErrorEventFromRaw(errCodeRaw, errTypeRaw, errMessage); reason == openAIWSFallbackReasonInvalidEncryptedContent {
					s.markOpenAIWSInvalidEncryptedContentLineageFromPayload(
						c, body, "ingress_ws_http_bridge_invalid_encrypted_lineage_mark", account.ID, turn,
					)
				}
			}
			requestScopedCapacity := isOpenAIUpstreamCapacityShedEvent(upstreamMessage)
			if account.Platform == PlatformGrok && eventType == "error" {
				// SSE error events do not carry an HTTP status. The local status
				// mapper therefore defaults unknown xAI codes (for example
				// new_sensitive) to 502; classify the body as a request-scoped
				// 403 before applying status-based failover or account state.
				if isGrokContentPolicyRejection(http.StatusForbidden, upstreamMessage) {
					shouldFailover = false
				} else {
					shouldFailover = s.shouldFailoverGrokUpstreamError(statusCode, upstreamMessage)
					s.handleGrokAccountUpstreamError(ctx, account, statusCode, resp.Header, upstreamMessage)
				}
			}
			// A disconnected client needs this attempt drained for usage, not replayed,
			// even when only non-semantic heartbeats were delivered.
			if eventType == "response.failed" && canReplayTurn() && statusCode == http.StatusBadRequest {
				retryBody, _, changed, retryErr := normalizeOpenAIResponsesRejectedFieldRetryBody(statusCode, body, upstreamMessage)
				if retryErr != nil {
					return nil, retryErr
				}
				if changed && canReplayTurn() && rejectedFieldRetryState.Allow(retryBody) {
					stopCancelBody()
					_ = resp.Body.Close()
					body = retryBody
					payloadBytes = len(body)
					goto retryHTTPBridge
				}
			}
			if (!officialOpenAIResponses || eventType != "error") && canReplayTurn() && shouldFailover && (turn == 1 || statusCode == http.StatusTooManyRequests) {
				if account.Platform == PlatformGrok {
					failure := newOpenAIUpstreamFailoverError(statusCode, resp.Header, upstreamMessage, errMessage, false)
					if IsOpenAIModelUnavailableFailover(failure) {
						s.cooldownOpenAIHTTPModelUnavailable(resp)
					}
					return nil, failure
				}
				return nil, s.newOpenAIStreamFailoverErrorWithModel(c, account, true, resp.Header.Get("x-request-id"), upstreamMessage, errMessage, mappedModel, resp)
			}
			if eventType == "response.failed" || !officialOpenAIResponses {
				recordOverload(upstreamMessage)
			}
			if account.Platform != PlatformGrok && !failureAccountSideEffectsApplied {
				if eventType == "response.failed" || (!officialOpenAIResponses && shouldFailover && !requestScopedCapacity) ||
					(account.IsOpenAIOAuthLike() && openAIReportsFreePlan(statusCode, upstreamMessage)) {
					failureAccountSideEffectsApplied = handleFailureAccountSideEffects(upstreamMessage)
				}
			}
			if wroteDownstream && requestScopedCapacity && !capacityFailoverSuppressedLogged {
				logOpenAICapacityFailoverSuppressed(ctx, account, "ws_http_bridge", resp.Header.Get("x-request-id"), eventType)
				capacityFailoverSuppressedLogged = true
			}
			if eventType == "error" && !officialOpenAIResponses {
				upstreamEventErr = errors.New(errMessage)
			} else if eventType == "error" {
				bareErrorPending = true
				bareErrorPayload = append(bareErrorPayload[:0], upstreamMessage...)
				bareErrorMessage = errMessage
				suppressClientMessage = true
			} else {
				bareErrorPending = false
			}
		}

		// 客户端写出副本改写容量降载码：Codex 对 error/response.failed 中的
		// server_is_overloaded / slow_down 判致命并终止会话，改写后走客户端内置
		// 重试。账号状态与终止事件判定（下方 handleOpenAIWSTerminalTransientFailure）
		// 仍使用未改写的 upstreamMessage。
		clientMessage := prepareOpenAIImageOutput(c, upstreamMessage)
		if normalized, changed := normalizeOpenAIParameterErrorClientEvent(clientMessage); changed {
			clientMessage = normalized
		}
		if eventType == "error" || eventType == "response.failed" {
			if rewritten, changed := sanitizeOpenAICapacityShedErrorCodeForClient(clientMessage); changed {
				clientMessage = rewritten
			}
			if stripped, ok := stripOpenAISafetyReviewDetailsForClient(clientMessage); ok {
				clientMessage = stripped
			}
		}
		if !clientDisconnected && !suppressClientMessage {
			isKeepalive := eventType == "keepalive"
			stageBeforeSemanticOutput := turn == 1 && account.Platform == PlatformOpenAI && !wroteDownstream
			commitStagedMessages := !stageBeforeSemanticOutput ||
				openAIStreamDataStartsClientOutput(string(clientMessage), eventType) ||
				isOpenAIWSTerminalEvent(eventType)
			if stageBeforeSemanticOutput && !commitStagedMessages && !isKeepalive {
				if pendingClientMessageBytes+int64(len(clientMessage)) > openAIFirstOutputStageMaxBytes {
					if missingContext.raw != nil {
						return finishMissingContext()
					}
					const limitMessage = "OpenAI WS HTTP bridge first-output staging limit exceeded"
					if codextransport.IsResponse(resp) || !canReplayTurn() {
						if canceled := openAINativeWSCanceled(ctx); canceled != nil {
							return partialResultWithUsage(), canceled
						}
						return partialResultWithUsage(), errors.New(limitMessage)
					}
					return nil, s.newOpenAIStreamFailoverError(c, account, true, resp.Header.Get("x-request-id"), nil, limitMessage, resp)
				}
				pendingClientMessages = append(pendingClientMessages, append([]byte(nil), clientMessage...))
				pendingClientMessageBytes += int64(len(clientMessage))
			} else {
				if isOpenAIWSTerminalEvent(eventType) {
					boundHTTPResponseID = s.bindOpenAIWSHTTPResponse(ctx, c, account, "", eventType, upstreamMessage)
				}
				// Keep the client connection alive without committing this attempt
				// or exposing its staged lifecycle metadata.
				var messages [][]byte
				if !isKeepalive {
					messages = pendingClientMessages
					pendingClientMessages = nil
					pendingClientMessageBytes = 0
				}
				messages = append(messages, clientMessage)
				for _, message := range messages {
					if err := writeClientMessage(message); err != nil {
						if isOpenAIWSClientDisconnectError(err) {
							clientDisconnected = true
							closeStatus, closeReason := summarizeOpenAIWSReadCloseError(err)
							logOpenAIWSModeInfo(
								"ingress_ws_http_bridge_client_disconnected_drain account_id=%d turn=%d close_status=%s close_reason=%s",
								account.ID,
								turn,
								closeStatus,
								truncateOpenAIWSLogValue(closeReason, openAIWSHeaderValueMaxLen),
							)
							break
						}
						return partialResultWithUsage(), wrapOpenAIWSIngressTurnError(
							"write_client",
							fmt.Errorf("write client websocket event: %w", err),
							wroteDownstream,
						)
					}
					if !isKeepalive {
						wroteDownstream = true
					}
				}
			}
		}
		if !clientDisconnected && !suppressClientMessage {
			markOpenAIWSClientVisibleFailure(c, eventType, upstreamMessage)
		}

		if upstreamEventErr != nil {
			return resultWithUsage(), upstreamEventErr
		}
		if isOpenAIWSTerminalEvent(eventType) && !bareErrorPending {
			if isOpenAIModelUnavailableTerminalEvent(upstreamMessage) {
				MarkOpenAIRequestModelRejection(c)
				upstreamTerminalEvent = "response.failed"
				setOpsUpstreamError(c, resp.StatusCode, OpenAIModelUnavailableClientMessage, "")
				return resultWithUsage(), NewOpenAIWSClientCloseError(coderws.StatusPolicyViolation, OpenAIModelUnavailableClientMessage, nil)
			}
			if eventType == "response.failed" {
				upstreamTerminalEvent = "response.failed"
			} else {
				upstreamTerminalEvent = s.handleOpenAIWSTerminalTransientFailure(ctx, account, mappedModel, resp.Header, upstreamMessage)
			}
			terminalEventCount++
			firstTokenMsValue := -1
			if firstTokenMs != nil {
				firstTokenMsValue = *firstTokenMs
			}
			logOpenAIWSModeInfo(
				"ingress_ws_http_bridge_turn_completed account_id=%d turn=%d response_id=%s payload_bytes=%d duration_ms=%d events=%d token_events=%d terminal_events=%d first_event=%s last_event=%s first_token_ms=%d client_disconnected=%v",
				account.ID,
				turn,
				truncateOpenAIWSLogValue(responseID, openAIWSIDValueMaxLen),
				payloadBytes,
				time.Since(turnStart).Milliseconds(),
				eventCount,
				tokenEventCount,
				terminalEventCount,
				truncateOpenAIWSLogValue(firstEventType, openAIWSLogValueMaxLen),
				truncateOpenAIWSLogValue(lastEventType, openAIWSLogValueMaxLen),
				firstTokenMsValue,
				clientDisconnected,
			)
			return resultWithUsage(), nil
		}
	}
	if missingContext.raw != nil {
		return finishMissingContext()
	}
	if bareErrorPending {
		// Wait for the paired authoritative terminal before considering replay.
		// A clean EOF still permits the existing transient failover, provided
		// every consumed frame remained free of execution and metered usage.
		bareStatus := openAIStreamFailureStatus(bareErrorPayload, bareErrorMessage)
		if !codextransport.IsResponse(resp) && scanner.Err() == nil && canReplayTurn() &&
			openAIStreamErrorEventShouldFailover(bareErrorPayload, bareErrorMessage) && (turn == 1 || bareStatus == http.StatusTooManyRequests) {
			return nil, s.newOpenAIStreamFailoverErrorWithModel(c, account, true, resp.Header.Get("x-request-id"), bareErrorPayload, bareErrorMessage, mappedModel, resp)
		}
		if finalizeErr := finalizeBareError(); finalizeErr != nil {
			return resultWithUsage(), finalizeErr
		}
		if isOpenAIModelUnavailableTerminalEvent(bareErrorPayload) {
			MarkOpenAIRequestModelRejection(c)
			return resultWithUsage(), NewOpenAIWSClientCloseError(coderws.StatusPolicyViolation, OpenAIModelUnavailableClientMessage, nil)
		}
		if scanErr := scanner.Err(); scanErr != nil {
			return resultWithUsage(), fmt.Errorf("read upstream http bridge stream after error event: %w", scanErr)
		}
		return resultWithUsage(), errors.New(bareErrorMessage)
	}
	cause := scanner.Err()
	if cause == nil {
		cause = ErrOpenAIUpstreamStreamTruncated
	}
	billing.classifyReadFailure(c, cause, clientDisconnected || ctx.Err() != nil)
	start := OpenAIAttemptEvents(c)
	defer func() {
		auditOpenAIReadFailure(c, account, start, resp.Header.Get("x-request-id"), billing.wsDiagnostic(settlementID(), &usage))
	}()
	if err := scanner.Err(); err != nil {
		streamErr := fmt.Errorf("read upstream http bridge stream: %w", err)
		if turn == 1 && !codextransport.IsResponse(resp) && canReplayTurn() {
			return nil, s.handleOpenAIUpstreamTransportError(ctx, c, account, streamErr, true)
		}
		return resultWithUsage(), streamErr
	}
	terminalErr := errors.New("upstream http bridge stream ended before terminal event")
	if sawDone {
		terminalErr = errors.New("upstream http bridge stream sent [DONE] before terminal event")
	}
	if turn == 1 && !codextransport.IsResponse(resp) && canReplayTurn() {
		return nil, s.handleOpenAIUpstreamTransportError(ctx, c, account, terminalErr, true)
	}
	return resultWithUsage(), terminalErr
}

func resolveGrokWSCacheIdentity(c *gin.Context, account *Account, seedPayload, currentPayload []byte, originalModel string) (string, error) {
	body, err := prepareOpenAIWSHTTPBridgeBody(account, seedPayload)
	if err != nil {
		return "", err
	}
	upstreamModel := resolveGrokWSUpstreamModel(account, currentPayload, originalModel)
	body, err = patchGrokResponsesBody(body, upstreamModel)
	if err != nil {
		return "", err
	}
	return resolveGrokCacheIdentity(c, body, "", upstreamModel), nil
}

func resolveGrokWSUpstreamModel(account *Account, body []byte, originalModel string) string {
	upstreamModel := strings.TrimSpace(gjson.GetBytes(body, "model").String())
	originalModel = strings.TrimSpace(originalModel)
	// Shared ingress has already applied channel and account mappings when the
	// body model differs from the client-facing model. Only resolve from the
	// original model when the body still carries that original value.
	if account != nil && originalModel != "" && (upstreamModel == "" || upstreamModel == originalModel) {
		if mappedModel := normalizeOpenAIModelForUpstream(account, account.GetMappedModel(originalModel)); mappedModel != "" {
			upstreamModel = mappedModel
		}
	}
	if upstreamModel == "" {
		upstreamModel = grokDefaultResponsesModel
	}
	return upstreamModel
}
