package service

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/pkg/apicompat"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// sanitizeGrokResponsesModelInput converts replay items from OpenAI and Chat
// shapes into the subset accepted by xAI's ModelInput decoder. Call IDs are
// assigned in a separate pass so an output can safely appear before its call.
func sanitizeGrokResponsesModelInput(body []byte) ([]byte, error) {
	input := gjson.GetBytes(body, "input")
	if !input.Exists() || input.Type == gjson.String {
		return body, nil
	}
	if input.IsObject() {
		var err error
		body, err = sjson.SetRawBytes(body, "input", []byte("["+input.Raw+"]"))
		if err != nil {
			return nil, fmt.Errorf("wrap Grok Responses model input: %w", err)
		}
		input = gjson.GetBytes(body, "input")
	}
	if !input.IsArray() {
		return body, nil
	}

	var items []any
	decoder := json.NewDecoder(strings.NewReader(input.Raw))
	decoder.UseNumber()
	if err := decoder.Decode(&items); err != nil {
		return nil, fmt.Errorf("parse Grok Responses model input: %w", err)
	}
	ids := pairGrokReplayCallIDs(parseRawJSONView(body), input.Array())
	filtered := make([]any, 0, len(items))
	pendingOutputImages := make([]grokToolOutputImage, 0)
	for index, rawItem := range items {
		item, ok := rawItem.(map[string]any)
		if !ok {
			filtered = appendGrokToolOutputImageMessage(filtered, pendingOutputImages)
			pendingOutputImages = pendingOutputImages[:0]
			if text, ok := rawItem.(string); ok && strings.TrimSpace(text) != "" {
				filtered = append(filtered, map[string]any{"type": "message", "role": "user", "content": text})
			}
			continue
		}

		itemType := strings.ToLower(strings.TrimSpace(grokStringValue(item["type"])))
		role := strings.ToLower(strings.TrimSpace(grokStringValue(item["role"])))
		if role == "tool" || role == "function" || isGrokReplayOutputType(itemType) {
			callID := ids.outputs[index]
			rawOutput := firstNonNilGrokJSONValue(item["output"], item["content"], item["results"])
			output, nestedImages := normalizeGrokToolOutput(rawOutput, callID)
			filtered = append(filtered, map[string]any{
				"type":    "function_call_output",
				"call_id": callID,
				"output":  output,
			})
			pendingOutputImages = append(pendingOutputImages, extractGrokToolOutputImages(item, callID)...)
			pendingOutputImages = append(pendingOutputImages, nestedImages...)
			continue
		}
		filtered = appendGrokToolOutputImageMessage(filtered, pendingOutputImages)
		pendingOutputImages = pendingOutputImages[:0]

		if isGrokHostedSearchCall(itemType, grokStringValue(item["call_id"])) {
			filtered = append(filtered, item)
			continue
		}
		switch itemType {
		case "agent_message":
			content, err := json.Marshal(item["content"])
			if err != nil {
				return nil, fmt.Errorf("serialize Grok agent message content: %w", err)
			}
			text := apicompat.AgentMessageText(content)
			if text == "" {
				continue
			}
			role = "user"
			item = map[string]any{"type": "message", "role": role, "content": text}
			itemType = "message"
		case "text", "input_text", "output_text":
			text := strings.TrimSpace(grokStringValue(item["text"]))
			if text == "" {
				continue
			}
			if role == "" {
				role = "user"
			}
			item = map[string]any{"type": "message", "role": role, "content": text}
			itemType = "message"
		case "custom_tool_call", "tool_search_call":
			originalType := itemType
			item["type"] = "function_call"
			itemType = "function_call"
			if strings.TrimSpace(grokStringValue(item["name"])) == "" {
				if originalType == "tool_search_call" {
					item["name"] = "tool_search"
				}
			}
		}

		if itemType == "" && role != "" {
			itemType = "message"
			item["type"] = itemType
		}
		if itemType == "message" {
			if role == "" {
				role = "user"
				item["role"] = role
			}
			content, keep := sanitizeGrokMessageContent(item["content"])
			if !keep {
				continue
			}
			item["content"] = content
			if role == "assistant" && !grokIsCompleteOutputMessage(item) {
				if text, ok := collapseGrokAssistantOutputText(content); ok {
					item["content"] = text
				}
				delete(item, "id")
				delete(item, "status")
			}
		} else if itemType == "reasoning" {
			delete(item, "status")
			if content, exists := item["content"]; exists && content == nil {
				delete(item, "content")
			}
		} else if itemType == "function_call" {
			name := strings.TrimSpace(grokStringValue(item["name"]))
			arguments := item["arguments"]
			if function, ok := item["function"].(map[string]any); ok {
				if name == "" {
					name = strings.TrimSpace(grokStringValue(function["name"]))
				}
				if arguments == nil {
					arguments = function["arguments"]
				}
			}
			if arguments == nil {
				arguments = firstNonNilGrokJSONValue(item["input"], item["query"])
				if _, custom := item["input"]; custom {
					arguments = map[string]any{"input": arguments}
				}
			}
			if name == "" {
				name = "unknown_tool"
			}
			item["call_id"] = ids.calls[index]
			item["name"] = name
			item["arguments"] = grokModelInputString(arguments, "{}")
			for _, field := range []string{"id", "status", "tool_call_id", "function", "input", "query", "execution"} {
				delete(item, field)
			}
		}
		if shouldStripOpenAIResponsesNonPairCallID(itemType) {
			delete(item, "call_id")
		}
		filtered = append(filtered, item)
	}
	filtered = appendGrokToolOutputImageMessage(filtered, pendingOutputImages)

	encoded, err := json.Marshal(filtered)
	if err != nil {
		return nil, fmt.Errorf("serialize Grok Responses model input: %w", err)
	}
	updated, err := sjson.SetRawBytes(body, "input", encoded)
	if err != nil {
		return nil, fmt.Errorf("set Grok Responses model input: %w", err)
	}
	return updated, nil
}

