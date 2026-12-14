package service

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/pkg/apicompat"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

const openAIResponsesNamespaceNamesContextKey = "openai_responses_namespace_names"

// openAIResponsesNamespaceFieldBytes 是入口预检查用的字面量。带引号可避免匹配到
// 正文里的普通单词；键写成 unicode 转义时无法字节匹配，那条路径不会进入清理逻辑，
// 与改动前一致。
var openAIResponsesNamespaceFieldBytes = []byte(`"namespace"`)

// shouldFlattenOpenAIResponsesNamespaces 判定原生 Responses 转发前是否摊平
// Codex namespace 工具。
//
// 默认不摊平：OAuth 账号的 HTTP 出口恒为 chatgpt.com/backend-api/codex/responses
// （buildUpstreamRequest 只在 API Key 分支读 base_url），也就是 namespace 扩展的
// 定义方本身；Codex 客户端对 WS 与 HTTP 两条传输发送同一份 tools（codex-rs
// client.rs build_responses_request 无传输分支，WS 失败后会 session 级回落 HTTP
// 继续发同样的声明）。摊平只改写工具名，改不掉客户端在 tools 描述与 developer
// 消息里写死的 `to=functions.<namespace>.<tool>` 寻址约定，模型据此寻址必然落空
// （issue #4978）；命名空间名还可由 features.multi_agent_v2.tool_namespace 自定义、
// 或由 MCP/connector 动态生成（mcp__codex_apps__gmail），保留名单枚举不完。
//
// compact 端点例外：已知它的 schema 比 /responses 窄（连 input[].namespace 都会报
// Unknown parameter，见 issue #4761），而是否接受 namespace 工具声明没有任何实测
// 证据；compact 只做历史摘要、不需要模型寻址工具，回程也没有工具调用可还原，因此
// 保持 0.1.166 起就在跑的摊平行为，不随本次默认值翻转扩大风险面。
//
// 账号开关 openai_responses_flatten_namespaces 为不认识 namespace 的兼容上游保留
// 退路，打开后恢复旧行为：WSv2 上游原生支持 namespace，且 WS 出口
// （openai_ws_forwarder_v2）原样转发上游事件、不经 HTTP 回程还原，摊平后的平名
// 无法还原会破坏客户端工具匹配，因此实际走 WSv2 分支的请求仍保持 namespace 原样；
// 透传账号先于 WSv2 分支经 HTTP 转发返回，仍需摊平。
func shouldFlattenOpenAIResponsesNamespaces(
	account *Account,
	transport OpenAIUpstreamTransport,
	passthroughEnabled bool,
	compactPath bool,
) bool {
	if account == nil || !account.IsOpenAIOAuthLike() {
		return false
	}
	if !compactPath && !account.IsOpenAIResponsesFlattenNamespacesEnabled() {
		return false
	}
	if transport == OpenAIUpstreamTransportResponsesWebsocketV2 && !passthroughEnabled {
		return false
	}
	return true
}

// shouldStripOpenAIResponsesInputNamespaces removes residual input item
// namespaces for OpenAI OAuth and API Key HTTP forwarding. Native WSv2 keeps
// namespaces because that protocol supports them and does not restore payloads.
func shouldStripOpenAIResponsesInputNamespaces(account *Account, transport OpenAIUpstreamTransport, passthroughEnabled bool) bool {
	if account == nil || (!account.IsOpenAIOAuthLike() && !account.IsOpenAIApiKey()) {
		return false
	}
	if transport == OpenAIUpstreamTransportResponsesWebsocketV2 && !passthroughEnabled {
		return false
	}
	return true
}

