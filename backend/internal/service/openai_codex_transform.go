package service

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

var codexModelMap = map[string]string{
	openai.GPT63AstraModel: openai.GPT63AstraModel,
	"gpt-6.2-astra":        "gpt-6.2-astra",
	"gpt-6.2-sol":          "gpt-6.2-sol",
	"gpt-6.1-terra":        "gpt-6.1-terra",
	"gpt-6.1-sol":          "gpt-6.1-sol",
	"gpt-6-sol":            "gpt-6-sol",
	"gpt-6-luna":           "gpt-6-luna",
	"gpt-6-astra":          "gpt-6-astra",
	"gpt-5.6-sol":          "gpt-5.6-sol",
	"gpt-5.6-terra":        "gpt-5.6-terra",
	"gpt-5.6-luna":         "gpt-5.6-luna",
	"gpt-5.5":              "gpt-5.5",
	"gpt-5.5-pro":          "gpt-5.5-pro",
	"codex-auto-review":    "codex-auto-review",
	"gpt-5.4":              "gpt-5.4",
	"gpt-5.4-mini":         "gpt-5.4-mini",
	"gpt-5.4-none":         "gpt-5.4",
	"gpt-5.4-low":          "gpt-5.4",
	"gpt-5.4-medium":       "gpt-5.4",
	"gpt-5.4-high":         "gpt-5.4",
	"gpt-5.4-xhigh":        "gpt-5.4",
	"gpt-5.4-chat-latest":  "gpt-5.4",
	"gpt-5.3":              "gpt-5.3-codex",
	"gpt-5.3-none":         "gpt-5.3-codex",
	"gpt-5.3-low":          "gpt-5.3-codex",
	"gpt-5.3-medium":       "gpt-5.3-codex",
	"gpt-5.3-high":         "gpt-5.3-codex",
	"gpt-5.3-xhigh":        "gpt-5.3-codex",
	"gpt-5.3-codex":        "gpt-5.3-codex",
	"gpt-5.3-codex-low":    "gpt-5.3-codex",
	"gpt-5.3-codex-medium": "gpt-5.3-codex",
	"gpt-5.3-codex-high":   "gpt-5.3-codex",
	"gpt-5.3-codex-xhigh":  "gpt-5.3-codex",
	"gpt-5.2":              "gpt-5.2",
	"gpt-5.2-none":         "gpt-5.2",
	"gpt-5.2-low":          "gpt-5.2",
	"gpt-5.2-medium":       "gpt-5.2",
	"gpt-5.2-high":         "gpt-5.2",
	"gpt-5.2-xhigh":        "gpt-5.2",
	"gpt-5":                "gpt-5.4",
	"gpt-5-mini":           "gpt-5.4",
	"gpt-5-nano":           "gpt-5.4",
	"gpt-5.1":              "gpt-5.4",
	"gpt-5.1-codex":        "gpt-5.3-codex",
	"gpt-5.1-codex-max":    "gpt-5.3-codex",
	"gpt-5.1-codex-mini":   "gpt-5.3-codex",
	"gpt-5.2-codex":        "gpt-5.2",
	"codex-mini-latest":    "gpt-5.3-codex",
	"gpt-5-codex":          "gpt-5.3-codex",
}

var codexVersionModelPrefixes = []struct {
	prefix string
	target string
}{
	{prefix: "gpt-6.2-astra", target: "gpt-6.2-astra"},
	{prefix: "gpt-6.2-sol", target: "gpt-6.2-sol"},
	{prefix: "gpt-6-astra", target: "gpt-6-astra"},
	{prefix: "gpt-6.1-terra", target: "gpt-6.1-terra"},
	{prefix: "gpt-6.1-sol", target: "gpt-6.1-sol"},
	{prefix: "gpt-6-sol", target: "gpt-6-sol"},
	{prefix: "gpt-6-luna", target: "gpt-6-luna"},
	{prefix: "gpt-5.6-sol", target: "gpt-5.6-sol"},
	{prefix: "gpt-5.6-terra", target: "gpt-5.6-terra"},
	{prefix: "gpt-5.6-luna", target: "gpt-5.6-luna"},
	// Established Codex aliases also accept the same explicit effort/date
	// suffixes as their target families. Unknown suffixes remain untouched.
	{prefix: "gpt-5.5-codex", target: "gpt-5.5"},
	{prefix: "gpt-5.4-codex", target: "gpt-5.4"},
	{prefix: "gpt-5.3-codex", target: "gpt-5.3-codex"},
	{prefix: "gpt-5.2-codex", target: "gpt-5.2"},
	{prefix: "gpt-5.1-codex-max", target: "gpt-5.3-codex"},
	{prefix: "gpt-5.1-codex-mini", target: "gpt-5.3-codex"},
	{prefix: "gpt-5.1-codex", target: "gpt-5.3-codex"},
	{prefix: "gpt-5-codex", target: "gpt-5.3-codex"},
	{prefix: "codex-mini-latest", target: "gpt-5.3-codex"},
	{prefix: "gpt-5.4-mini", target: "gpt-5.4-mini"},
	{prefix: "gpt-5.4-nano", target: "gpt-5.4-nano"},
	{prefix: "gpt-5.5-pro", target: "gpt-5.5-pro"},
	{prefix: "gpt-5.5", target: "gpt-5.5"},
	{prefix: "gpt-5.4", target: "gpt-5.4"},
	{prefix: "gpt-5.2", target: "gpt-5.2"},
}

type codexTransformResult struct {
	Modified        bool
	NormalizedModel string
	PromptCacheKey  string
	ToolNameReverse map[string]string
	Error           error
	// Records an actual history compatibility insertion, not a tool inferred
	// from the final body. Used only by bounded validation diagnostics.
	WebSearchHistoryInjected bool
}

type codexOAuthTransformOptions struct {
	IsCodexCLI              bool
	IsCompact               bool
	SkipDefaultInstructions bool
	PreserveToolCallIDs     bool
	ExecNotificationIDs     map[string]bool
	// Enabled by the actual Codex OAuth destination, not by generic legacy
	// helper callers or SetupToken paths sharing parts of this transform.
	NativeItemIDs           bool
	PreserveSourceToolUUIDs bool
	// Typed native history already owns its item/call identity. Legacy input
	// filtering is only for compatibility requests.
	PreserveNativeInput                 bool
	OmitPromotedSystemMessagesFromInput bool
	// ResponsesLite selects where an injected hosted tool is declared.
	ResponsesLite bool
	// WireProfile applies version-specific 0.164 behavior. Nil means the
	// stable 0.163 shape (zero-value behavior for tests and non-OAuth paths).
	WireProfile *codexWireProfile
}

const (
	codexCallIDMaxLength = 64
	codexCallIDPrefix    = "fc_"
)

func normalizeCodexCallID(id string) string {
	return normalizeCodexCallIDForItemType("function_call", id)
}

func normalizeCodexCallIDForItemType(itemType, id string) string {
	prefix := openAIResponsesToolCallIDPrefix(itemType) + "_"
	candidate := id
	switch {
	case id == "":
		return ""
	case strings.HasPrefix(id, strings.TrimSuffix(prefix, "_")):
	case strings.HasPrefix(id, "call_"):
		candidate = prefix + strings.TrimPrefix(id, "call_")
	default:
		candidate = prefix + trimOpenAIResponsesKnownCallIDPrefix(id)
	}
	if len(candidate) <= codexCallIDMaxLength {
		return candidate
	}
	return compactCodexCallIDForItemType(itemType, candidate)
}

func compactCodexCallIDForItemType(itemType, id string) string {
	prefix := openAIResponsesToolCallIDPrefix(itemType) + "_"
	digest := sha256.Sum256([]byte("sub2api:codex-call-id:v1:" + id))
	encoded := hex.EncodeToString(digest[:])
	return prefix + encoded[:codexCallIDMaxLength-len(prefix)]
}

func trimOpenAIResponsesKnownCallIDPrefix(id string) string {
	for _, prefix := range []string{"fc_", "ctc_", "tsc_"} {
		if strings.HasPrefix(id, prefix) {
			return strings.TrimPrefix(id, prefix)
		}
	}
	return id
}

const codexImageGenerationFunctionToolName = "image_gen.imagegen"

// Agent-facing capability notes. Tags must stay free of proxy/product branding:
// the text is forwarded verbatim inside `instructions` and is visible upstream.
const (
	codexImageGenerationBridgeMarker = "<image-tool-availability>"
	codexImageGenerationBridgeText   = codexImageGenerationBridgeMarker + "\nWhen the user asks for raster image generation or editing, use the OpenAI Responses native `image_generation` tool attached to this request. The local Codex client may not expose an `image_gen` namespace, but that does not mean image generation is unavailable. Do not ask the user to switch to CLI fallback solely because `image_gen` is absent.\n</image-tool-availability>"
)

var openAIChatGPTInternalUnsupportedFields = []string{
	"chat_template_kwargs",
	"user",
	"metadata",
	"prompt_cache_retention",
	"safety_identifier",
	"stream_options",
	"truncation",
	"stop_sequences",
}

var openAICodexOAuthUnsupportedFields = append([]string{
	"max_output_tokens",
	"max_completion_tokens",
	"temperature",
	"top_p",
	"frequency_penalty",
	"presence_penalty",
}, openAIChatGPTInternalUnsupportedFields...)

func applyCodexOAuthTransform(reqBody map[string]any, isCodexCLI bool, isCompact bool) codexTransformResult {
	return applyCodexOAuthTransformWithOptions(reqBody, codexOAuthTransformOptions{
		IsCodexCLI: isCodexCLI,
		IsCompact:  isCompact,
	})
}