type grokToolOutputImage struct {
	callID string
	url    string
}

// Grok 1.0.5 returns read_file media as structured output parts rather than
// top-level images. xAI requires function_call_output.output to be a string,
// so remove those media parts before stringifying and lift them separately.
func normalizeGrokToolOutput(value any, callID string) (string, []grokToolOutputImage) {
	stripped, images, keep := stripGrokToolOutputImages(value, callID)
	if len(images) == 0 {
		return grokModelInputString(value, "(empty)"), nil
	}
	if !keep {
		return "(empty)", images
	}
	return grokStructuredToolOutputString(stripped, "(empty)"), images
}

func stripGrokToolOutputImages(value any, callID string) (any, []grokToolOutputImage, bool) {
	switch typed := value.(type) {
	case []any:
		filtered := make([]any, 0, len(typed))
		images := make([]grokToolOutputImage, 0)
		for _, item := range typed {
			stripped, nested, keep := stripGrokToolOutputImages(item, callID)
			images = append(images, nested...)
			if keep {
				filtered = append(filtered, stripped)
			}
		}
		return filtered, images, len(filtered) > 0
	case map[string]any:
		partType := strings.ToLower(strings.TrimSpace(grokStringValue(typed["type"])))
		if partType == "image" || partType == "image_url" || partType == "input_image" {
			url := grokToolOutputImageURL(typed)
			if url == "" || isEmptyBase64DataURI(url) {
				return nil, nil, false
			}
			return nil, []grokToolOutputImage{{callID: callID, url: url}}, false
		}

		filtered := make(map[string]any, len(typed))
		for key, item := range typed {
			filtered[key] = item
		}
		images := make([]grokToolOutputImage, 0)
		if rawImages, exists := filtered["images"]; exists {
			if values, ok := rawImages.([]any); ok {
				for _, rawImage := range values {
					url := grokToolOutputImageURL(rawImage)
					if url != "" && !isEmptyBase64DataURI(url) {
						images = append(images, grokToolOutputImage{callID: callID, url: url})
					}
				}
				delete(filtered, "images")
			}
		}
		for _, field := range []string{"content", "output", "results"} {
			item, exists := filtered[field]
			if !exists {
				continue
			}
			stripped, nested, keep := stripGrokToolOutputImages(item, callID)
			images = append(images, nested...)
			if keep {
				filtered[field] = stripped
			} else {
				delete(filtered, field)
			}
		}
		return filtered, images, len(filtered) > 0
	default:
		return value, nil, value != nil
	}
}

func grokStructuredToolOutputString(value any, fallback string) string {
	parts, ok := value.([]any)
	if !ok || len(parts) == 0 {
		return grokModelInputString(value, fallback)
	}

	texts := make([]string, 0, len(parts))
	for _, rawPart := range parts {
		part, ok := rawPart.(map[string]any)
		if !ok {
			return grokModelInputString(value, fallback)
		}
		partType := strings.ToLower(strings.TrimSpace(grokStringValue(part["type"])))
		if partType != "text" && partType != "input_text" && partType != "output_text" {
			return grokModelInputString(value, fallback)
		}
		if text := strings.TrimSpace(grokStringValue(part["text"])); text != "" {
			texts = append(texts, text)
		}
	}
	if len(texts) == 0 {
		return fallback
	}
	return strings.Join(texts, "\n")
}