// shouldKeepOpenAIResponsesToolCallNamespaces 判定清理 input 残留 namespace 时是否
// 保留工具调用项上的 namespace。
//
// 上游对这个字段有两套互斥要求，判定按「出口 + 端点」而非工具声明内容：
//   - /backend-api/codex/responses 会按 namespace 解析历史调用，缺字段直接 400
//     `Missing namespace for function_call '...'. Round-trip the model's
//     function_call item with its namespace field included.`（issue #4761 回帖），
//     故 OAuth 非 compact 请求必须保留。
//   - compact 端点的 schema 不含该字段，携带即 400 `Unknown parameter:
//     input[N].namespace`（issue #4761 正文），故 compact 一律清理。
//   - API Key 原生 Responses 保留调用/函数结果的 namespace。历史调用的工具
//     不一定仍在本轮 tools 声明中；声明缺席不能证明该身份字段可删除。
//   - 摊平只清理实际映射的调用及其唯一匹配的结果；保留的声明、未映射历史
//     和未知类型仍需携带原来的 namespace。
func shouldKeepOpenAIResponsesToolCallNamespaces(
	account *Account,
	transport OpenAIUpstreamTransport,
	passthroughEnabled bool,
	compactPath bool,
	body []byte,
) bool {
	if account == nil {
		return false
	}
	if compactPath {
		return false
	}
	if account.IsOpenAIApiKey() {
		return true
	}
	if !account.IsOpenAIOAuthLike() {
		return false
	}
	return true
}

func hasOpenAIResponsesNamespaceToolDeclaration(body []byte) bool {
	hasNamespaceTool := func(tools gjson.Result) bool {
		if !tools.IsArray() {
			return false
		}
		found := false
		tools.ForEach(func(_, tool gjson.Result) bool {
			if strings.EqualFold(strings.TrimSpace(tool.Get("type").String()), "namespace") {
				found = true
				return false
			}
			return true
		})
		return found
	}

	// 与 stripOpenAIResponsesInputNamespaces 同理：input 可能很大，用零拷贝视图取值。
	root := parseRawJSONView(body)
	if hasNamespaceTool(root.Get("tools")) {
		return true
	}

	// Responses Lite moves private namespace declarations out of top-level
	// tools and into an input.additional_tools carrier. API-key requests are
	// intentionally not rewritten by normalizeOpenAIResponsesLiteTools, so the
	// declaration can arrive here only in this form.
	input := root.Get("input")
	if !input.IsArray() {
		return false
	}
	found := false
	input.ForEach(func(_, item gjson.Result) bool {
		if !strings.EqualFold(strings.TrimSpace(item.Get("type").String()), "additional_tools") {
			return true
		}
		if hasNamespaceTool(item.Get("tools")) {
			found = true
			return false
		}
		return true
	})
	return found
}

// openAIResponsesToolCallItemTypes keeps the existing targeted namespace-retry
// allowlist. Native FunctionCallOutput also carries namespace, but preserving
// its identity does not expand the retry allowlist for deleting that field.
var openAIResponsesToolCallItemTypes = map[string]bool{
	"function_call":    true,
	"tool_call":        true,
	"custom_tool_call": true,
	"mcp_tool_call":    true,
}

// shouldKeepOpenAIResponsesExternalMessageNamespaces 判定清理 input 残留 namespace 时
// 是否保留 Codex ExternalMessage（无 call_id、带 name 与 namespace 的 function_call_output）
// 上的 namespace。
//
// Codex 0.167+ 使用此类 standalone function_call_output 传递外部上下文（如 agent.*、
// codex_app.automation_update 等）。非 compact 且未开启摊平的 OAuth / API Key 转发
// 若把该字段剥离，兼容 Codex 协议的上游会将其误判为 "named result without namespace"
// 并直接 400；而标准 Responses API 本身同样会拒绝无 call_id 的 function_call_output，
// 因此在非 compact、非摊平路径上保留该字段不会增加回归风险。
func shouldKeepOpenAIResponsesExternalMessageNamespaces(
	account *Account,
	transport OpenAIUpstreamTransport,
	passthroughEnabled bool,
	compactPath bool,
) bool {
	if account == nil || compactPath {
		return false
	}
	if account.IsOpenAIApiKey() {
		return true
	}
	if !account.IsOpenAIOAuthLike() {
		return false
	}
	return !shouldFlattenOpenAIResponsesNamespaces(account, transport, passthroughEnabled, compactPath)
}

func isOpenAIResponsesToolCallItemType(itemType string) bool {
	return openAIResponsesToolCallItemTypes[strings.ToLower(strings.TrimSpace(itemType))]
}

func isOpenAIResponsesNamespaceContextItemType(itemType string) bool {
	// An unfamiliar item may carry native tool identity. Only known passive
	// families authorize proactive cleanup; declining replay is not permission
	// to delete an unknown family's fields. Compact still strips unconditionally.
	return !isCodexKnownNonToolCallItemType(strings.ToLower(strings.TrimSpace(itemType)))
}