func applyCodexOAuthTransformWithOptions(reqBody map[string]any, opts codexOAuthTransformOptions) codexTransformResult {
	result := codexTransformResult{}
	if opts.WireProfile != nil && *opts.WireProfile == codexWireRelease1773 && !opts.IsCompact && omitCodex1773RedundantUpdates(reqBody) {
		result.Modified = true
	}
	keepContentMetadata := opts.ResponsesLite || (opts.WireProfile != nil && !opts.WireProfile.ClearContentItemMetadata)
	if normalizeOpenAIOAuthResponsesCompatibilityFieldsWithMetadata(reqBody, opts.WireProfile != nil && !opts.IsCompact, keepContentMetadata) {
		result.Modified = true
	}
	// 工具续链需求会影响存储策略与 input 过滤逻辑。
	needsToolContinuation := NeedsToolContinuation(reqBody)

	model := ""
	if v, ok := reqBody["model"].(string); ok {
		model = v
	}
	normalizedModel := strings.TrimSpace(model)
	if normalizedModel != "" {
		if model != normalizedModel {
			reqBody["model"] = normalizedModel
			result.Modified = true
		}
		result.NormalizedModel = normalizedModel
	}

	if opts.IsCompact {
		if _, ok := reqBody["store"]; ok {
			delete(reqBody, "store")
			result.Modified = true
		}
		if _, ok := reqBody["stream"]; ok {
			delete(reqBody, "stream")
			result.Modified = true
		}
	} else {
		// OAuth 走 ChatGPT internal API 时，store 必须为 false；显式 true 也会强制覆盖。
		// 避免上游返回 "Store must be set to false"。
		if v, ok := reqBody["store"].(bool); !ok || v {
			reqBody["store"] = false
			result.Modified = true
		}
		if v, ok := reqBody["stream"].(bool); !ok || !v {
			reqBody["stream"] = true
			result.Modified = true
		}
	}

	// Strip parameters unsupported by ChatGPT internal Codex endpoint.
	for _, key := range openAICodexOAuthUnsupportedFields {
		if _, ok := reqBody[key]; ok {
			delete(reqBody, key)
			result.Modified = true
		}
	}
	if options, exists := reqBody["prompt_cache_options"]; exists && (opts.IsCompact || !validCodexPromptCacheOptions(options)) {
		delete(reqBody, "prompt_cache_options")
		result.Modified = true
	}
	// Nested prompt_cache_breakpoint is a Platform Responses field. Codex
	// rejects it with "prompt_cache_breakpoint is not supported on this model".
	if deleteOpenAIPromptCacheBreakpoints(reqBody) {
		result.Modified = true
	}

	// 请求带 reasoning 时补齐 include:["reasoning.encrypted_content"]，与真实 Codex 对齐
	// （compact 端点形态不同，单独处理，此处跳过）。
	if !opts.IsCompact && ensureCodexReasoningInclude(reqBody) {
		result.Modified = true
	}

	// 兼容遗留的 functions 和 function_call，转换为 tools 和 tool_choice
	if functionsRaw, ok := reqBody["functions"]; ok {
		if functions, k := functionsRaw.([]any); k {
			tools := make([]any, 0, len(functions))
			for _, f := range functions {
				tools = append(tools, map[string]any{
					"type":     "function",
					"function": f,
				})
			}
			reqBody["tools"] = tools
		}
		delete(reqBody, "functions")
		result.Modified = true
	}

	if fcRaw, ok := reqBody["function_call"]; ok {
		if fcStr, ok := fcRaw.(string); ok {
			// e.g. "auto", "none"
			reqBody["tool_choice"] = fcStr
		} else if fcObj, ok := fcRaw.(map[string]any); ok {
			// e.g. {"name": "my_func"}
			if name, ok := fcObj["name"].(string); ok && strings.TrimSpace(name) != "" {
				reqBody["tool_choice"] = map[string]any{
					"type": "function",
					"name": name,
				}
			}
		}
		delete(reqBody, "function_call")
		result.Modified = true
	}

	if normalizeCodexTools(reqBody) {
		result.Modified = true
	}
	// Collect aliases only after prompt/functions/function_call compatibility
	// has produced the final Responses protocol nodes. Otherwise references
	// introduced by those migrations can retain the reserved name.
	toolNameReverse, toolNamesChanged, err := aliasOpenAIOAuthReservedToolNames(reqBody)
	if err != nil {
		result.Error = err
		return result
	}
	result.ToolNameReverse = toolNameReverse
	if toolNamesChanged {
		result.Modified = true
	}
	if normalizeCodexToolChoice(reqBody) {
		result.Modified = true
	}
	if v, ok := reqBody["prompt_cache_key"].(string); ok {
		result.PromptCacheKey = strings.TrimSpace(v)
	}

	// Codex accepts developer messages. Keep new GPT instructions at their
	// original turn before promoting the leading system text. JSON object mode
	// also retains that leading text in input for upstream validation.
	if keepCodexLateSystemMessagesInPlace(reqBody, normalizedModel) {
		result.Modified = true
	}
	if extractSystemMessagesFromInput(reqBody, opts.OmitPromotedSystemMessagesFromInput) {
		result.Modified = true
	}

	// instructions 处理逻辑：根据是否是 Codex CLI 分别调用不同方法
	if !opts.SkipDefaultInstructions && applyInstructions(reqBody, opts.IsCodexCLI) {
		result.Modified = true
	}

	// 续链场景保留 item_reference 与 id，避免 call_id 上下文丢失。
	if input, ok := reqBody["input"].([]any); ok && !opts.PreserveNativeInput {
		if normalizedInput, modified := normalizeCodexToolRoleMessages(input); modified {
			input = normalizedInput
			result.Modified = true
		}
		if normalizedInput, modified := normalizeCodexMessageContentText(input); modified {
			input = normalizedInput
			result.Modified = true
		}
		input = filterCodexInputWithOptions(input, codexInputFilterOptions{
			PreserveReferences:      needsToolContinuation,
			PreserveCallIDs:         opts.PreserveToolCallIDs,
			ExecNotificationIDs:     opts.ExecNotificationIDs,
			NativeItemIDs:           opts.NativeItemIDs,
			PreserveSourceToolUUIDs: opts.PreserveSourceToolUUIDs,
		})
		if reordered, moved := ensureCodexBaseInstructionsFirst(input); moved {
			input = reordered
		}
		reqBody["input"] = input
		result.Modified = true
	} else if ok && opts.NativeItemIDs {
		// Native history bypasses the compatibility filter. Compact an inline
		// declaration and its references without filtering unrelated items.
		if normalized := normalizeCodexNativeAdditionalToolsIDs(input, opts.PreserveSourceToolUUIDs); normalized != nil {
			reqBody["input"] = normalized
			result.Modified = true
		}
	} else if inputStr, ok := reqBody["input"].(string); ok {
		// ChatGPT codex endpoint requires input to be a list, not a string.
		// Convert string input to the expected message array format.
		trimmed := strings.TrimSpace(inputStr)
		if trimmed != "" {
			reqBody["input"] = []any{
				map[string]any{
					"type":    "message",
					"role":    "user",
					"content": inputStr,
				},
			}
		} else {
			reqBody["input"] = []any{}
		}
		result.Modified = true
	}

	// Runs after input filtering so it sees the final replayed history. The
	// compact endpoint has its own wire shape and is left untouched.
	if !opts.IsCompact && ensureOpenAIOAuthWebSearchToolForHistory(reqBody, opts.ResponsesLite) {
		result.Modified = true
		result.WebSearchHistoryInjected = true
	}

	if opts.WireProfile != nil && applyCodexWireProfileInputRules(reqBody, *opts.WireProfile, opts.ResponsesLite) {
		result.Modified = true
	}

	if !opts.IsCompact && ensureCodexResponsesDefaults(reqBody) {
		result.Modified = true
	}
	return result
}

// Codex 0.177.3 core/src/client.rs filters configuration_update in the
// outbound copy if a model cannot use it. Gateway inputs may carry other
// policy data or a different effort. Only remove updates fully represented
// by the top-level parameter; never guess an override or mutate saved items.
func omitCodex1773RedundantUpdates(body map[string]any) bool {
	if _, prev := body["previous_response_id"]; prev || body["generate"] == false || body["type"] == "response.create" {
		return false
	}
	reasoning, _ := body["reasoning"].(map[string]any)
	effort, _ := reasoning["effort"].(string)
	if _, known := reasoningEffortRank(effort); !known || effort == "" {
		return false
	}
	input, _ := body["input"].([]any)
	if len(input) < 2 {
		return false
	}
	model, _ := body["model"].(string)
	desc, known := openai.CodexCatalogModelForSlug(model)
	if !known || desc.SupportsReasoningEffortUpdates {
		return false
	}
	var next []any
	for i, raw := range input {
		var isUpdate bool
		switch item := raw.(type) {
		case map[string]any:
			isUpdate = item["type"] == responsesConfigurationUpdate
		case json.RawMessage:
			isUpdate = gjson.GetBytes(item, "type").Str == responsesConfigurationUpdate
		}
		if !isUpdate {
			if next != nil {
				next = append(next, raw)
			}
			continue
		}
		if next == nil {
			next = append(make([]any, 0, len(input)), input[:i]...)
		}
		update, ok := decodeCodexSynthItem(raw)
		if !ok || len(update) != 2 {
			return false
		}
		override, _ := update["reasoning"].(map[string]any)
		if len(override) != 1 || override["effort"] != effort {
			return false
		}
	}
	if len(next) == 0 {
		return false
	}
	body["input"] = next
	return true
}