// Grok Shell attaches local image results to function_call_output.images.
// xAI's ModelInput accepts only a string output, so keep the tool replies
// consecutive and lift their media into one following user input_image turn.
func extractGrokToolOutputImages(item map[string]any, callID string) []grokToolOutputImage {
	rawImages, ok := item["images"].([]any)
	if !ok || len(rawImages) == 0 {
		return nil
	}

	images := make([]grokToolOutputImage, 0, len(rawImages))
	for _, rawImage := range rawImages {
		url := grokToolOutputImageURL(rawImage)
		if url == "" || isEmptyBase64DataURI(url) {
			continue
		}
		images = append(images, grokToolOutputImage{callID: callID, url: url})
	}
	return images
}

func grokToolOutputImageURL(value any) string {
	switch image := value.(type) {
	case string:
		return strings.TrimSpace(image)
	case map[string]any:
		for _, field := range []string{"url", "image_url", "file_url"} {
			raw := image[field]
			switch typed := raw.(type) {
			case string:
				if url := strings.TrimSpace(typed); url != "" {
					return url
				}
			case map[string]any:
				if url := strings.TrimSpace(grokStringValue(typed["url"])); url != "" {
					return url
				}
			}
		}
	}
	return ""
}

func appendGrokToolOutputImageMessage(items []any, images []grokToolOutputImage) []any {
	if len(images) == 0 {
		return items
	}

	content := make([]any, 0, len(images)*2)
	lastCallID := ""
	for _, image := range images {
		if image.callID != lastCallID {
			content = append(content, map[string]any{
				"type": "input_text",
				"text": fmt.Sprintf("[Tool output media for call %s]", image.callID),
			})
			lastCallID = image.callID
		}
		content = append(content, map[string]any{
			"type":      "input_image",
			"image_url": image.url,
		})
	}
	return append(items, map[string]any{
		"type":    "message",
		"role":    "user",
		"content": content,
	})
}

// Hosted search actions are xAI history. Multiple actions can share a search
// ID and none of them supplies a call for a client tool result.
func isGrokHostedSearchCall(kind, callID string) bool {
	return kind == "web_search_call" || kind == "x_search_call" || apicompat.IsServerSideSearchCall(kind, callID)
}

// ValidateGrokResponsesContinuationInput checks the same explicit call IDs
// that the Grok adapter will forward. Keep the original types, names and
// order for validation, even when the adapter later lowers tools to functions.
func ValidateGrokResponsesContinuationInput(body []byte) error {
	wire := responsesContinuationInputIDs{skipItem: isGrokHostedSearchCall}
	proof := analyzeResponsesContinuationReplayProof(body, false, wire)
	contextErr := validateOpenAIContinuationInputProof(proof)
	if contextErr == nil {
		return nil
	}
	root := parseRawJSONView(body)
	input := root.Get("input")
	if !input.IsArray() {
		return contextErr
	}
	items := input.Array()
	ids := pairGrokReplayCallIDs(root, items)
	wire.callIDs = make(map[int]string)
	wire.aliasedItemIDs = make(map[int]bool)
	for index, resolved := range ids.calls {
		if items[index].Get("type").Str == "function_call" && items[index].Get("call_id").Str != resolved {
			wire.callIDs[index] = resolved
		}
	}
	for outputIndex, callIndex := range ids.matchedCalls {
		call, output := items[callIndex], items[outputIndex]
		if !grokCompletedFunctionPair(call, output) {
			continue
		}
		id := ids.calls[callIndex]
		if output.Get("call_id").Str != id {
			wire.callIDs[outputIndex] = id
		}
		if alias := output.Get("id").Str; alias != "" && alias == call.Get("id").Str {
			// Some Grok histories repeat the call's item ID on its result.
			wire.aliasedItemIDs[outputIndex] = true
		}
	}
	if len(wire.callIDs) == 0 && len(wire.aliasedItemIDs) == 0 {
		return contextErr
	}
	return validateOpenAIContinuationInputProof(analyzeResponsesContinuationReplayProof(body, false, wire))
}

type grokReplayCallIDs struct {
	calls, outputs map[int]string
	// Only unique, explicit references to a preceding call count for local
	// validation. The xAI adapter also supports positional legacy inputs.
	matchedCalls map[int]int
}