// isCodexExternalMessageOutputItem 识别 Codex ExternalMessage 形态的 standalone
// function_call_output（缺失或空白 call_id，且同时带有非空字符串 name 与 namespace）。
// 单次遍历 item 同时校验重复键：任意关键字段（type/call_id/name/namespace）重复或类型非字符串
// 一律返回 false，避免 gjson 首键语义与上游尾键语义不一致导致走私。
func isCodexExternalMessageOutputItem(item gjson.Result) bool {
	if !item.IsObject() {
		return false
	}
	var (
		typeCount, callIDCount, nameCount, nsCount int
		validType, validName, validNS              bool
		invalidCallID                              bool
	)
	item.ForEach(func(key, val gjson.Result) bool {
		switch key.String() {
		case "type":
			typeCount++
			if typeCount > 1 || val.Type != gjson.String {
				return false
			}
			validType = strings.EqualFold(strings.TrimSpace(val.String()), "function_call_output")
		case "call_id":
			callIDCount++
			if callIDCount > 1 || val.Type != gjson.String || strings.TrimSpace(val.String()) != "" {
				invalidCallID = true
				return false
			}
		case "name":
			nameCount++
			if nameCount > 1 || val.Type != gjson.String {
				return false
			}
			validName = strings.TrimSpace(val.String()) != ""
		case "namespace":
			nsCount++
			if nsCount > 1 || val.Type != gjson.String {
				return false
			}
			validNS = strings.TrimSpace(val.String()) != ""
		}
		return true
	})
	return typeCount == 1 && validType &&
		callIDCount <= 1 && !invalidCallID &&
		nameCount == 1 && validName &&
		nsCount == 1 && validNS
}

func flattenOpenAIResponsesNamespaces(c *gin.Context, body []byte) ([]byte, error) {
	if !bytes.Contains(body, openAIResponsesNamespaceFieldBytes) {
		return body, nil
	}
	var requestBody map[string]any
	if err := decodeOpenAIJSONUseNumber(body, &requestBody); err != nil {
		return body, fmt.Errorf("decode OpenAI namespace body: %w", err)
	}
	if err := validateOpenAINamespaceFlattenContract(requestBody); err != nil {
		return body, err
	}
	names, changed, err := apicompat.FlattenResponsesNamespacesExcept(requestBody, map[string]bool{"image_gen": true})
	if err != nil {
		return body, err
	}
	if !changed {
		return body, nil
	}
	rewriteOpenAIResponsesFlattenedOutputs(body, requestBody, names)
	rebuilt, err := marshalOpenAIUpstreamJSON(requestBody)
	if err != nil {
		return body, fmt.Errorf("encode OpenAI namespace body: %w", err)
	}
	setOpenAIResponsesNamespaceNames(c, names)
	return restoreOpenAIUpstreamJSONTopLevelOrder(body, rebuilt), nil
}

// rewriteOpenAIResponsesFlattenedOutputs follows only a unique inline call that
// the namespace converter actually rewrote. A declaration alone cannot prove
// the identity of an output whose call belongs to opaque earlier context.
func rewriteOpenAIResponsesFlattenedOutputs(original []byte, body map[string]any, names map[string]apicompat.ResponsesNamespaceName) {
	originalInput := gjson.GetBytes(original, "input")
	input, ok := body["input"].([]any)
	if !ok || !originalInput.IsArray() || len(names) == 0 {
		return
	}
	type mappedCall struct {
		namespace string
		name      string
		flatName  string
		index     int
	}
	calls := make(map[string]mappedCall)
	counts := make(map[string]int)
	originalInput.ForEach(func(index, item gjson.Result) bool {
		callID := item.Get("call_id")
		if !item.IsObject() || callID.Type != gjson.String || callID.String() == "" || item.Get("type").String() == "function_call_output" {
			return true
		}
		id := callID.String()
		counts[id]++
		i := int(index.Int())
		if item.Get("type").String() != "function_call" || i < 0 || i >= len(input) {
			return true
		}
		rewritten, ok := input[i].(map[string]any)
		if !ok {
			return true
		}
		flat, _ := rewritten["name"].(string)
		identity, mapped := names[flat]
		_, stillNamespaced := rewritten["namespace"]
		if !mapped || stillNamespaced || item.Get("namespace").Type != gjson.String || item.Get("name").Type != gjson.String ||
			identity.Namespace != item.Get("namespace").String() || identity.Name != item.Get("name").String() {
			return true
		}
		calls[id] = mappedCall{namespace: identity.Namespace, name: identity.Name, flatName: flat, index: i}
		return true
	})
	for i, raw := range input {
		item, ok := raw.(map[string]any)
		if !ok || item["type"] != "function_call_output" {
			continue
		}
		callID, _ := item["call_id"].(string)
		call, mapped := calls[callID]
		rawNamespace, namespaceExists := item["namespace"]
		namespace, namespaceOK := rawNamespace.(string)
		if !mapped || counts[callID] != 1 || call.index >= i || (namespaceExists && (!namespaceOK || namespace != call.namespace)) {
			continue
		}
		if rawName, exists := item["name"]; exists {
			name, ok := rawName.(string)
			if !ok || name != call.name {
				continue
			}
			item["name"] = call.flatName
		}
		delete(item, "namespace")
	}
}