// applyCodexWireProfileInputRules applies version-scoped input transformations
// from the 0.164 profiles: clear content_item_metadata for non-lite models,
// dedupe adjacent configuration_update items (keeping the latest), and honor
// the prompt_cache_key policy.
func applyCodexWireProfileInputRules(reqBody map[string]any, profile codexWireProfile, responsesLite bool) bool {
	if reqBody == nil {
		return false
	}
	modified := false
	if profile.PromptCacheKeyPolicy == codexPromptCacheKeyOmit {
		if _, ok := reqBody["prompt_cache_key"]; ok {
			delete(reqBody, "prompt_cache_key")
			modified = true
		}
	}
	if !profile.ClearContentItemMetadata && !profile.DedupeConfigurationUpdates {
		return modified
	}
	input, ok := reqBody["input"].([]any)
	if !ok || len(input) == 0 {
		return modified
	}
	next := make([]any, 0, len(input))
	previousConfigurationUpdate := -1
	for _, raw := range input {
		item, isMap := raw.(map[string]any)
		itemType := ""
		if isMap {
			itemType, _ = item["type"].(string)
		} else if rawMessage, ok := raw.(json.RawMessage); ok {
			itemType = gjson.GetBytes(rawMessage, "type").String()
		}
		if profile.DedupeConfigurationUpdates && itemType == "configuration_update" {
			if previousConfigurationUpdate >= 0 {
				// Keep the latest adjacent update only.
				next = append(next[:previousConfigurationUpdate], next[previousConfigurationUpdate+1:]...)
				modified = true
			}
			previousConfigurationUpdate = len(next)
			next = append(next, raw)
			continue
		}
		previousConfigurationUpdate = -1
		if profile.ClearContentItemMetadata && !responsesLite {
			switch v := raw.(type) {
			case map[string]any:
				if meta, ok := v["internal_chat_message_metadata_passthrough"].(map[string]any); ok {
					if _, exists := meta["content_item_metadata"]; exists {
						delete(meta, "content_item_metadata")
						modified = true
					}
					if len(meta) == 0 {
						delete(v, "internal_chat_message_metadata_passthrough")
						modified = true
					}
				}
			case json.RawMessage:
				path := "internal_chat_message_metadata_passthrough.content_item_metadata"
				meta := gjson.GetBytes(v, "internal_chat_message_metadata_passthrough")
				fields := meta.Map()
				if meta.IsObject() && (len(fields) == 0 || (len(fields) == 1 && meta.Get("content_item_metadata").Exists())) {
					path = "internal_chat_message_metadata_passthrough"
				}
				if updated, err := sjson.DeleteBytes(v, path); err == nil && !bytes.Equal(updated, v) {
					next = append(next, json.RawMessage(updated))
					modified = true
					continue
				}
			}
		}
		next = append(next, raw)
	}
	if modified {
		reqBody["input"] = next
	}
	return modified
}

func normalizeCodexToolChoice(reqBody map[string]any) bool {
	choice, ok := reqBody["tool_choice"]
	if !ok || choice == nil {
		return false
	}
	choiceMap, ok := choice.(map[string]any)
	if !ok {
		return false
	}
	choiceType := strings.TrimSpace(firstNonEmptyString(choiceMap["type"]))
	if choiceType == "" {
		return false
	}
	if choiceType == "allowed_tools" {
		// This is a selection policy, not a declared tool type. Preserve it for
		// upstream validation (including references to input.additional_tools);
		// falling back to auto would silently discard the caller's restriction.
		return false
	}
	modified := false
	if choiceType == "function" {
		name := strings.TrimSpace(firstNonEmptyString(choiceMap["name"]))
		if name == "" {
			if function, ok := choiceMap["function"].(map[string]any); ok {
				name = strings.TrimSpace(firstNonEmptyString(function["name"]))
			}
		}
		if name == "" {
			reqBody["tool_choice"] = "auto"
			return true
		}
		if strings.TrimSpace(firstNonEmptyString(choiceMap["name"])) != name {
			choiceMap["name"] = name
			modified = true
		}
		if _, ok := choiceMap["function"]; ok {
			delete(choiceMap, "function")
			modified = true
		}
		if !codexRequestContainsFunctionName(reqBody, name) {
			reqBody["tool_choice"] = "auto"
			return true
		}
		return modified
	}
	if codexToolsContainType(reqBody["tools"], choiceType) || codexInputToolsContainType(reqBody["input"], choiceType) {
		return modified
	}
	reqBody["tool_choice"] = "auto"
	return true
}

func isOpenAIResponsesToolDeclarationItem(itemType string) bool {
	return itemType == openAIAdditionalToolsItemType || itemType == "tool_search_output"
}

func codexInputToolsContainType(rawInput any, toolType string) bool {
	input, ok := rawInput.([]any)
	if !ok || strings.TrimSpace(toolType) == "" {
		return false
	}
	for _, rawItem := range input {
		item, ok := rawItem.(map[string]any)
		if !ok || !isOpenAIResponsesToolDeclarationItem(firstNonEmptyString(item["type"])) {
			continue
		}
		if codexToolsContainType(item["tools"], toolType) {
			return true
		}
	}
	return false
}

func codexToolsContainType(rawTools any, toolType string) bool {
	tools, ok := rawTools.([]any)
	if !ok || strings.TrimSpace(toolType) == "" {
		return false
	}
	for _, rawTool := range tools {
		tool, ok := rawTool.(map[string]any)
		if !ok {
			continue
		}
		if strings.TrimSpace(firstNonEmptyString(tool["type"])) == toolType {
			return true
		}
	}
	return false
}

func codexRequestContainsFunctionName(reqBody map[string]any, name string) bool {
	if reqBody == nil {
		return false
	}
	if codexToolsContainFunctionName(reqBody["tools"], name) {
		return true
	}
	return codexInputToolsContainFunctionName(reqBody["input"], name)
}

func codexInputToolsContainFunctionName(rawInput any, name string) bool {
	input, ok := rawInput.([]any)
	if !ok || strings.TrimSpace(name) == "" {
		return false
	}
	for _, rawItem := range input {
		item, ok := rawItem.(map[string]any)
		if !ok || !isOpenAIResponsesToolDeclarationItem(firstNonEmptyString(item["type"])) {
			continue
		}
		if codexToolsContainFunctionName(item["tools"], name) {
			return true
		}
	}
	return false
}

func codexToolsContainFunctionName(rawTools any, name string) bool {
	return codexToolsContainFunctionNameInNamespace(rawTools, name, "")
}

func codexToolsContainFunctionNameInNamespace(rawTools any, name, namespace string) bool {
	tools, ok := rawTools.([]any)
	if !ok || strings.TrimSpace(name) == "" {
		return false
	}
	normalizedName := strings.TrimSpace(name)
	namespace = strings.TrimSpace(namespace)
	for _, rawTool := range tools {
		tool, ok := rawTool.(map[string]any)
		if !ok {
			continue
		}
		toolType := strings.TrimSpace(firstNonEmptyString(tool["type"]))
		switch toolType {
		case "function":
			toolName := codexFunctionToolName(tool)
			if toolName == normalizedName {
				return true
			}
			if namespace != "" && flattenCodexNamespaceFunctionName(namespace, toolName) == normalizedName {
				return true
			}
		case "namespace":
			childNamespace := strings.TrimSpace(firstNonEmptyString(tool["name"]))
			if namespace != "" && childNamespace != "" {
				childNamespace = flattenCodexNamespaceFunctionName(namespace, childNamespace)
			} else if childNamespace == "" {
				childNamespace = namespace
			}
			if codexToolsContainFunctionNameInNamespace(codexNamespaceChildTools(tool), name, childNamespace) {
				return true
			}
		}
	}
	return false
}

func codexFunctionToolName(tool map[string]any) string {
	if tool == nil {
		return ""
	}
	name := strings.TrimSpace(firstNonEmptyString(tool["name"]))
	if name != "" {
		return name
	}
	function, ok := tool["function"].(map[string]any)
	if !ok {
		return ""
	}
	return strings.TrimSpace(firstNonEmptyString(function["name"]))
}

func codexNamespaceChildTools(tool map[string]any) any {
	if tool == nil {
		return nil
	}
	if children, ok := tool["tools"]; ok && children != nil {
		return children
	}
	return tool["children"]
}

func flattenCodexNamespaceFunctionName(namespace, name string) string {
	namespace = strings.TrimSpace(namespace)
	name = strings.TrimSpace(name)
	if namespace == "" {
		return name
	}
	if name == "" {
		return namespace
	}
	return namespace + "__" + name
}

func normalizeCodexToolRoleMessages(input []any) ([]any, bool) {
	if len(input) == 0 {
		return input, false
	}

	modified := false
	normalized := make([]any, 0, len(input))
	for _, item := range input {
		m, ok := item.(map[string]any)
		if !ok {
			normalized = append(normalized, item)
			continue
		}
		role, _ := m["role"].(string)
		if strings.TrimSpace(role) != "tool" {
			normalized = append(normalized, item)
			continue
		}

		callID := firstNonEmptyString(m["call_id"], m["tool_call_id"], m["id"])
		callID = strings.TrimSpace(callID)
		if callID == "" {
			// Responses does not accept role:"tool". If no call id is available,
			// preserve the text as a user message instead of sending invalid input.
			fallback := make(map[string]any, len(m))
			for key, value := range m {
				fallback[key] = value
			}
			fallback["role"] = "user"
			delete(fallback, "tool_call_id")
			normalized = append(normalized, fallback)
			modified = true
			continue
		}

		output := extractTextFromContent(m["content"])
		if output == "" {
			if value, ok := m["output"].(string); ok {
				output = value
			}
		}
		if output == "" && m["content"] != nil {
			if b, err := json.Marshal(m["content"]); err == nil {
				output = string(b)
			}
		}

		normalized = append(normalized, map[string]any{
			"type":    "function_call_output",
			"call_id": callID,
			"output":  output,
		})
		modified = true
	}
	if !modified {
		return input, false
	}
	return normalized, true
}