func pairGrokReplayCallIDs(root gjson.Result, items []gjson.Result) grokReplayCallIDs {
	ids := grokReplayCallIDs{calls: make(map[int]string), outputs: make(map[int]string), matchedCalls: make(map[int]int)}
	type callAlias struct {
		canonical string
		index     int
	}
	aliases := make(map[string]callAlias)
	pendingCalls := make([]string, 0)
	nextID := 0
	var reserved map[string]bool
	synthetic := func() string {
		if reserved == nil {
			reserved = make(map[string]bool)
			for _, item := range items {
				for _, field := range []string{"call_id", "tool_call_id", "id"} {
					reserved[strings.TrimSpace(item.Get(field).Str)] = true
				}
			}
		}
		for {
			nextID++
			id := fmt.Sprintf("grok_replay_call_%d", nextID)
			if !reserved[id] {
				return id
			}
		}
	}
	registerAlias := func(alias, canonical string, index int) {
		alias = strings.TrimSpace(alias)
		if alias == "" {
			return
		}
		if existing, exists := aliases[alias]; exists && existing.index != index {
			existing.index = -1
			if existing.canonical != canonical || alias != canonical {
				existing.canonical = ""
			}
			aliases[alias] = existing
			return
		}
		aliases[alias] = callAlias{canonical: canonical, index: index}
	}

	stateless := root.Get("previous_response_id").Type == gjson.Null && root.Get("conversation").Type == gjson.Null
	for index, item := range items {
		itemType := strings.ToLower(strings.TrimSpace(item.Get("type").Str))
		if itemType == "item_reference" || (itemType == "" && item.Get("role").Type != gjson.String && item.Get("id").Exists()) {
			stateless = false
		}
		if !isGrokReplayCallType(itemType) || isGrokHostedSearchCall(itemType, item.Get("call_id").Str) {
			continue
		}
		callID := firstNonEmpty(item.Get("call_id").Str, item.Get("tool_call_id").Str)
		if callID == "" {
			callID = synthetic()
		}
		ids.calls[index] = callID
		pendingCalls = append(pendingCalls, callID)
		registerAlias(callID, callID, index)
		registerAlias(item.Get("tool_call_id").Str, callID, index)
		registerAlias(item.Get("id").Str, callID, index)
	}

	consumedCalls := make(map[string]struct{})
	consumeNextCall := func() string {
		for len(pendingCalls) > 0 {
			callID := pendingCalls[0]
			pendingCalls = pendingCalls[1:]
			if _, consumed := consumedCalls[callID]; consumed {
				continue
			}
			consumedCalls[callID] = struct{}{}
			return callID
		}
		return synthetic()
	}
	type callState struct {
		index       int
		resultIndex int
		ambiguous   bool
	}
	preceding := make(map[string]callState)
	for index, item := range items {
		itemType := strings.ToLower(strings.TrimSpace(item.Get("type").Str))
		role := strings.ToLower(strings.TrimSpace(item.Get("role").Str))
		if originalID, isCall := ids.calls[index]; isCall {
			current := callState{index: index, resultIndex: -1}
			if previous, seen := preceding[originalID]; seen && stateless {
				// Grok CLI replays entire turns and xAI call IDs can be reused.
				// Only a settled function call frees its ID for the next call.
				// Overlapping calls retain the collision for validation.
				if !previous.ambiguous && previous.resultIndex >= 0 && itemType == "function_call" &&
					openAIContinuationProofCallComplete(item, itemType) &&
					grokCompletedFunctionPair(items[previous.index], items[previous.resultIndex]) {
					ids.calls[index] = synthetic()
				} else {
					current.ambiguous = true
					ids.calls[index] = ids.calls[previous.index]
				}
			}
			preceding[originalID] = current
			continue
		}
		if role != "tool" && role != "function" && !isGrokReplayOutputType(itemType) {
			continue
		}
		explicitID := firstNonEmpty(item.Get("call_id").Str, item.Get("tool_call_id").Str)
		alias := firstNonEmpty(explicitID, item.Get("id").Str)
		ref, registered := aliases[alias]
		if canonical := ref.canonical; canonical != "" {
			ids.outputs[index] = canonical
			current, found := preceding[canonical]
			owner := ref.index
			if owner < 0 && found {
				owner = current.index
			}
			if owner >= 0 {
				// A future call's item alias must never attach this result to
				// an earlier call that happens to share its canonical ID.
				ids.outputs[index] = ids.calls[owner]
			}
			if owner >= 0 && owner < index {
				ids.matchedCalls[index] = owner
				if found && owner == current.index {
					current.ambiguous = current.ambiguous || current.resultIndex >= 0
					current.resultIndex = index
					preceding[canonical] = current
				}
			}
			consumedCalls[canonical] = struct{}{}
		} else if explicitID != "" {
			// Explicit call identifiers remain authoritative even when an invalid
			// transcript reuses the same identifier for more than one call.
			ids.outputs[index] = alias
		} else if registered {
			// An item ID shared by multiple calls cannot safely identify either
			// one. Keep it out of the call_id namespace and leave the output orphaned.
			ids.outputs[index] = synthetic()
		} else {
			ids.outputs[index] = consumeNextCall()
		}
	}
	return ids
}