// FlattenResponsesNamespacesExcept handles function children. A native custom
// child has a different input/output contract, so it must never disappear as a
// side effect of flattening another function. Excluded namespaces stay native.
func validateOpenAINamespaceFlattenContract(body map[string]any) error {
	tools, _ := body["tools"].([]any)
	willFlatten := false
	var ambiguous *apicompat.RequestContractError
	var unsupported *apicompat.RequestContractError
	for index, raw := range tools {
		tool, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		toolType, _ := tool["type"].(string)
		if strings.TrimSpace(toolType) != "namespace" {
			continue
		}
		name, _ := tool["name"].(string)
		name = strings.TrimSpace(name)
		if name == "" || name == "image_gen" {
			continue
		}
		children, _ := tool["tools"].([]any)
		alternate, _ := tool["children"].([]any)
		if len(children) > 0 && len(alternate) > 0 && ambiguous == nil {
			ambiguous = &apicompat.RequestContractError{Param: fmt.Sprintf("tools[%d]", index), Message: "A namespace cannot be flattened with both nonempty tools and children declarations"}
		}
		field := "tools"
		if len(children) == 0 {
			children, field = alternate, "children"
		}
		for childIndex, rawChild := range children {
			child, ok := rawChild.(map[string]any)
			childType, _ := child["type"].(string)
			if ok && strings.TrimSpace(childType) == "function" {
				childName, _ := child["name"].(string)
				willFlatten = willFlatten || strings.TrimSpace(childName) != ""
				continue
			}
			if unsupported == nil {
				unsupported = &apicompat.RequestContractError{Param: fmt.Sprintf("tools[%d].%s[%d].type", index, field, childIndex), Message: "Namespace flattening cannot preserve this explicit tool type; disable namespace flattening to retain the native declaration"}
			}
		}
	}
	if willFlatten && ambiguous != nil {
		return ambiguous
	}
	if willFlatten && unsupported != nil {
		return unsupported
	}
	return nil
}

type openAIResponsesInputNamespaceStripOptions struct {
	keepToolCallNamespaces        bool
	keepExternalMessageNamespaces bool
}

// stripOpenAIResponsesInputNamespaces removes namespace only from direct input
// array items. Namespace declarations and nested namespace fields are left
// untouched. Rebuilding the input array once keeps this linear for long
// histories and avoids decoding JSON numbers through float64.
//
// 读取走 parseRawJSONView（零拷贝 string 视图）而不是 gjson.GetBytes：后者会把
// input 数组物化成一份拷贝，而这个函数在 Codex 流量上几乎每个请求都会进来
// （tools 里就有 namespace 声明，入口预检查必然放行），未改动时那份拷贝纯属浪费。
//
// keepToolCallNamespaces 保留工具调用项（function_call / custom_tool_call 等）上的
// namespace，让 Codex 调用能按上游要求原样回传；判定见
// shouldKeepOpenAIResponsesToolCallNamespaces。
func stripOpenAIResponsesInputNamespaces(body []byte, keepToolCallNamespaces bool) ([]byte, error) {
	return stripOpenAIResponsesInputNamespacesWithOptions(body, openAIResponsesInputNamespaceStripOptions{
		keepToolCallNamespaces: keepToolCallNamespaces,
	})
}