func normalizeCodexMessageContentText(input []any) ([]any, bool) {
	if len(input) == 0 {
		return input, false
	}

	modified := false
	normalized := make([]any, 0, len(input))
	for _, item := range input {
		m, ok := item.(map[string]any)
		if !ok || strings.TrimSpace(firstNonEmptyString(m["type"])) != "message" {
			normalized = append(normalized, item)
			continue
		}
		parts, ok := m["content"].([]any)
		if !ok {
			normalized = append(normalized, item)
			continue
		}

		var newItem map[string]any
		var newParts []any
		ensureItemCopy := func() {
			if newItem != nil {
				return
			}
			newItem = make(map[string]any, len(m))
			for key, value := range m {
				newItem[key] = value
			}
			newParts = make([]any, len(parts))
			copy(newParts, parts)
		}

		for i, rawPart := range parts {
			part, ok := rawPart.(map[string]any)
			if !ok {
				continue
			}
			text, hasText := part["text"]
			if !hasText {
				continue
			}
			if _, ok := text.(string); ok {
				continue
			}

			ensureItemCopy()
			newPart := make(map[string]any, len(part))
			for key, value := range part {
				newPart[key] = value
			}
			newPart["text"] = stringifyCodexContentText(text)
			newParts[i] = newPart
			modified = true
		}

		if newItem != nil {
			newItem["content"] = newParts
			normalized = append(normalized, newItem)
			continue
		}
		normalized = append(normalized, item)
	}
	if !modified {
		return input, false
	}
	return normalized, true
}

func stringifyCodexContentText(value any) string {
	switch v := value.(type) {
	case string:
		return v
	case nil:
		return ""
	default:
		if b, err := json.Marshal(v); err == nil {
			return string(b)
		}
		return fmt.Sprint(v)
	}
}

func normalizeCodexModel(model string) string {
	model = strings.TrimSpace(model)
	if model == "" {
		return "gpt-5.4"
	}
	if mapped, ok := normalizeKnownCodexModel(model); ok {
		return mapped
	}
	return model
}

func normalizeKnownCodexModel(model string) (string, bool) {
	model = strings.TrimSpace(model)
	if model == "" {
		return "", false
	}
	if isOpenAIImageGenerationModel(model) {
		return model, true
	}

	modelID := lastOpenAIModelSegment(model)

	if normalized := canonicalizeOpenAIModelAliasSpelling(modelID); normalized != "" {
		modelID = normalized
	}
	if mapped := normalizeKnownOpenAICodexModel(modelID); mapped != "" {
		return mapped, true
	}
	key := codexModelLookupKey(modelID)
	if key == "" {
		return "", false
	}
	if mapped := getNormalizedCodexModel(key); mapped != "" {
		return mapped, true
	}
	for _, item := range codexVersionModelPrefixes {
		if key == item.prefix {
			return item.target, true
		}
		suffix, ok := strings.CutPrefix(key, item.prefix+"-")
		if ok && isKnownCodexModelSuffix(suffix) {
			return item.target, true
		}
	}
	return "", false
}

func codexModelLookupKey(modelID string) string {
	modelID = strings.TrimSpace(modelID)
	if modelID == "" {
		return ""
	}
	if strings.Contains(modelID, "/") {
		parts := strings.Split(modelID, "/")
		modelID = parts[len(parts)-1]
	}
	return strings.ToLower(strings.Join(strings.Fields(modelID), "-"))
}

func isKnownCodexModelSuffix(suffix string) bool {
	switch suffix {
	case "none", "minimal", "low", "medium", "high", "xhigh":
		return true
	}
	return isCodexDateSuffix(suffix)
}

func isCodexDateSuffix(suffix string) bool {
	parts := strings.Split(suffix, "-")
	if len(parts) != 3 || len(parts[0]) != 4 || len(parts[1]) != 2 || len(parts[2]) != 2 {
		return false
	}
	for _, part := range parts {
		for _, r := range part {
			if r < '0' || r > '9' {
				return false
			}
		}
	}
	return true
}

func hasOpenAIImageGenerationTool(reqBody map[string]any) bool {
	if toolsContainImageGeneration(reqBody["tools"]) {
		return true
	}
	return inputContainsImageGenerationTool(reqBody["input"])
}

func hasCodexImageGenerationFunctionTool(reqBody map[string]any) bool {
	return len(reqBody) > 0 &&
		codexToolsContainFunctionName(reqBody["tools"], codexImageGenerationFunctionToolName)
}

func toolsContainImageGeneration(rawTools any) bool {
	if rawTools == nil {
		return false
	}
	tools, ok := rawTools.([]any)
	if !ok {
		return false
	}
	for _, rawTool := range tools {
		toolMap, ok := rawTool.(map[string]any)
		if !ok {
			continue
		}
		if isOpenAIImageGenerationToolMap(toolMap) {
			return true
		}
	}
	return false
}

func isOpenAIImageGenerationToolMap(tool map[string]any) bool {
	return isOpenAIImageGenerationType(firstNonEmptyString(tool["type"])) ||
		isImageGenNamespaceToolMap(tool)
}

func isImageGenNamespaceToolMap(tool map[string]any) bool {
	return strings.TrimSpace(firstNonEmptyString(tool["type"])) == "namespace" &&
		isOpenAIImageGenNamespaceName(firstNonEmptyString(tool["name"]))
}

func inputContainsImageGenerationTool(rawInput any) bool {
	input, ok := rawInput.([]any)
	if !ok {
		return false
	}
	for _, rawItem := range input {
		item, ok := rawItem.(map[string]any)
		if !ok {
			continue
		}
		if strings.TrimSpace(firstNonEmptyString(item["type"])) != "additional_tools" {
			continue
		}
		if toolsContainImageGeneration(item["tools"]) {
			return true
		}
	}
	return false
}

// stripOpenAIImageGenerationTools keeps account-level strip policy symmetric
// across standard Responses tools, Responses Lite additional_tools, and tool_choice.
func stripOpenAIImageGenerationTools(reqBody map[string]any) bool {
	if reqBody == nil {
		return false
	}
	modified := stripOpenAIImageGenerationToolList(reqBody, "tools")
	if stripOpenAIImageGenerationToolsFromInput(reqBody) {
		modified = true
	}
	if openAIAnyToolChoiceSelectsImageGeneration(reqBody["tool_choice"]) {
		delete(reqBody, "tool_choice")
		modified = true
	}
	return modified
}

func stripOpenAIImageGenerationToolList(container map[string]any, key string) bool {
	rawTools, ok := container[key]
	if !ok || rawTools == nil {
		return false
	}
	tools, ok := rawTools.([]any)
	if !ok {
		return false
	}
	filtered := make([]any, 0, len(tools))
	removed := false
	for _, rawTool := range tools {
		if toolMap, ok := rawTool.(map[string]any); ok && isOpenAIImageGenerationToolMap(toolMap) {
			removed = true
			continue
		}
		filtered = append(filtered, rawTool)
	}
	if !removed {
		return false
	}
	if len(filtered) == 0 {
		delete(container, key)
	} else {
		container[key] = filtered
	}
	return true
}

func stripOpenAIImageGenerationToolsFromInput(reqBody map[string]any) bool {
	input, ok := reqBody["input"].([]any)
	if !ok {
		return false
	}

	filteredInput := make([]any, 0, len(input))
	modified := false
	for _, rawItem := range input {
		item, ok := rawItem.(map[string]any)
		if !ok || strings.TrimSpace(firstNonEmptyString(item["type"])) != "additional_tools" {
			filteredInput = append(filteredInput, rawItem)
			continue
		}
		if !stripOpenAIImageGenerationToolList(item, "tools") {
			filteredInput = append(filteredInput, rawItem)
			continue
		}
		modified = true
		if _, hasTools := item["tools"]; hasTools {
			filteredInput = append(filteredInput, rawItem)
		}
		// An empty additional_tools carrier is not useful upstream; drop the item
		// after its only declared capability has been removed.
	}
	if modified {
		reqBody["input"] = filteredInput
	}
	return modified
}

// stripOpenAIImageGenerationToolsFromRawPayload is the shared adapter for paths
// that forward raw HTTP or WebSocket payloads without the normal request map.
func stripOpenAIImageGenerationToolsFromRawPayload(payload []byte) ([]byte, bool, error) {
	if !openAIRequestBodyHasImageGenerationDeclaration(payload) {
		if json.Valid(payload) {
			return payload, false, nil
		}
		var invalidPayload map[string]any
		return payload, false, json.Unmarshal(payload, &invalidPayload)
	}
	payloadMap := make(map[string]any)
	if err := json.Unmarshal(payload, &payloadMap); err != nil {
		return payload, false, err
	}
	if !stripOpenAIImageGenerationTools(payloadMap) {
		return payload, false, nil
	}
	rebuilt, err := json.Marshal(payloadMap)
	if err != nil {
		return payload, false, err
	}
	return rebuilt, true, nil
}

func normalizeOpenAIResponsesImageGenerationTools(reqBody map[string]any) bool {
	rawTools, ok := reqBody["tools"]
	if !ok || rawTools == nil {
		return false
	}
	tools, ok := rawTools.([]any)
	if !ok {
		return false
	}

	modified := false
	for _, rawTool := range tools {
		toolMap, ok := rawTool.(map[string]any)
		if !ok || strings.TrimSpace(firstNonEmptyString(toolMap["type"])) != "image_generation" {
			continue
		}
		if model, ok := toolMap["model"].(string); ok {
			if resolved := resolveOpenAIImageModelAlias(model); resolved != model {
				toolMap["model"] = resolved
				modified = true
			}
		}
		if _, ok := toolMap["output_format"]; !ok {
			if value := strings.TrimSpace(firstNonEmptyString(toolMap["format"])); value != "" {
				toolMap["output_format"] = value
				modified = true
			}
		}
		if _, ok := toolMap["output_compression"]; !ok {
			if value, exists := toolMap["compression"]; exists && value != nil {
				toolMap["output_compression"] = value
				modified = true
			}
		}
		if _, ok := toolMap["format"]; ok {
			delete(toolMap, "format")
			modified = true
		}
		if _, ok := toolMap["compression"]; ok {
			delete(toolMap, "compression")
			modified = true
		}
		imageModel := strings.ToLower(strings.TrimSpace(firstNonEmptyString(toolMap["model"])))
		if strings.HasPrefix(imageModel, "gpt-image-2") {
			if _, ok := toolMap["input_fidelity"]; ok {
				delete(toolMap, "input_fidelity")
				modified = true
			}
		}
	}
	return modified
}