func grokCompletedFunctionPair(call, result gjson.Result) bool {
	return call.Get("type").Str == "function_call" && result.Get("type").Str == "function_call_output" &&
		openAIContinuationProofCallComplete(call, "function_call") && openAIContinuationProofOutput(result, "function_call_output") &&
		openAIContinuationProofMatchesToolIdentity(result, call.Get("name").Str, call.Get("namespace").Str)
}

func isGrokReplayCallType(itemType string) bool {
	switch itemType {
	case "function_call", "custom_tool_call", "tool_search_call":
		return true
	default:
		return false
	}
}

func isGrokReplayOutputType(itemType string) bool {
	switch itemType {
	case "function_call_output", "custom_tool_call_output", "tool_search_output", "tool_search_call_output":
		return true
	default:
		return false
	}
}

func firstNonNilGrokJSONValue(values ...any) any {
	for _, value := range values {
		if value != nil {
			return value
		}
	}
	return nil
}

func sanitizeGrokMessageContent(content any) (any, bool) {
	switch value := content.(type) {
	case nil:
		return nil, false
	case string:
		return value, strings.TrimSpace(value) != ""
	case []any:
		filtered := make([]any, 0, len(value))
		for _, rawPart := range value {
			part, ok := rawPart.(map[string]any)
			if !ok {
				if text, isText := rawPart.(string); !isText || strings.TrimSpace(text) != "" {
					filtered = append(filtered, rawPart)
				}
				continue
			}
			switch strings.ToLower(strings.TrimSpace(grokStringValue(part["type"]))) {
			case "text", "input_text", "output_text":
				if strings.TrimSpace(grokStringValue(part["text"])) == "" {
					continue
				}
			case "image_url", "input_image":
				if !grokContentPartHasImageURL(part) {
					continue
				}
			}
			filtered = append(filtered, part)
		}
		return filtered, len(filtered) > 0
	default:
		return content, true
	}
}

func grokContentPartHasImageURL(part map[string]any) bool {
	for _, field := range []string{"file_id", "file_data"} {
		if strings.TrimSpace(grokStringValue(part[field])) != "" {
			return true
		}
	}
	raw := firstNonNilGrokJSONValue(part["image_url"], part["file_url"])
	switch value := raw.(type) {
	case string:
		value = strings.TrimSpace(value)
		return value != "" && !isEmptyBase64DataURI(value)
	case map[string]any:
		url := strings.TrimSpace(grokStringValue(value["url"]))
		return url != "" && !isEmptyBase64DataURI(url)
	default:
		return false
	}
}

func grokStringValue(value any) string {
	text, _ := value.(string)
	return text
}

func grokModelInputString(value any, fallback string) string {
	if text, ok := value.(string); ok {
		if strings.TrimSpace(text) == "" {
			return fallback
		}
		return text
	}
	if value == nil {
		return fallback
	}
	encoded, err := json.Marshal(value)
	if err != nil || len(encoded) == 0 || string(encoded) == "null" {
		return fallback
	}
	return string(encoded)
}

func grokIsCompleteOutputMessage(item map[string]any) bool {
	return strings.TrimSpace(grokStringValue(item["id"])) != "" &&
		strings.TrimSpace(grokStringValue(item["status"])) != ""
}

func collapseGrokAssistantOutputText(content any) (string, bool) {
	parts, ok := content.([]any)
	if !ok || len(parts) == 0 {
		return "", false
	}
	var text strings.Builder
	for _, rawPart := range parts {
		part, ok := rawPart.(map[string]any)
		if !ok || strings.ToLower(strings.TrimSpace(grokStringValue(part["type"]))) != "output_text" {
			return "", false
		}
		value, ok := part["text"].(string)
		if !ok {
			return "", false
		}
		_, _ = text.WriteString(value)
	}
	if strings.TrimSpace(text.String()) == "" {
		return "", false
	}
	return text.String(), true
}