func stripOpenAIResponsesInputNamespacesWithOptions(body []byte, opts openAIResponsesInputNamespaceStripOptions) ([]byte, error) {
	if !bytes.Contains(body, openAIResponsesNamespaceFieldBytes) {
		return body, nil
	}
	input := parseRawJSONView(body).Get("input")
	if !input.IsArray() {
		return body, nil
	}
	// inputStart/inputEnd 是 input 数组在 body 里的字节区间。
	inputStart := input.Index
	inputEnd := inputStart + len(input.Raw)

	// 输出缓冲只在首次真正改写时分配，容量按整个 body 预留，prefix + 改写后的数组 +
	// suffix 一次写完，不再额外走一遍 sjson.SetRawBytes（那会再拷一份完整 body）。
	var out []byte
	// Offsets below are relative to input.Raw, not the full request body.
	copyFrom := 0
	var stripErr error
	input.ForEach(func(_, item gjson.Result) bool {
		if !item.IsObject() || !item.Get("namespace").Exists() {
			return true
		}
		// Native tool identities are independent of standalone Codex messages.
		// A result with no call_id cannot establish a paired tool identity.
		kind := strings.ToLower(strings.TrimSpace(item.Get("type").String()))
		if kind == "function_call_output" && (item.Get("call_id").Type != gjson.String || strings.TrimSpace(item.Get("call_id").Str) == "") {
			if opts.keepExternalMessageNamespaces && isCodexExternalMessageOutputItem(item) {
				return true
			}
		} else if opts.keepToolCallNamespaces && isOpenAIResponsesNamespaceContextItemType(kind) {
			return true
		}
		itemBody, err := sjson.Delete(item.Raw, "namespace")
		if err != nil {
			stripErr = err
			return false
		}
		if out == nil {
			out = make([]byte, 0, len(body))
			out = append(out, body[:inputStart]...)
		}
		itemStart := item.Index - input.Index
		out = append(out, input.Raw[copyFrom:itemStart]...)
		out = append(out, itemBody...)
		copyFrom = itemStart + len(item.Raw)
		return true
	})
	if stripErr != nil {
		return body, fmt.Errorf("delete OpenAI input namespace: %w", stripErr)
	}
	if out == nil {
		return body, nil
	}
	out = append(out, input.Raw[copyFrom:]...)
	out = append(out, body[inputEnd:]...)
	return out, nil
}

func setOpenAIResponsesNamespaceNames(c *gin.Context, names map[string]apicompat.ResponsesNamespaceName) {
	if c != nil && len(names) > 0 {
		c.Set(openAIResponsesNamespaceNamesContextKey, names)
	}
}

// clearOpenAIResponsesNamespaceNames 清除上一次尝试登记的摊平名映射。handler 的
// failover 会在同一个 *gin.Context 上重试下一个账号，映射不清会让保留 namespace 的
// 账号拿着上一个账号的摊平名做回程还原。
func clearOpenAIResponsesNamespaceNames(c *gin.Context) {
	if c == nil {
		return
	}
	if _, exists := c.Get(openAIResponsesNamespaceNamesContextKey); exists {
		c.Set(openAIResponsesNamespaceNamesContextKey, map[string]apicompat.ResponsesNamespaceName(nil))
	}
}

func openAIResponsesNamespaceNames(c *gin.Context) map[string]apicompat.ResponsesNamespaceName {
	if c == nil {
		return nil
	}
	value, ok := c.Get(openAIResponsesNamespaceNamesContextKey)
	if !ok {
		return nil
	}
	names, _ := value.(map[string]apicompat.ResponsesNamespaceName)
	return names
}

func restoreOpenAIResponsesNamespacePayload(c *gin.Context, payload []byte) ([]byte, error) {
	names := openAIResponsesNamespaceNames(c)
	if len(names) == 0 || !json.Valid(payload) {
		return payload, nil
	}
	restored, changed, err := apicompat.RestoreResponsesNamespaceCalls(payload, names)
	if err != nil {
		return payload, err
	}
	if changed {
		return restored, nil
	}
	return payload, nil
}