func normalizeOpenAIResponseFormatSchemas(reqBody map[string]any) bool {
	if reqBody == nil {
		return false
	}
	modified := false
	normalizeFormat := func(format map[string]any) {
		if format == nil || strings.TrimSpace(firstNonEmptyString(format["type"])) != "json_schema" {
			return
		}
		if schema, ok := format["schema"].(map[string]any); ok && normalizeOpenAIResponseJSONSchema(schema) {
			modified = true
		}
		if jsonSchema, ok := format["json_schema"].(map[string]any); ok {
			if schema, ok := jsonSchema["schema"].(map[string]any); ok && normalizeOpenAIResponseJSONSchema(schema) {
				modified = true
			}
		}
	}
	if text, ok := reqBody["text"].(map[string]any); ok {
		if format, ok := text["format"].(map[string]any); ok {
			normalizeFormat(format)
		}
	}
	if responseFormat, ok := reqBody["response_format"].(map[string]any); ok {
		normalizeFormat(responseFormat)
	}
	return modified
}

// normalizeOpenAIResponseJSONSchema deliberately preserves the caller's schema.
// Removing constraints or inferring object/array types changes its acceptance
// set. No semantics-preserving rewrite is established for the historical
// "invalid schema keyword" error, which did not identify a keyword. Keep this
// boundary for callers; unsupported schemas must retain their parameter error.
func normalizeOpenAIResponseJSONSchema(_ map[string]any) bool {
	return false
}

func ensureOpenAIResponsesImageGenerationTool(reqBody map[string]any) bool {
	if len(reqBody) == 0 {
		return false
	}
	if hasCodexImageGenerationFunctionTool(reqBody) {
		return false
	}
	if hasOpenAIImageGenerationTool(reqBody) {
		return false
	}

	tool := map[string]any{
		"type":          "image_generation",
		"output_format": "png",
	}

	rawTools, ok := reqBody["tools"]
	if !ok || rawTools == nil {
		reqBody["tools"] = []any{tool}
		return true
	}

	tools, ok := rawTools.([]any)
	if !ok {
		reqBody["tools"] = []any{tool}
		return true
	}
	reqBody["tools"] = append(tools, tool)
	return true
}

func ensureOpenAIResponsesImageGenerationToolChoiceAuto(reqBody map[string]any) bool {
	if len(reqBody) == 0 || hasCodexImageGenerationFunctionTool(reqBody) || !hasOpenAIImageGenerationTool(reqBody) {
		return false
	}
	if _, ok := reqBody["tool_choice"]; ok {
		return false
	}
	reqBody["tool_choice"] = "auto"
	return true
}

func applyCodexImageGenerationBridgeInstructions(reqBody map[string]any) bool {
	if len(reqBody) == 0 || hasCodexImageGenerationFunctionTool(reqBody) || !hasOpenAIImageGenerationTool(reqBody) {
		return false
	}

	existing, _ := reqBody["instructions"].(string)
	if strings.Contains(existing, codexImageGenerationBridgeMarker) {
		return false
	}

	existing = strings.TrimRight(existing, " \t\r\n")
	if strings.TrimSpace(existing) == "" {
		reqBody["instructions"] = codexImageGenerationBridgeText
		return true
	}

	reqBody["instructions"] = existing + "\n\n" + codexImageGenerationBridgeText
	return true
}

func validateOpenAIResponsesImageModel(reqBody map[string]any, model string) error {
	if !hasOpenAIImageGenerationTool(reqBody) {
		return nil
	}
	model = strings.TrimSpace(model)
	if !isOpenAIImageGenerationModel(model) {
		return nil
	}
	return fmt.Errorf("/v1/responses image_generation requests require a Responses-capable text model; image-only model %q is not allowed", model)
}

func normalizeOpenAIResponsesImageOnlyModel(reqBody map[string]any) bool {
	if len(reqBody) == 0 {
		return false
	}
	imageModel := strings.TrimSpace(firstNonEmptyString(reqBody["model"]))
	if !isOpenAIImageGenerationModel(imageModel) {
		return false
	}
	imageModel = resolveOpenAIImageModelAlias(imageModel)

	modified := false
	tools, _ := reqBody["tools"].([]any)
	imageToolIndex := -1
	for i, rawTool := range tools {
		toolMap, ok := rawTool.(map[string]any)
		if !ok {
			continue
		}
		if strings.TrimSpace(firstNonEmptyString(toolMap["type"])) == "image_generation" {
			imageToolIndex = i
			break
		}
	}
	if imageToolIndex < 0 {
		tools = append(tools, map[string]any{
			"type":  "image_generation",
			"model": imageModel,
		})
		imageToolIndex = len(tools) - 1
		reqBody["tools"] = tools
		modified = true
	}

	if toolMap, ok := tools[imageToolIndex].(map[string]any); ok {
		if strings.TrimSpace(firstNonEmptyString(toolMap["model"])) == "" {
			toolMap["model"] = imageModel
			modified = true
		}
		for _, key := range []string{
			"n",
			"size",
			"quality",
			"complexity",
			"input_fidelity",
			"background",
			"output_format",
			"output_compression",
			"moderation",
			"style",
			"partial_images",
			"frame_count",
			"frame_duration_ms",
		} {
			if value, exists := reqBody[key]; exists {
				if _, toolHas := toolMap[key]; !toolHas && value != nil {
					toolMap[key] = value
				}
				delete(reqBody, key)
				modified = true
			}
		}
	}

	// Fields moved from the Images shape need the same model-specific cleanup
	// as tools supplied explicitly, including alias resolution and input_fidelity.
	if normalizeOpenAIResponsesImageGenerationTools(reqBody) {
		modified = true
	}

	if prompt := strings.TrimSpace(firstNonEmptyString(reqBody["prompt"])); prompt != "" {
		if _, hasInput := reqBody["input"]; !hasInput {
			reqBody["input"] = prompt
		}
		delete(reqBody, "prompt")
		modified = true
	}

	if _, ok := reqBody["tool_choice"]; !ok {
		reqBody["tool_choice"] = map[string]any{"type": "image_generation"}
		modified = true
	}
	mainModel := openAIImagesResponsesMainModelValue()
	if imageModel != mainModel {
		modified = true
	}
	reqBody["model"] = mainModel
	return modified
}

func normalizeOpenAIModelForUpstream(account *Account, model string) string {
	if openai.IsGPT62ModelSpelling(model) {
		return normalizeKnownOpenAICodexModel(model)
	}
	if openai.IsGPT61SolModelSpelling(model) {
		return "gpt-6.1-sol"
	}
	if account == nil || account.UsesOpenAICodexProtocol() {
		if openai.GPT63ModelID(model) != "" {
			return NormalizeOpenAICompatRequestedModel(model)
		}
		return normalizeCodexModel(model)
	}
	model = strings.TrimSpace(model)
	if account.Platform == PlatformDeepseek {
		// DeepSeek 走 OpenAI 兼容入口，不经 Anthropic 入站的 [1m] 后缀归一
		// （parseGatewayRequestCurrentBody 仅处理 PlatformAnthropic 协议）。
		// 官方 Claude Code 接入要求 ANTHROPIC_MODEL=deepseek-flash[1m] 写法，
		// 出站前剥离泄漏的客户端上下文后缀，转发规范名给上游。
		return normalizeClaudeCodeLongContextModel(model)
	}
	return model
}

func SupportsVerbosity(model string) bool {
	if !strings.HasPrefix(model, "gpt-") {
		return true
	}

	var major, minor int
	n, _ := fmt.Sscanf(model, "gpt-%d.%d", &major, &minor)

	if major > 5 {
		return true
	}
	if major < 5 {
		return false
	}

	// gpt-5
	if n == 1 {
		return true
	}

	return minor >= 3
}

func getNormalizedCodexModel(modelID string) string {
	key := codexModelLookupKey(modelID)
	if key == "" {
		return ""
	}
	if mapped, ok := codexModelMap[key]; ok {
		return mapped
	}
	return ""
}

// extractTextFromContent extracts plain text from a content value that is either
// a Go string or a []any of text-like content-part maps.
func extractTextFromContent(content any) string {
	switch v := content.(type) {
	case string:
		return v
	case []any:
		var parts []string
		for _, part := range v {
			m, ok := part.(map[string]any)
			if !ok {
				continue
			}
			switch t, _ := m["type"].(string); t {
			case "text", "input_text", "output_text":
				if text, ok := m["text"].(string); ok {
					parts = append(parts, text)
				}
			}
		}
		return strings.Join(parts, "")
	default:
		return ""
	}
}

// Later system messages must retain their authority and position. Moving
// them into top-level instructions would change the prefix of earlier turns.
func keepCodexLateSystemMessagesInPlace(request map[string]any, model string) bool {
	input, _ := request["input"].([]any)
	if len(input) == 0 || !isCanonicalGPTChatModel(model) {
		return false
	}
	previous, _ := request["previous_response_id"].(string)
	leading := strings.TrimSpace(previous) == "" && request["conversation"] == nil
	changed := false
	for _, raw := range input {
		item, _ := raw.(map[string]any)
		role, _ := item["role"].(string)
		kind, _ := item["type"].(string)
		if kind == openAIAdditionalToolsItemType && role == "" {
			continue // A leading Lite tool declaration precedes the conversation.
		}
		if (kind != "" && kind != "message") || (role != "system" && role != "developer") {
			leading = false
		}
		if role == "system" && !leading {
			item["role"] = "developer"
			changed = true
		}
	}
	return changed
}

// extractSystemMessagesFromInput scans input for role=="system" and mirrors
// their text into reqBody["instructions"]. By default it maps those items to
// developer so Responses JSON mode can still see JSON instructions in input.
// When omitPromoted is true, text-only items are removed after their content is
// losslessly promoted; mixed or malformed content is retained as developer.
func extractSystemMessagesFromInput(reqBody map[string]any, omitPromoted bool) bool {
	input, ok := reqBody["input"].([]any)
	if !ok || len(input) == 0 {
		return false
	}

	var systemTexts []string
	filteredInput := make([]any, 0, len(input))
	modified := false
	for _, item := range input {
		m, ok := item.(map[string]any)
		if !ok || m["role"] != "system" {
			filteredInput = append(filteredInput, item)
			continue
		}

		if omitPromoted {
			if losslessText, lossless := extractLosslessTextFromContent(m["content"]); lossless {
				if losslessText != "" {
					systemTexts = append(systemTexts, losslessText)
				}
				modified = true
				continue
			}
		}

		if text := extractTextFromContent(m["content"]); text != "" {
			systemTexts = append(systemTexts, text)
		}
		m["role"] = "developer"
		filteredInput = append(filteredInput, item)
		modified = true
	}
	if omitPromoted && len(filteredInput) != len(input) {
		reqBody["input"] = filteredInput
	}

	if len(systemTexts) == 0 {
		return modified
	}

	extracted := strings.Join(systemTexts, "\n\n")
	if existing, ok := reqBody["instructions"].(string); ok && strings.TrimSpace(existing) != "" {
		reqBody["instructions"] = extracted + "\n\n" + existing
	} else {
		reqBody["instructions"] = extracted
	}
	return true
}

// extractLosslessTextFromContent returns text only when the entire content can
// be represented by an instructions string without dropping non-text parts.
func extractLosslessTextFromContent(content any) (string, bool) {
	switch v := content.(type) {
	case string:
		return v, true
	case []any:
		var b strings.Builder
		for _, part := range v {
			m, ok := part.(map[string]any)
			if !ok {
				return "", false
			}
			typeName, ok := m["type"].(string)
			if !ok || (typeName != "text" && typeName != "input_text" && typeName != "output_text") {
				return "", false
			}
			text, ok := m["text"].(string)
			if !ok {
				return "", false
			}
			_, _ = b.WriteString(text)
		}
		return b.String(), true
	default:
		return "", false
	}
}

func extractPromptLikeInstructionsFromInput(reqBody map[string]any) string {
	input, ok := reqBody["input"].([]any)
	if !ok || len(input) == 0 {
		return ""
	}
	var texts []string
	for _, item := range input {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		role, _ := m["role"].(string)
		switch role {
		case "developer", "system":
			if text := strings.TrimSpace(extractTextFromContent(m["content"])); text != "" {
				texts = append(texts, text)
			}
		}
	}
	return strings.Join(texts, "\n\n")
}

// defaultCodexSynthInstructions 返回合成路径在 instructions 为空时应填入的默认提示词。
//
// 按 model 选择真实 Codex CLI 的 base instructions，使合成请求在提示词层面贴近真实 Codex 行为；
// 若内嵌 prompt 意外为空，回退到最小占位符以保证字段非空。
func defaultCodexSynthInstructions(model string) string {
	if instructions := strings.TrimSpace(openai.CodexBaseInstructionsForModel(model)); instructions != "" {
		return instructions
	}
	return "You are a helpful coding assistant."
}

// ensureCodexResponsesDefaults fills fields that the native Codex request
// builder always serializes. Existing caller values remain authoritative.
func ensureCodexResponsesDefaults(reqBody map[string]any) bool {
	if reqBody == nil {
		return false
	}
	changed := false
	if _, ok := reqBody["reasoning"]; !ok {
		reqBody["reasoning"] = map[string]any{}
		changed = true
	}
	if _, ok := reqBody["tool_choice"]; !ok {
		reqBody["tool_choice"] = "auto"
		changed = true
	}
	if _, ok := reqBody["parallel_tool_calls"]; !ok {
		reqBody["parallel_tool_calls"] = openAIRequestBodyHasToolsMap(reqBody)
		changed = true
	}
	if _, ok := reqBody["include"]; !ok {
		reqBody["include"] = []any{"reasoning.encrypted_content"}
		changed = true
	} else if ensureCodexReasoningInclude(reqBody) {
		changed = true
	}
	return changed
}

func openAIRequestBodyHasToolsMap(reqBody map[string]any) bool {
	if tools, ok := reqBody["tools"].([]any); ok && len(tools) > 0 {
		return true
	}
	input, _ := reqBody["input"].([]any)
	for _, raw := range input {
		item, ok := raw.(map[string]any)
		if !ok || item["type"] != "additional_tools" {
			continue
		}
		if tools, ok := item["tools"].([]any); ok && len(tools) > 0 {
			return true
		}
	}
	return false
}

// ensureCodexReasoningInclude 补齐 Codex Responses 默认的加密 reasoning 输出。
// 对非数组 include 保持原样，避免覆盖调用方的非法输入并改变原有错误语义。
func ensureCodexReasoningInclude(reqBody map[string]any) bool {
	reasoning, ok := reqBody["reasoning"].(map[string]any)
	if !ok || len(reasoning) == 0 {
		return false
	}
	const encrypted = "reasoning.encrypted_content"
	switch existing := reqBody["include"].(type) {
	case nil:
		reqBody["include"] = []any{encrypted}
		return true
	case []any:
		for _, v := range existing {
			if s, ok := v.(string); ok && s == encrypted {
				return false
			}
		}
		reqBody["include"] = append(existing, encrypted)
		return true
	default:
		return false
	}
}

// applyCodexClientMetadata 在请求体补齐 client_metadata["x-codex-installation-id"]，
// 取值为账号真实的 openai_device_id（最新 Codex 在请求体携带的安装标识）。
//
// 加法式、幂等：仅在账号存在 device_id 且该键缺失时注入，绝不覆盖既有 client_metadata
// （如 turn metadata），也不伪造——无 device_id 时不写入。
func applyCodexClientMetadata(reqBody map[string]any, account *Account) bool {
	if account == nil {
		return false
	}
	deviceID := strings.TrimSpace(account.GetOpenAIDeviceID())
	if deviceID == "" {
		return false
	}
	const key = "x-codex-installation-id"
	switch existing := reqBody["client_metadata"].(type) {
	case map[string]any:
		if v, ok := existing[key].(string); ok && strings.TrimSpace(v) != "" {
			return false
		}
		existing[key] = deviceID
		reqBody["client_metadata"] = existing
		return true
	case map[string]string:
		if strings.TrimSpace(existing[key]) != "" {
			return false
		}
		next := make(map[string]any, len(existing)+1)
		for k, v := range existing {
			next[k] = v
		}
		next[key] = deviceID
		reqBody["client_metadata"] = next
		return true
	case nil:
		reqBody["client_metadata"] = map[string]any{key: deviceID}
		return true
	default:
		return false
	}
}

// applyInstructions 处理 instructions 字段：仅在 instructions 为空时填充默认值。
// Codex ≥ 0.162 把基础指令放在 input 首位的 developer 消息
// （content_item_kinds=["model.base_instructions"]），不发顶层 instructions；
// 此时补默认值会让上游收到两份基础 prompt，故跳过。
func applyInstructions(reqBody map[string]any, isCodexCLI bool) bool {
	if !isInstructionsEmpty(reqBody) || codexInputMapCarriesBaseInstructions(reqBody) {
		return false
	}
	model, _ := reqBody["model"].(string)
	reqBody["instructions"] = defaultCodexSynthInstructions(model)
	return true
}

// isInstructionsEmpty 检查 instructions 字段是否为空
// 处理以下情况：字段不存在、nil、空字符串、纯空白字符串
func isInstructionsEmpty(reqBody map[string]any) bool {
	val, exists := reqBody["instructions"]
	if !exists {
		return true
	}
	if val == nil {
		return true
	}
	str, ok := val.(string)
	if !ok {
		return true
	}
	return strings.TrimSpace(str) == ""
}

type codexInputFilterOptions struct {
	PreserveReferences  bool
	PreserveCallIDs     bool
	ExecNotificationIDs map[string]bool
	// Only the Codex backend transform opts into its prefix_suffix identity
	// contract; direct compatibility helper callers retain their legacy policy.
	NativeItemIDs           bool
	PreserveSourceToolUUIDs bool
}

// filterCodexInput 按需过滤 item_reference 与 id。
// preserveReferences 为 true 时保持引用与 id，以满足续链请求对上下文的依赖。
func filterCodexInput(input []any, preserveReferences bool) []any {
	return filterCodexInputWithOptions(input, codexInputFilterOptions{
		PreserveReferences: preserveReferences,
	})
}

func (opts codexInputFilterOptions) normalizedCallID(itemType, id string) string {
	if opts.ExecNotificationIDs[id] && (itemType == "custom_tool_call" || itemType == "custom_tool_call_output") {
		return id
	}
	if opts.PreserveCallIDs && len(id) <= codexCallIDMaxLength {
		return id
	}
	return normalizeCodexCallIDForItemType(itemType, id)
}

// The Codex HTTP tool-loop wire uses fc_* for the item and call_* for its
// correlation with the tool result. Rewriting the latter changes an exact
// copy of the upstream output and invalidates the WebSocket checkpoint.
// Only complete inline pairs get this spelling. Authorization and the
// checkpoint's full history, credential and connection checks remain separate.
func codexResponsesHaveNativeFunctionPairs(proof OpenAIContinuationReplayProof, body []byte, decoded map[string]any) bool {
	if proof.Calls == 0 || proof.Calls != proof.Outputs || proof.HasPreviousResponseID || proof.HasConversation || proof.HasItemReference {
		return false
	}
	if proof.Verdict != OpenAIContinuationProofInline {
		if proof.Reason != "credential_or_hosted_state" || proof.ToolContextUnproven {
			return false
		}
		// A caller can include complete encrypted reasoning with the tool
		// loop. Check the inline structure on the current credential only.
		// This result is never used to move or retrieve any upstream state.
		if analyzeOpenAIContinuationReplayProof(body, true).Verdict != OpenAIContinuationProofInline {
			return false
		}
	}
	input, _ := decoded["input"].([]any)
	functionCalls := 0
	for _, raw := range input {
		item, _ := raw.(map[string]any)
		if item["type"] != "function_call" {
			continue
		}
		id, _ := item["id"].(string)
		callID, _ := item["call_id"].(string)
		if !strings.HasPrefix(id, "fc_") || len(id) <= len("fc_") || len(id) > codexCallIDMaxLength ||
			!strings.HasPrefix(callID, "call_") || len(callID) <= len("call_") || len(callID) > codexCallIDMaxLength {
			return false
		}
		functionCalls++
	}
	// Each call must be a native function. The proof already matched every
	// output to its unique, preceding call of the right kind.
	return functionCalls == proof.Calls
}

func codexItemReferenceIDMappings(input []any, opts codexInputFilterOptions) map[string]string {
	mappings := make(map[string]string)
	ambiguous := make(map[string]struct{})
	for _, rawItem := range input {
		item, ok := rawItem.(map[string]any)
		if !ok {
			continue
		}
		itemType := strings.TrimSpace(firstNonEmptyString(item["type"]))
		if !isCodexToolCallItemType(itemType) {
			continue
		}
		rawCallID := strings.TrimSpace(firstNonEmptyString(item["call_id"]))
		if rawCallID == "" {
			continue
		}
		normalized := opts.normalizedCallID(itemType, rawCallID)
		if existing, exists := mappings[rawCallID]; exists && existing != normalized {
			delete(mappings, rawCallID)
			ambiguous[rawCallID] = struct{}{}
			continue
		}
		if _, conflict := ambiguous[rawCallID]; !conflict {
			mappings[rawCallID] = normalized
		}
	}
	return mappings
}

func codexInputItemIDs(input []any) map[string]struct{} {
	itemIDs := make(map[string]struct{})
	for _, rawItem := range input {
		item, ok := rawItem.(map[string]any)
		if !ok || strings.TrimSpace(firstNonEmptyString(item["type"])) == "item_reference" {
			continue
		}
		itemType := strings.TrimSpace(firstNonEmptyString(item["type"]))
		id := strings.TrimSpace(firstNonEmptyString(item["id"]))
		if id != "" && !shouldStripOpenAIResponsesInputItemID(itemType, id) {
			itemIDs[id] = struct{}{}
		}
	}
	return itemIDs
}

func codexInputCallIDs(input []any) map[string]struct{} {
	callIDs := make(map[string]struct{})
	for _, rawItem := range input {
		item, ok := rawItem.(map[string]any)
		if !ok || !isCodexToolCallItemType(strings.TrimSpace(firstNonEmptyString(item["type"]))) {
			continue
		}
		if callID := strings.TrimSpace(firstNonEmptyString(item["call_id"])); callID != "" {
			callIDs[callID] = struct{}{}
		}
	}
	return callIDs
}

// Only compact UUID-shaped declaration IDs; other provider IDs are opaque.
func normalizeCodexAdditionalToolsID(id string, preserveSourceUUIDs bool) string {
	if len(id) != 39 || !strings.HasPrefix(id, "at_") ||
		id[11] != '-' || id[16] != '-' || id[21] != '-' || id[26] != '-' {
		return id
	}
	compactUUID := strings.ReplaceAll(id[3:], "-", "")
	if len(compactUUID) != 32 {
		return id
	}
	decoded, err := hex.DecodeString(compactUUID)
	if err != nil {
		return id
	}
	// The source CLI sends canonical lowercase UUIDv7 declaration IDs.
	// Only these IDs keep their hyphens. The shared mapping also keeps
	// item_reference values bound to the same declaration.
	if preserveSourceUUIDs && decoded[6]>>4 == 7 && decoded[8]&0xc0 == 0x80 && strings.ToLower(compactUUID) == compactUUID {
		return id
	}
	return "at_" + compactUUID
}

func codexAdditionalToolsIDMappings(input []any, preserveSourceUUIDs bool) map[string]string {
	var mappings map[string]string
	for _, rawItem := range input {
		item, ok := rawItem.(map[string]any)
		if !ok || item["type"] != "additional_tools" {
			continue
		}
		if id, ok := item["id"].(string); ok {
			if normalizedID := normalizeCodexAdditionalToolsID(id, preserveSourceUUIDs); normalizedID != id {
				if mappings == nil {
					mappings = make(map[string]string)
				}
				mappings[id] = normalizedID
			}
		}
	}
	return mappings
}

func normalizeCodexNativeAdditionalToolsIDs(input []any, preserveSourceUUIDs bool) []any {
	mappings := codexAdditionalToolsIDMappings(input, preserveSourceUUIDs)
	if len(mappings) == 0 {
		return nil
	}
	normalized := slices.Clone(input)
	for i, rawItem := range input {
		item, _ := rawItem.(map[string]any)
		if item["type"] != "additional_tools" && item["type"] != "item_reference" {
			continue
		}
		id, _ := item["id"].(string)
		replacement, ok := mappings[id]
		if !ok {
			continue
		}
		updated := maps.Clone(item)
		updated["id"] = replacement
		normalized[i] = updated
	}
	return normalized
}

// The passthrough/WebSocket compatibility path must not decode and re-encode
// whole requests. Patch only declaration IDs and references to those declarations.
func normalizeCodexAdditionalToolsIDsBody(body []byte, preserveSourceUUIDs bool) ([]byte, bool, error) {
	input := parseRawJSONView(body).Get("input")
	if !input.IsArray() {
		return body, false, nil
	}
	mappings := make(map[string]string)
	input.ForEach(func(_, item gjson.Result) bool {
		if id := item.Get("id"); item.Get("type").String() == "additional_tools" && id.Type == gjson.String {
			if normalizedID := normalizeCodexAdditionalToolsID(id.Str, preserveSourceUUIDs); normalizedID != id.Str {
				mappings[id.Str] = normalizedID
			}
		}
		return true
	})
	if len(mappings) == 0 {
		return body, false, nil
	}
	items := make([]string, 0)
	var patchErr error
	input.ForEach(func(_, item gjson.Result) bool {
		raw := item.Raw
		if typ := item.Get("type").String(); typ == "additional_tools" || typ == "item_reference" {
			if id := item.Get("id"); id.Type == gjson.String {
				if normalizedID, mapped := mappings[id.Str]; mapped {
					raw, patchErr = sjson.Set(raw, "id", normalizedID)
					if patchErr != nil {
						return false
					}
				}
			}
		}
		items = append(items, raw)
		return true
	})
	if patchErr != nil {
		return body, false, fmt.Errorf("normalize additional_tools ID: %w", patchErr)
	}
	return replaceOpenAIRawInput(body, input, items), true, nil
}

func filterCodexInputWithOptions(input []any, opts codexInputFilterOptions) []any {
	filtered := make([]any, 0, len(input))
	referenceIDMappings := codexItemReferenceIDMappings(input, opts)
	additionalToolsIDMappings := codexAdditionalToolsIDMappings(input, opts.PreserveSourceToolUUIDs)
	inputItemIDs := codexInputItemIDs(input)
	inputCallIDs := codexInputCallIDs(input)
	for _, item := range input {
		m, ok := item.(map[string]any)
		if !ok {
			filtered = append(filtered, item)
			continue
		}
		typ, _ := m["type"].(string)
		if typ != "" && !isCodexToolCallItemType(typ) && !isCodexKnownNonToolCallItemType(typ) {
			// Unfamiliar native families have no local normalization contract.
			// Keep their identities and payload intact; they still cannot prove
			// complete history or authorize replay/cross-account continuation.
			filtered = append(filtered, item)
			continue
		}

		// Complete native reasoning is self-contained through encrypted_content.
		// Fixed Codex bfdbf01 preserves valid prefixed IDs on these items; only
		// bare/incomplete/legacy reasoning keeps the older ID stripping policy.
		// Other fields, including opaque extensions, remain untouched.
		if typ == "reasoning" {
			keepID := keepOpenAIReasoningReplayID(m["id"], m["encrypted_content"], m["status"])
			newItem := make(map[string]any, len(m))
			for key, value := range m {
				if key == "call_id" || (key == "id" && !keepID) {
					// Reasoning has no tool-result pairing; bare IDs are not reusable.
					continue
				}
				newItem[key] = value
			}
			if summary, ok := newItem["summary"]; !ok || summary == nil {
				// Upstream requires a summary field; an empty array satisfies it.
				newItem["summary"] = []any{}
			}
			filtered = append(filtered, newItem)
			continue
		}

		// 仅修正真正的 tool/function call 标识，避免误改普通 message/reasoning id；
		// 若 item_reference 指向 legacy call_* 标识，则仅修正该引用本身。
		fixCallIDPrefix := func(id string) string {
			return opts.normalizedCallID(typ, id)
		}

		if typ == "item_reference" {
			if !opts.PreserveReferences {
				continue
			}
			if id, ok := m["id"].(string); ok {
				strip := shouldStripOpenAIResponsesInputItemID(typ, id)
				if opts.NativeItemIDs {
					strip = !hasNativeCodexInputItemID(id)
				}
				if strip {
					continue
				}
			}
			newItem := make(map[string]any, len(m))
			for key, value := range m {
				newItem[key] = value
			}
			if id, ok := newItem["id"].(string); ok {
				if normalizedID, mapped := additionalToolsIDMappings[id]; mapped {
					newItem["id"] = normalizedID
				}
			}
			if id, ok := newItem["id"].(string); ok && strings.HasPrefix(strings.TrimSpace(id), "call_") {
				trimmedID := strings.TrimSpace(id)
				_, referencesExistingItem := inputItemIDs[trimmedID]
				if !referencesExistingItem {
					if normalizedID, mapped := referenceIDMappings[trimmedID]; mapped {
						newItem["id"] = normalizedID
					} else if _, hasSameTurnCall := inputCallIDs[trimmedID]; !hasSameTurnCall {
						// A bare call_* reference is a legacy function-call identifier.
						// Normalize it even when its call item lives in an earlier turn.
						newItem["id"] = normalizeCodexCallID(trimmedID)
					}
				}
			}
			filtered = append(filtered, newItem)
			continue
		}

		newItem := m
		copied := false
		// 仅在需要修改字段时创建副本，避免直接改写原始输入。
		ensureCopy := func() {
			if copied {
				return
			}
			newItem = make(map[string]any, len(m))
			for key, value := range m {
				newItem[key] = value
			}
			copied = true
		}

		if isCodexToolCallItemType(typ) {
			if !isCodexExternalMessageOutputMap(m, typ) {
				callID, ok := m["call_id"].(string)
				if !ok || strings.TrimSpace(callID) == "" {
					if id, ok := m["id"].(string); ok && strings.TrimSpace(id) != "" {
						callID = id
						ensureCopy()
						newItem["call_id"] = callID
					}
				}

				if callID != "" {
					fixedCallID := fixCallIDPrefix(callID)
					if fixedCallID != callID {
						ensureCopy()
						newItem["call_id"] = fixedCallID
					}
				}
			}
		}

		if !isCodexToolCallItemType(typ) {
			ensureCopy()
			delete(newItem, "call_id")
		}

		if codexInputItemRequiresName(typ) {
			if strings.TrimSpace(firstNonEmptyString(m["name"])) == "" {
				name := firstNonEmptyString(m["tool_name"])
				if name == "" {
					if function, ok := m["function"].(map[string]any); ok {
						name = firstNonEmptyString(function["name"])
					}
				}
				if name == "" {
					name = "tool"
				}
				ensureCopy()
				newItem["name"] = name
			}
		}

		// additional_tools IDs identify declarations carried in this request,
		// not stored history. Removing them can change native tool discovery
		// into ordinary function calls even with store=false.
		if typ == "additional_tools" {
			if id, ok := m["id"].(string); ok {
				if normalizedID, mapped := additionalToolsIDMappings[id]; mapped {
					ensureCopy()
					newItem["id"] = normalizedID
				}
			}
		} else if !opts.PreserveReferences && typ != openAIWebSearchCallItemType {
			ensureCopy()
			delete(newItem, "id")
		} else if id, ok := m["id"].(string); ok {
			strip := shouldStripOpenAIResponsesInputItemID(typ, id)
			if opts.NativeItemIDs {
				strip = !hasNativeCodexInputItemID(id)
			}
			if strip {
				ensureCopy()
				delete(newItem, "id")
			}
		}

		filtered = append(filtered, newItem)
	}
	return filtered
}

// isCodexKnownNonToolCallItemType bounds legacy cleanup to known passive or
// hosted items. Unknown native families must retain fields whose meaning the
// gateway has not established. This does not classify them as replayable tools.
func isCodexKnownNonToolCallItemType(typ string) bool {
	switch typ {
	case "", "message", "reasoning", "item_reference", "compaction",
		"additional_tools", "configuration_update", "image_generation_call",
		"web_search_call", "file_search_call", "code_interpreter_call":
		return true
	default:
		return false
	}
}

// isCodexExternalMessageOutputMap 识别 Codex ExternalMessage 形态的 standalone
// function_call_output（无 call_id 或空白 call_id，且带有非空字符串 name）。
// 这类项不是工具调用回执，不能把其 id 提升为 call_id，否则 OAuth 路径的孤儿清理会把它静默丢弃，
// WSv2 路径也会因伪造出无对应 function_call 的 call_id 触发上游 400。
func isCodexExternalMessageOutputMap(item map[string]any, typ string) bool {
	if !strings.EqualFold(strings.TrimSpace(typ), "function_call_output") {
		return false
	}
	if callIDVal, exists := item["call_id"]; exists {
		callID, ok := callIDVal.(string)
		if !ok || strings.TrimSpace(callID) != "" {
			return false
		}
	}
	name, ok := item["name"].(string)
	return ok && strings.TrimSpace(name) != ""
}

func isCodexToolCallItemType(typ string) bool {
	switch typ {
	case "function_call",
		"tool_call",
		"local_shell_call",
		"tool_search_call",
		"custom_tool_call",
		"mcp_tool_call",
		"function_call_output",
		"mcp_tool_call_output",
		"custom_tool_call_output",
		"tool_search_output":
		return true
	default:
		return false
	}
}

// isCodexToolCallInputType 仅匹配 call-input 类型（不含 output），这些类型的
// id 必须以 "fc" 开头，上游会校验 "Expected an ID that begins with 'fc'."。
func isCodexToolCallInputType(typ string) bool {
	switch typ {
	case "function_call",
		"tool_call",
		"local_shell_call",
		"tool_search_call",
		"custom_tool_call",
		"mcp_tool_call":
		return true
	default:
		return false
	}
}

func codexInputItemRequiresName(typ string) bool {
	switch strings.TrimSpace(typ) {
	case "function_call", "custom_tool_call", "mcp_tool_call":
		return true
	default:
		return false
	}
}

func normalizeCodexTools(reqBody map[string]any) bool {
	rawTools, ok := reqBody["tools"]
	if !ok || rawTools == nil {
		return false
	}
	tools, ok := rawTools.([]any)
	if !ok {
		return false
	}

	modified := false
	validTools := make([]any, 0, len(tools))

	for _, tool := range tools {
		toolMap, ok := tool.(map[string]any)
		if !ok {
			// Keep unknown structure as-is to avoid breaking upstream behavior.
			validTools = append(validTools, tool)
			continue
		}

		toolType, _ := toolMap["type"].(string)
		toolType = strings.TrimSpace(toolType)
		if toolType != "function" {
			validTools = append(validTools, toolMap)
			continue
		}

		// OpenAI Responses-style tools use top-level name/parameters.
		if name, ok := toolMap["name"].(string); ok && strings.TrimSpace(name) != "" {
			validTools = append(validTools, toolMap)
			continue
		}

		// ChatCompletions-style tools use {type:"function", function:{...}}.
		functionValue, hasFunction := toolMap["function"]
		function, ok := functionValue.(map[string]any)
		if !hasFunction || functionValue == nil || !ok || function == nil {
			// Drop invalid function tools.
			modified = true
			continue
		}

		if _, ok := toolMap["name"]; !ok {
			if name, ok := function["name"].(string); ok && strings.TrimSpace(name) != "" {
				toolMap["name"] = name
				modified = true
			}
		}
		if _, ok := toolMap["description"]; !ok {
			if desc, ok := function["description"].(string); ok && strings.TrimSpace(desc) != "" {
				toolMap["description"] = desc
				modified = true
			}
		}
		if _, ok := toolMap["parameters"]; !ok {
			if params, ok := function["parameters"]; ok {
				toolMap["parameters"] = params
				modified = true
			}
		}
		if _, ok := toolMap["strict"]; !ok {
			if strict, ok := function["strict"]; ok {
				toolMap["strict"] = strict
				modified = true
			}
		}

		validTools = append(validTools, toolMap)
	}

	if modified {
		reqBody["tools"] = validTools
	}

	return modified
}

// ensureCodexBaseInstructionsFirst moves the model.base_instructions developer
// message to input[0]. The official client always sends it first; bridge paths
// (for example the Claude Code todo guard) may prepend another developer item
// after synthesis, which would otherwise change the prefix the model sees.
func ensureCodexBaseInstructionsFirst(input []any) ([]any, bool) {
	if len(input) < 2 {
		return input, false
	}
	baseIndex := -1
	for i, raw := range input {
		item, ok := raw.(map[string]any)
		if ok {
			if isCodexBaseInstructionsItem(item) {
				baseIndex = i
				break
			}
			continue
		}
		rawMessage, ok := raw.(json.RawMessage)
		if !ok {
			continue
		}
		var decoded map[string]any
		if err := json.Unmarshal(rawMessage, &decoded); err != nil {
			continue
		}
		if isCodexBaseInstructionsItem(decoded) {
			baseIndex = i
			break
		}
	}
	if baseIndex <= 0 {
		return input, false
	}
	reordered := make([]any, 0, len(input))
	reordered = append(reordered, input[baseIndex])
	reordered = append(reordered, input[:baseIndex]...)
	reordered = append(reordered, input[baseIndex+1:]...)
	return reordered, true
}

// ensureCodexBaseInstructionsFirstInBody re-applies the input[0] invariant
// after bridge-specific prepends (for example the Claude Code todo guard).
func ensureCodexBaseInstructionsFirstInBody(reqBody map[string]any) bool {
	if reqBody == nil {
		return false
	}
	input, ok := reqBody["input"].([]any)
	if !ok {
		return false
	}
	reordered, moved := ensureCodexBaseInstructionsFirst(input)
	if moved {
		reqBody["input"] = reordered
	}
	return moved
}
