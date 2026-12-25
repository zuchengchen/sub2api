package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"unsafe"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

func validateOpenAIWSBearerToken(account *Account, token string) error {
	if account == nil {
		return errors.New("account is nil")
	}
	if strings.TrimSpace(token) == "" && !account.IsOpenAIAgentIdentity() {
		return errors.New("token is empty")
	}
	return nil
}

func (s *OpenAIGatewayService) buildOpenAIResponsesWSURL(account *Account) (string, error) {
	if account == nil {
		return "", errors.New("account is nil")
	}
	var targetURL string
	switch account.Type {
	case AccountTypeOAuth:
		targetURL = chatgptCodexURL
	case AccountTypeSetupToken:
		if account.IsOpenAIOAuthLike() {
			targetURL = chatgptCodexURL
		} else {
			targetURL = openaiPlatformAPIURL
		}
	case AccountTypeAPIKey:
		baseURL := account.GetOpenAIBaseURL()
		if account.UsesNativeCNResponses() && account.IsAdaptiveAPIProtocol() {
			baseURL = account.GetCNProtocolBaseURL(APIProtocolResponses)
		}
		if baseURL == "" {
			targetURL = openaiPlatformAPIURL
		} else {
			validatedURL, err := s.validateUpstreamBaseURL(baseURL)
			if err != nil {
				return "", err
			}
			targetURL = buildOpenAIResponsesURLForPlatform(account.Platform, validatedURL)
		}
	default:
		targetURL = openaiPlatformAPIURL
	}

	parsed, err := url.Parse(strings.TrimSpace(targetURL))
	if err != nil {
		return "", fmt.Errorf("invalid target url: %w", err)
	}
	switch strings.ToLower(parsed.Scheme) {
	case "https":
		parsed.Scheme = "wss"
	case "http":
		parsed.Scheme = "ws"
	case "wss", "ws":
		// 保持不变
	default:
		return "", fmt.Errorf("unsupported scheme for ws: %s", parsed.Scheme)
	}
	return parsed.String(), nil
}

func (s *OpenAIGatewayService) buildOpenAIWSHeaders(
	ctx context.Context,
	c *gin.Context,
	account *Account,
	token string,
	decision OpenAIWSProtocolDecision,
	isCodexCLI bool,
	turnState string,
	turnMetadata string,
	promptCacheKey string,
	routingModel string,
	routingServiceTier string,
) (http.Header, openAIWSSessionHeaderResolution, error) {
	headers := make(http.Header)
	if account == nil || !account.IsOpenAIAgentIdentity() {
		headers.Set("authorization", "Bearer "+token)
	}

	sessionResolution := resolveOpenAIWSSessionHeaders(c, promptCacheKey)
	if c != nil && c.Request != nil {
		// accept-language 不透传：官方 Codex WS 握手不发该头（reqwest 不写它），
		// projectCodexOutboundHeaders 的收口也会删掉它；这里从源头就不再引入。
		for _, value := range c.Request.Header.Values("x-codex-beta-features") {
			if value = strings.TrimSpace(value); value != "" {
				headers.Add("x-codex-beta-features", value)
			}
		}
		for _, name := range [...]string{
			"x-codex-window-id",
			"x-codex-installation-id",
			"session-id",
			"thread-id",
			"x-client-request-id",
		} {
			if value := c.Request.Header.Get(name); strings.TrimSpace(value) != "" {
				headers.Set(name, value)
			}
		}
		if account != nil && account.UsesOpenAICodexProtocol() {
			for _, name := range [...]string{"x-codex-parent-thread-id", "x-openai-subagent", "x-openai-memgen-request", "x-responsesapi-include-timing-metrics"} {
				if value := strings.TrimSpace(c.Request.Header.Get(name)); value != "" {
					headers.Set(name, value)
				}
			}
		}
	}
	// 真实 Codex 的 WS 握手同样携带会话级 x-codex-beta-features
	// （client.rs build_websocket_headers 复用 build_responses_headers），
	// 客户端未声明时补成默认形态，与 HTTP 出站保持一致。放在客户端头拷贝
	// 之外：该头是账号/会话级属性，不依赖入站请求是否存在，也避免预热与
	// 实际请求因头差异落进不同的连接池兼容分桶。
	applyOpenAICodexBetaFeatures(c, account, headers)
	// OAuth 账号：将 apiKeyID 混入 session 标识符，防止跨用户会话碰撞。
	if account != nil && account.UsesOpenAICodexProtocol() {
		apiKeyID := getAPIKeyIDFromContext(c)
		if sessionResolution.SessionID != "" {
			headers.Set("session_id", isolateOpenAIUpstreamSessionID(apiKeyID, codexAccountIdentitySource(c, account), sessionResolution.SessionID))
		}
		if sessionResolution.ConversationID != "" {
			headers.Set("conversation_id", isolateOpenAIUpstreamSessionID(apiKeyID, codexAccountIdentitySource(c, account), sessionResolution.ConversationID))
		}
	} else {
		if sessionResolution.SessionID != "" {
			headers.Set("session_id", sessionResolution.SessionID)
		}
		if sessionResolution.ConversationID != "" {
			headers.Set("conversation_id", sessionResolution.ConversationID)
		}
	}
	if state := strings.TrimSpace(turnState); state != "" && !s.openAICodexTurnStateHasDifferentOwner(c, account, state) {
		headers.Set(openAIWSTurnStateHeader, state)
	}
	cookieWS := s.openAICookieWSEnabledForModel(account, routingModel)
	if !cookieWS {
		copyCodexResponseExclusions(c, account, headers)
		if err := s.applyOpenAICodexTicketForRequest(ctx, c, account, routingModel, headers); err != nil {
			return nil, sessionResolution, err
		}
	}
	if metadata := strings.TrimSpace(turnMetadata); metadata != "" {
		headers.Set(openAIWSTurnMetadataHeader, metadata)
	}
	applyCodexAccountIdentityHeaders(headers, codexAccountIdentitySource(c, account), getAPIKeyIDFromContext(c))
	// 官方握手只发连字符 session-id / thread-id（headers.rs:5-11）。客户端没带
	// session-id 时，上面按 prompt_cache_key 派生的隔离值只落在了官方不发的
	// session_id 上；线序收口删除该头后会同时丢掉多用户隔离。这里把同一份隔离
	// 值复制到官方字段（不做二次 namespace 变换，避免与帧内 client_metadata
	// 的单次作用域不一致），再交给后面的收口删除非官方名。
	if account != nil && account.UsesOpenAICodexProtocol() && strings.TrimSpace(headers.Get("session-id")) == "" {
		if isolated := strings.TrimSpace(headers.Get("session_id")); isolated != "" {
			headers.Set("session-id", canonicalCodexSessionHeaderValue(isolated))
		}
	}
	s.applyCodexWSHandshakeIdentity(c, account, routingModel, headers)
	applyCodexFingerprintConvergenceHeaders(c, codexAccountIdentitySource(c, account), headers)
	applyCodexDeviceWireProfile(c, account, headers, true)

	if account != nil && account.UsesOpenAICodexProtocol() {
		if err := resolveAndSetOpenAIChatGPTAccountHeaders(ctx, s.accountRepo, headers, account); err != nil {
			return nil, sessionResolution, fmt.Errorf("resolve chatgpt account headers: %w", err)
		}
		headers.Set("originator", resolveOpenAIUpstreamOriginator(c, isCodexCLI))
	}

	betaValue := openAIWSBetaV2Value
	// Official Codex currently uses the V2 Responses WebSocket contract for
	// ChatGPT OAuth/SetupToken accounts. Keep API-key compatibility transports
	// on their negotiated beta value, but never downgrade the Codex lane.
	if (account == nil || !account.UsesOpenAICodexProtocol()) && decision.Transport == OpenAIUpstreamTransportResponsesWebsocket {
		betaValue = openAIWSBetaV1Value
	}
	headers.Set("OpenAI-Beta", betaValue)

	customUA := ""
	if account != nil {
		customUA = account.GetOpenAIUserAgent()
	}
	if strings.TrimSpace(customUA) != "" {
		headers.Set("user-agent", customUA)
	} else if c != nil {
		if ua := strings.TrimSpace(c.GetHeader("User-Agent")); ua != "" {
			headers.Set("user-agent", ua)
		}
	}
	if s != nil && s.cfg != nil && s.cfg.Gateway.ForceCodexCLI {
		headers.Set("user-agent", CodexCanonicalUserAgent())
	}
	// 终态收口：WS 握手与 HTTP 出站共用同一套身份语义，账号级自定义 UA 同样作为
	// 管理员显式配置传入（上面写进 headers 的值只在强制统一被关闭时才参与配对）。
	if account != nil && account.UsesOpenAICodexProtocol() {
		enforceAccountCodexIdentityHeaders(headers, s.codexIdentityOverrideUA(account), account)
		s.applyCodexSessionIdentity(c, account, nil, headers)
		restoreOpenAICodexTicketIdentity(c, headers)
	}

	// 账号级请求头覆写（仅 openai api_key 账号启用时生效；OAuth 路径 no-op）。
	// 覆盖所有 WS 模式（ctx_pool/dedicated/passthrough）的握手头。
	// 握手头是连接级的：按连接作用域解析变量（不含 request_id），连接池再按
	// 上报身份分桶（见 normalizeOpenAIWSHandshakeCompatibility）。
	account.ApplyHeaderOverrides(withHeaderOverrideConnectionScope(ctx), headers)
	setOpenAICodexRoutingHint(headers, account, routingModel, routingServiceTier)
	if cookieWS {
		// Preserve the complete identity that obtained the HTTP Cookie. This
		// must run after account, client and fingerprint identity overrides.
		if err := s.applySelectedOpenAICookieWSHeaders(ctx, account, routingModel, headers); err != nil {
			return nil, sessionResolution, openAICookieWSUnavailableFailover(err)
		}
		// The validated HTTP identity and Kit WS handshake do not carry the
		// synthetic legacy beta-feature header.
		headers.Del("x-codex-beta-features")
	}
	logOpenAIRoutingDiagnostics(
		ctx,
		account,
		string(decision.Transport),
		routingModel,
		routingServiceTier,
		strings.TrimSpace(headers.Get(openAICodexRoutingHintHeader)) != "",
		"soft_routing_hint",
	)

	// WS 握手线序收口：官方握手集 = build_responses_headers + originator +
	// x-client-request-id + session-id/thread-id + 兼容头 + routing hint +
	// OpenAI-Beta (core/src/client.rs:1304-1337). Provider/auth/default headers
	// are merged separately, including version and account authentication.
	// Legacy underscore IDs, installation-id and accept-language are stripped;
	// OpenAI-Beta and x-client-request-id remain on the WS lane.
	//
	// 注意：这只是本函数输出的第一道收口。三条 WS 通道（v2 forwarder、
	// v2 passthrough adapter、ingress）在拿到头之后还会调用
	// normalizeCodexRequestMetadata*，按旧习惯把 session_id /
	// x-codex-installation-id 写回来（legacy compact 依赖它们，源头不能删），
	// 所以那些通道在归一化之后必须再执行一次同一收口——终态线序以最后一步为准。
	if account != nil && account.UsesOpenAICodexProtocol() {
		// Native passthrough and pooled dials share this final handshake
		// projection. Keep lineage in each create frame, never in the upgrade.
		if raw := headers.Get(openAIWSTurnMetadataHeader); raw != "" && s.pinnedCodexMetadata(account, headers) {
			projected, err := codexTurnMetadataHeaderJSON([]byte(raw), true)
			if err != nil {
				return nil, sessionResolution, fmt.Errorf("project Codex WS turn metadata: %w", err)
			}
			headers.Set(openAIWSTurnMetadataHeader, string(projected))
		}
		projectCodexOutboundHeaders(headers, true)
	}

	return headers, sessionResolution, nil
}

func (s *OpenAIGatewayService) buildOpenAIWSCreatePayload(reqBody map[string]any, account *Account) map[string]any {
	// OpenAI WS Mode 协议：response.create 字段与 HTTP /responses 基本一致。
	// 保留 stream 字段（与 Codex CLI 一致），仅移除 background。
	payload := make(map[string]any, len(reqBody)+1)
	for k, v := range reqBody {
		payload[k] = v
	}

	delete(payload, "background")
	if _, exists := payload["stream"]; !exists {
		payload["stream"] = true
	}
	payload["type"] = "response.create"

	// OAuth 默认保持 store=false，避免误依赖服务端历史。
	if account != nil && account.UsesOpenAICodexProtocol() && !s.isOpenAIWSStoreRecoveryAllowed(account) {
		payload["store"] = false
	}
	// 官方 Codex 的 WS 帧（ResponseCreateWsRequest，codex-rs/codex-api/src/common.rs）
	// 没有 instructions 字段：系统提示在官方客户端由 prompt 装配为 input 首位的
	// developer message。把顶层 instructions 下沉成同形态 item，既保住语义（官方
	// 也靠这条 input 路径下达 instructions），又避免多出一个官方帧里不存在的尾字段。
	// item 形态对齐基线抓包：internal_chat_message_metadata_passthrough 只带
	// content_item_kinds=model.base_instructions。
	if account != nil && account.UsesOpenAICodexProtocol() {
		prependCodexWSInstructionsItem(payload)
	}
	return payload
}

// prependCodexWSInstructionsItem 把顶层 instructions 转成首位 developer message
// 并从顶层删除。非字符串 instructions、或 input 不是消息数组形态时不改写——保持
// 客户端原始意图透传，避免吞掉无法保真的请求结构。
func prependCodexWSInstructionsItem(payload map[string]any) {
	instructions, ok := payload["instructions"].(string)
	if !ok || strings.TrimSpace(instructions) == "" {
		return
	}
	// item 必须按官方 serde 声明序（type,id,role,content,metadata）逐字节构造：
	// map 序列化会字典化键序，与基线 item 的字段序不符。RawMessage 挂在
	// []any input 首位时 writer 原样透传。id 按内容确定性派生而非随机：
	// 同一 instructions 在相邻请求里生成同一逻辑 item，delta 链的前缀哈希
	// 才能稳定命中（官方客户端在 prompt 装配期生成并复用该 item id）。
	var item bytes.Buffer
	item.WriteString(`{"type":"message","id":`)                                                                             //nolint:errcheck // bytes.Buffer 写入不会失败
	item.WriteString(strconv.Quote(codexWSInstructionsItemID(instructions)))                                                //nolint:errcheck // bytes.Buffer 写入不会失败
	item.WriteString(`,"role":"developer","content":[{"type":"input_text","text":`)                                         //nolint:errcheck // bytes.Buffer 写入不会失败
	item.WriteString(strconv.Quote(instructions))                                                                           //nolint:errcheck // bytes.Buffer 写入不会失败
	item.WriteString(`}],"internal_chat_message_metadata_passthrough":{"content_item_kinds":["model.base_instructions"]}}`) //nolint:errcheck // bytes.Buffer 写入不会失败
	raw := json.RawMessage(item.Bytes())
	switch input := payload["input"].(type) {
	case []any:
		payload["input"] = append([]any{raw}, input...)
	case []json.RawMessage:
		payload["input"] = append([]json.RawMessage{raw}, input...)
	case nil:
		payload["input"] = []any{raw}
	default:
		return // 字符串等其它 input 形态不规整，顶层 instructions 原样透传
	}
	delete(payload, "instructions")
}

// codexInputCarriesBaseInstructions reports whether the request already
// carries Codex base instructions as an input item (the shape Codex ≥ 0.162
// sends instead of top-level instructions): a developer message whose
// internal_chat_message_metadata_passthrough.content_item_kinds contains
// "model.base_instructions".
func codexInputCarriesBaseInstructions(body []byte) bool {
	found := false
	gjson.GetBytes(body, "input").ForEach(func(_, item gjson.Result) bool {
		if item.Get("role").String() != "developer" {
			return true
		}
		item.Get("internal_chat_message_metadata_passthrough.content_item_kinds").ForEach(func(_, kind gjson.Result) bool {
			if kind.String() == "model.base_instructions" {
				found = true
				return false
			}
			return true
		})
		return !found
	})
	return found
}

// codexInputLeadsWithDeveloperMessage reports whether input[0] is a developer
// message, which is where Codex >= 0.162 places its base prompt.
func codexInputLeadsWithDeveloperMessage(body []byte) bool {
	first := gjson.GetBytes(body, "input.0")
	return first.IsObject() && first.Get("role").String() == "developer" &&
		first.Get("type").String() != "additional_tools"
}

// codexInputMapCarriesBaseInstructions is codexInputCarriesBaseInstructions
// for a decoded body.
func codexInputMapCarriesBaseInstructions(reqBody map[string]any) bool {
	input, ok := reqBody["input"].([]any)
	if !ok {
		return false
	}
	for _, raw := range input {
		var item map[string]any
		switch v := raw.(type) {
		case map[string]any:
			item = v
		case json.RawMessage:
			if err := json.Unmarshal(v, &item); err != nil {
				continue
			}
		default:
			continue
		}
		if item["role"] != "developer" {
			continue
		}
		meta, _ := item["internal_chat_message_metadata_passthrough"].(map[string]any)
		kinds, _ := meta["content_item_kinds"].([]any)
		for _, k := range kinds {
			if k == "model.base_instructions" {
				return true
			}
		}
	}
	return false
}

// codexWSInstructionsItemID 按 instructions 内容派生确定性 msg_ id：
// sha256 前 16 字节格式化为 uuid v5 形态（版本/变体位与官方 uuid 形状一致）。
func codexWSInstructionsItemID(instructions string) string {
	sum := sha256.Sum256([]byte(instructions))
	sum[6] = (sum[6] & 0x0f) | 0x50 // version 5
	sum[8] = (sum[8] & 0x3f) | 0x80 // variant 10
	return "msg_" + fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
		sum[0:4], sum[4:6], sum[6:8], sum[8:10], sum[10:16])
}

func setOpenAIWSTurnMetadata(payload map[string]any, turnMetadata string) {
	if len(payload) == 0 {
		return
	}
	metadata := strings.TrimSpace(turnMetadata)
	if metadata == "" {
		return
	}

	switch existing := payload["client_metadata"].(type) {
	case map[string]any:
		existing[openAIWSTurnMetadataHeader] = metadata
		payload["client_metadata"] = existing
	case map[string]string:
		next := make(map[string]any, len(existing)+1)
		for k, v := range existing {
			next[k] = v
		}
		next[openAIWSTurnMetadataHeader] = metadata
		payload["client_metadata"] = next
	default:
		payload["client_metadata"] = map[string]any{
			openAIWSTurnMetadataHeader: metadata,
		}
	}
}

func setOpenAIWSWindowIDMetadata(payload map[string]any, windowID string) {
	if len(payload) == 0 {
		return
	}
	id := strings.TrimSpace(windowID)
	if id == "" {
		return
	}
	switch existing := payload["client_metadata"].(type) {
	case map[string]any:
		existing["x-codex-window-id"] = id
		payload["client_metadata"] = existing
	case map[string]string:
		next := make(map[string]any, len(existing)+1)
		for k, v := range existing {
			next[k] = v
		}
		next["x-codex-window-id"] = id
		payload["client_metadata"] = next
	default:
		payload["client_metadata"] = map[string]any{
			"x-codex-window-id": id,
		}
	}
}

func (s *OpenAIGatewayService) isOpenAIWSStoreRecoveryAllowed(account *Account) bool {
	if account != nil && account.IsOpenAIWSAllowStoreRecoveryEnabled() {
		return true
	}
	if s != nil && s.cfg != nil && s.cfg.Gateway.OpenAIWS.AllowStoreRecovery {
		return true
	}
	return false
}

func (s *OpenAIGatewayService) isOpenAIWSStoreDisabledInRequest(reqBody map[string]any, account *Account) bool {
	if account != nil && account.UsesOpenAICodexProtocol() && !s.isOpenAIWSStoreRecoveryAllowed(account) {
		return true
	}
	if len(reqBody) == 0 {
		return false
	}
	rawStore, ok := reqBody["store"]
	if !ok {
		return false
	}
	storeEnabled, ok := rawStore.(bool)
	if !ok {
		return false
	}
	return !storeEnabled
}

func (s *OpenAIGatewayService) isOpenAIWSStoreDisabledInRequestRaw(reqBody []byte, account *Account) bool {
	if account != nil && account.UsesOpenAICodexProtocol() && !s.isOpenAIWSStoreRecoveryAllowed(account) {
		return true
	}
	if len(reqBody) == 0 {
		return false
	}
	storeValue := gjson.GetBytes(reqBody, "store")
	if !storeValue.Exists() {
		return false
	}
	if storeValue.Type != gjson.True && storeValue.Type != gjson.False {
		return false
	}
	return !storeValue.Bool()
}

func (s *OpenAIGatewayService) openAIWSStoreDisabledConnMode() string {
	if s == nil || s.cfg == nil {
		return openAIWSStoreDisabledConnModeStrict
	}
	mode := strings.ToLower(strings.TrimSpace(s.cfg.Gateway.OpenAIWS.StoreDisabledConnMode))
	switch mode {
	case openAIWSStoreDisabledConnModeStrict, openAIWSStoreDisabledConnModeAdaptive, openAIWSStoreDisabledConnModeOff:
		return mode
	case "":
		// 兼容旧配置：仅配置了布尔开关时按旧语义推导。
		if s.cfg.Gateway.OpenAIWS.StoreDisabledForceNewConn {
			return openAIWSStoreDisabledConnModeStrict
		}
		return openAIWSStoreDisabledConnModeOff
	default:
		return openAIWSStoreDisabledConnModeStrict
	}
}

func shouldForceNewConnOnStoreDisabled(mode, lastFailureReason string) bool {
	switch mode {
	case openAIWSStoreDisabledConnModeOff:
		return false
	case openAIWSStoreDisabledConnModeAdaptive:
		reason := strings.TrimPrefix(strings.TrimSpace(lastFailureReason), "prewarm_")
		switch reason {
		case "policy_violation", "message_too_big", "auth_failed", openAIWSUpstreamForbiddenReason, "write_request", "write":
			return true
		default:
			return false
		}
	default:
		return true
	}
}

func dropPreviousResponseIDFromRawPayload(payload []byte) ([]byte, bool, error) {
	return dropPreviousResponseIDFromRawPayloadWithDeleteFn(payload, sjson.DeleteBytes)
}

func dropPreviousResponseIDFromRawPayloadWithDeleteFn(
	payload []byte,
	deleteFn func([]byte, string) ([]byte, error),
) ([]byte, bool, error) {
	if len(payload) == 0 {
		return payload, false, nil
	}
	if !gjson.GetBytes(payload, "previous_response_id").Exists() {
		return payload, false, nil
	}
	if deleteFn == nil {
		deleteFn = sjson.DeleteBytes
	}

	updated := payload
	for i := 0; i < openAIWSMaxPrevResponseIDDeletePasses &&
		gjson.GetBytes(updated, "previous_response_id").Exists(); i++ {
		next, err := deleteFn(updated, "previous_response_id")
		if err != nil {
			return payload, false, err
		}
		updated = next
	}
	return updated, !gjson.GetBytes(updated, "previous_response_id").Exists(), nil
}

func setPreviousResponseIDToRawPayload(payload []byte, previousResponseID string) ([]byte, error) {
	normalizedPrevID := strings.TrimSpace(previousResponseID)
	if len(payload) == 0 || normalizedPrevID == "" {
		return payload, nil
	}
	updated, err := sjson.SetBytes(payload, "previous_response_id", normalizedPrevID)
	if err == nil {
		return updated, nil
	}

	var reqBody map[string]any
	if unmarshalErr := decodeOpenAIJSONUseNumber(payload, &reqBody); unmarshalErr != nil {
		return nil, err
	}
	reqBody["previous_response_id"] = normalizedPrevID
	rebuilt, marshalErr := marshalOpenAIUpstreamJSON(reqBody)
	if marshalErr != nil {
		return nil, marshalErr
	}
	return restoreOpenAIUpstreamJSONTopLevelOrder(payload, rebuilt), nil
}

type openAIWSContextWindowBoundary struct {
	WindowID                  string
	Changed                   bool
	PreviousResponseIDRemoved bool
}

func openAIWSPayloadCodexWindowID(payload []byte) string {
	if len(payload) == 0 {
		return ""
	}
	if windowID := strings.TrimSpace(gjson.GetBytes(payload, "client_metadata.x-codex-window-id").String()); windowID != "" {
		return windowID
	}
	turnMetadata := strings.TrimSpace(gjson.GetBytes(payload, "client_metadata.x-codex-turn-metadata").String())
	if turnMetadata == "" {
		return ""
	}
	return strings.TrimSpace(gjson.Get(turnMetadata, "window_id").String())
}

// normalizeOpenAIWSContextWindowBoundary observes a local context-window
// change. That metadata alone cannot prove that an explicit upstream anchor is
// redundant, so the request retains its continuation identity.
func normalizeOpenAIWSContextWindowBoundary(
	payload []byte,
	previousWindowID string,
) ([]byte, openAIWSContextWindowBoundary, error) {
	currentWindowID := openAIWSPayloadCodexWindowID(payload)
	boundary := openAIWSContextWindowBoundary{WindowID: currentWindowID}
	if previousWindowID == "" || currentWindowID == "" || currentWindowID == previousWindowID {
		return payload, boundary, nil
	}
	boundary.Changed = true
	return payload, boundary, nil
}

func shouldInferIngressFunctionCallOutputPreviousResponseID(
	storeDisabled bool,
	turn int,
	signals ToolContinuationSignals,
	currentPreviousResponseID string,
	expectedPreviousResponseID string,
) bool {
	if !storeDisabled || turn <= 1 || !signals.HasFunctionCallOutput {
		return false
	}
	if strings.TrimSpace(currentPreviousResponseID) != "" {
		return false
	}
	if signals.HasFunctionCallOutputMissingCallID {
		return false
	}
	// If the client already sent the actual tool-call context, treat this as
	// a full replay / self-contained continuation payload rather than
	// downgrading it into an inferred delta continuation. item_reference alone
	// is not enough on the store=false WS path: it still needs a valid prior
	// response anchor so upstream can resolve the referenced function_call.
	if signals.HasToolCallContext {
		return false
	}
	return strings.TrimSpace(expectedPreviousResponseID) != ""
}

func alignStoreDisabledPreviousResponseID(
	payload []byte,
	expectedPreviousResponseID string,
) ([]byte, bool, error) {
	if len(payload) == 0 {
		return payload, false, nil
	}
	expected := strings.TrimSpace(expectedPreviousResponseID)
	if expected == "" {
		return payload, false, nil
	}
	current := openAIWSPayloadStringFromRaw(payload, "previous_response_id")
	if current == "" || current == expected {
		return payload, false, nil
	}

	withoutPrev, removed, dropErr := dropPreviousResponseIDFromRawPayload(payload)
	if dropErr != nil {
		return payload, false, dropErr
	}
	if !removed {
		return payload, false, nil
	}
	updated, setErr := setPreviousResponseIDToRawPayload(withoutPrev, expected)
	if setErr != nil {
		return payload, false, setErr
	}
	return updated, true, nil
}

// Replay 状态所有权不变式：replay 序列中的 json.RawMessage 正文一经放入即视为
// 不可变，所有持有者共享同一份字节，任何修改都必须整体替换元素或重建 payload。
// 序列头数组在跨持有者保存时必须新建（combineOpenAIWSReplayItems），禁止通过
// 共享头 append，否则会写入其他持有者可见的底层数组。

// combineOpenAIWSReplayItems 合并历史与增量为新头数组，正文共享不复制。
func combineOpenAIWSReplayItems(history, delta []json.RawMessage) []json.RawMessage {
	if len(delta) == 0 {
		return history
	}
	combined := make([]json.RawMessage, 0, len(history)+len(delta))
	combined = append(combined, history...)
	return append(combined, delta...)
}

// openAIWSPayloadStringView 返回与 payload 共享底层数组的零拷贝 string 视图，
// 供 gjson.Get 使用（gjson.GetBytes 会整段复制结果 Raw，对 input 这类占
// payload 主体的字段是每次 O(payload) 分配）。调用方必须保证 payload 在结果
// 存活期间不可变（replay 所有权不变式）。
func openAIWSPayloadStringView(payload []byte) string {
	return unsafe.String(unsafe.SliceData(payload), len(payload))
}

// openAIWSRawMessageFromResult 优先返回 parent 的子切片（gjson 值零拷贝共享），
// Index 不可用时回退为复制。共享要求 parent 遵守上面的不可变约定。
func openAIWSRawMessageFromResult(parent []byte, value gjson.Result) json.RawMessage {
	idx := value.Index
	if idx > 0 && idx+len(value.Raw) <= len(parent) && string(parent[idx:idx+len(value.Raw)]) == value.Raw {
		return json.RawMessage(parent[idx : idx+len(value.Raw)])
	}
	return json.RawMessage(value.Raw)
}

func normalizeOpenAIWSJSONForCompare(raw []byte) ([]byte, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, errors.New("json is empty")
	}
	var decoded any
	if err := decodeOpenAIJSONUseNumber(trimmed, &decoded); err != nil {
		return nil, err
	}
	return json.Marshal(decoded)
}

func normalizeOpenAIWSJSONForCompareOrRaw(raw []byte) []byte {
	normalized, err := normalizeOpenAIWSJSONForCompare(raw)
	if err != nil {
		return bytes.TrimSpace(raw)
	}
	return normalized
}

// normalizeOpenAIWSInputItemForCompareOrRaw recognizes only the documented
// user-message shorthand represented by input:string. Other fields and shapes
// retain their full comparison identity; original wire items are never edited.
func normalizeOpenAIWSInputItemForCompareOrRaw(raw []byte) []byte {
	if !openAIUnambiguousJSONObject(raw) {
		return bytes.TrimSpace(raw)
	}
	item := gjson.ParseBytes(raw)
	known := item.Get("role").Type == gjson.String && item.Get("role").String() == "user"
	item.ForEach(func(key, value gjson.Result) bool {
		switch key.String() {
		case "role", "content":
		case "type":
			known = known && value.Type == gjson.String && value.String() == "message"
		default:
			known = false
		}
		return known
	})
	content := item.Get("content")
	if known && content.IsArray() {
		parts := content.Array()
		if len(parts) != 1 || !parts[0].IsObject() {
			known = false
		} else {
			part := parts[0]
			known = part.Get("type").Type == gjson.String && part.Get("type").String() == "input_text"
			part.ForEach(func(key, _ gjson.Result) bool {
				known = known && (key.String() == "type" || key.String() == "text")
				return known
			})
			content = part.Get("text")
		}
	}
	if !known || content.Type != gjson.String {
		return normalizeOpenAIWSJSONForCompareOrRaw(raw)
	}
	normalized, _ := json.Marshal(map[string]any{"type": "message", "role": "user", "content": content.String()})
	return normalized
}

func normalizeOpenAIWSPayloadWithoutInputAndPreviousResponseID(payload []byte) ([]byte, error) {
	if len(payload) == 0 {
		return nil, errors.New("payload is empty")
	}
	var decoded map[string]any
	if err := decodeOpenAIJSONUseNumber(payload, &decoded); err != nil {
		return nil, err
	}
	delete(decoded, "input")
	delete(decoded, "previous_response_id")
	// Codex changes transport-only metadata for every response.create. These fields
	// do not alter the context referenced by previous_response_id and are excluded
	// from Codex's own websocket reuse comparison.
	delete(decoded, "client_metadata")
	delete(decoded, "stream_options")
	// Official Codex prewarms a connection with generate=false, then omits the
	// field on the business request that continues from the prewarm response.
	// Only normalize false so a meaningful generate=true change remains visible.
	if generate, ok := decoded["generate"].(bool); ok && !generate {
		delete(decoded, "generate")
	}
	return json.Marshal(decoded)
}

// openAIWSExtractNormalizedInputSequence 拆出 input 序列。返回的正文尽可能与
// payload 共享底层数组（零拷贝），受 replay 所有权不变式保护。
func openAIWSExtractNormalizedInputSequence(payload []byte) ([]json.RawMessage, bool, error) {
	if len(payload) == 0 {
		return nil, false, nil
	}
	inputValue := gjson.Get(openAIWSPayloadStringView(payload), "input")
	if !inputValue.Exists() {
		return nil, false, nil
	}
	if inputValue.Type == gjson.JSON {
		if inputValue.IsArray() {
			// gjson 宽容解析；数组整体先做零分配合法性校验，避免把断裂
			// JSON 塞进 replay 历史。
			arrayRaw := openAIWSRawMessageFromResult(payload, inputValue)
			if !json.Valid(arrayRaw) {
				return nil, true, errors.New("input array json is invalid")
			}
			elems := inputValue.Array()
			items := make([]json.RawMessage, 0, len(elems))
			for _, elem := range elems {
				items = append(items, openAIWSRawMessageFromResult(payload, elem))
			}
			return items, true, nil
		}
		return []json.RawMessage{openAIWSRawMessageFromResult(payload, inputValue)}, true, nil
	}
	if inputValue.Type == gjson.String {
		// Responses input:string is shorthand for a user message. Store the
		// equivalent typed item when combining turns, not an invalid bare
		// string element inside the later input array.
		encoded, _ := json.Marshal(map[string]any{"type": "message", "role": "user", "content": inputValue.String()})
		return []json.RawMessage{encoded}, true, nil
	}
	return []json.RawMessage{openAIWSRawMessageFromResult(payload, inputValue)}, true, nil
}

func openAIWSInputIsPrefixExtended(previousPayload, currentPayload []byte) (bool, error) {
	previousItems, previousExists, prevErr := openAIWSExtractNormalizedInputSequence(previousPayload)
	if prevErr != nil {
		return false, prevErr
	}
	currentItems, currentExists, currentErr := openAIWSExtractNormalizedInputSequence(currentPayload)
	if currentErr != nil {
		return false, currentErr
	}
	if !previousExists && !currentExists {
		return true, nil
	}
	if !previousExists {
		return len(currentItems) == 0, nil
	}
	if !currentExists {
		return len(previousItems) == 0, nil
	}
	if len(currentItems) < len(previousItems) {
		return false, nil
	}

	for idx := range previousItems {
		previousNormalized := normalizeOpenAIWSInputItemForCompareOrRaw(previousItems[idx])
		currentNormalized := normalizeOpenAIWSInputItemForCompareOrRaw(currentItems[idx])
		if !bytes.Equal(previousNormalized, currentNormalized) {
			return false, nil
		}
	}
	return true, nil
}

func openAIWSRawItemsHasPrefix(items []json.RawMessage, prefix []json.RawMessage) bool {
	if len(prefix) == 0 {
		return true
	}
	if len(items) < len(prefix) {
		return false
	}
	for idx := range prefix {
		// 快路径：客户端逐字节重发历史时直接比较，避免整轮历史的解码/再编码。
		if bytes.Equal(bytes.TrimSpace(prefix[idx]), bytes.TrimSpace(items[idx])) {
			continue
		}
		previousNormalized := normalizeOpenAIWSInputItemForCompareOrRaw(prefix[idx])
		currentNormalized := normalizeOpenAIWSInputItemForCompareOrRaw(items[idx])
		if !bytes.Equal(previousNormalized, currentNormalized) {
			return false
		}
	}
	return true
}

func openAIWSRawItemsHasFunctionCallOutput(items []json.RawMessage) bool {
	for _, item := range items {
		itemType := gjson.GetBytes(item, "type").String()
		if !isCodexToolCallOutputItemType(itemType) {
			continue
		}
		if isStandaloneNamedFunctionCallOutput(
			itemType,
			gjson.GetBytes(item, "call_id").String(),
			gjson.GetBytes(item, "name").String(),
		) {
			continue
		}
		return true
	}
	return false
}

func openAIWSRawItemsHaveToolCallContextForOutputs(items []json.RawMessage) bool {
	body, err := json.Marshal(map[string]any{"input": items})
	if err != nil {
		return false
	}
	proof := AnalyzeOpenAIContinuationReplayProof(body)
	return proof.HasToolOutput && proof.Verdict == OpenAIContinuationProofInline
}

// sanitizeOpenAIWSHistoricalReplayToolCalls 返回的新头数组与 previousItems 共享正文。
func sanitizeOpenAIWSHistoricalReplayToolCalls(previousItems []json.RawMessage, _ []json.RawMessage) []json.RawMessage {
	// An unmatched historical call is still history. Retain it and decline
	// replay if dependency validation fails; never erase it to manufacture a
	// reconstructible sequence.
	return previousItems
}

func openAIWSRawPayloadHasToolCallOutput(payload []byte) bool {
	if len(payload) == 0 {
		return false
	}
	input := gjson.Get(openAIWSPayloadStringView(payload), "input")
	if !input.Exists() {
		return false
	}
	if input.IsArray() {
		for _, item := range input.Array() {
			itemType := item.Get("type").String()
			if !isCodexToolCallOutputItemType(itemType) {
				continue
			}
			if isStandaloneNamedFunctionCallOutput(itemType, item.Get("call_id").String(), item.Get("name").String()) {
				continue
			}
			return true
		}
		return false
	}
	if input.Type == gjson.JSON {
		itemType := input.Get("type").String()
		return isCodexToolCallOutputItemType(itemType) &&
			!isStandaloneNamedFunctionCallOutput(itemType, input.Get("call_id").String(), input.Get("name").String())
	}
	return false
}

func openAIWSHasCodexExecNotification(payload []byte) bool {
	ids, malformedID := collectCodexExecNotificationIDs(parseRawJSONView(payload).Get("input"))
	return len(ids) > 0 || malformedID
}

// openAIWSObservedOutputProvenance is local to one ingress connection and its
// current complete response chain. Client input never adds evidence to this set.
// Only full collector output from a successful turn may be observed by callers.
type openAIWSObservedOutputProvenance struct {
	digests   map[[sha256.Size]byte]struct{}
	exhausted bool
	// Other platforms retain their pre-existing prefix policy.
	legacyPrefix bool
}

func openAIWSObservedOutputDigest(item json.RawMessage) ([sha256.Size]byte, bool) {
	var zero [sha256.Size]byte
	fields := gjson.GetManyBytes(item, "type", "role", "id", "call_id")
	if fields[0].Type != gjson.String || fields[0].String() == "" || fields[0].String() == "item_reference" {
		return zero, false
	}
	if fields[0].String() == "message" && fields[1].String() != "assistant" {
		return zero, false
	}
	identified := false
	for _, field := range fields[2:] {
		identified = identified || (field.Type == gjson.String && len(field.String()) > 0 && len(field.String()) <= openAIContinuationProofMaxID)
	}
	if !identified || !openAIUnambiguousJSONObject(item) {
		return zero, false
	}
	normalized, err := normalizeOpenAIWSJSONForCompare(item)
	if err != nil {
		return zero, false
	}
	return sha256.Sum256(normalized), true
}

func (p *openAIWSObservedOutputProvenance) reset() {
	*p = openAIWSObservedOutputProvenance{legacyPrefix: p.legacyPrefix}
}

func (p *openAIWSObservedOutputProvenance) observeCompleteOutput(items []json.RawMessage) {
	if p == nil || p.exhausted {
		return
	}
	for _, item := range items {
		digest, ok := openAIWSObservedOutputDigest(item)
		if !ok {
			continue
		}
		if _, exists := p.digests[digest]; exists {
			continue
		}
		if len(p.digests) >= openAIContinuationProofMaxItems {
			p.digests = nil
			p.exhausted = true
			return
		}
		if p.digests == nil {
			p.digests = make(map[[sha256.Size]byte]struct{})
		}
		p.digests[digest] = struct{}{}
	}
}

func (p *openAIWSObservedOutputProvenance) provesPrefix(items []json.RawMessage) bool {
	if p != nil && p.legacyPrefix {
		return true
	}
	if p == nil || p.exhausted || len(p.digests) == 0 || len(items) > openAIContinuationProofMaxItems {
		return false
	}
	for _, item := range items {
		if digest, ok := openAIWSObservedOutputDigest(item); ok {
			if _, observed := p.digests[digest]; observed {
				return true
			}
		}
	}
	return false
}

// buildOpenAIWSReplayInputSequenceFromItems 基于已解析的当前 turn input 构建
// replay 序列。返回序列的正文与 previousFullInput/currentItems 共享所有权
// （见 combineOpenAIWSReplayItems 上方的所有权不变式），头数组可能直接转移自
// currentItems。
func buildOpenAIWSReplayInputSequenceFromItems(
	previousFullInput []json.RawMessage,
	previousFullInputExists bool,
	currentItems []json.RawMessage,
	currentExists bool,
	hasPreviousResponseID bool,
	observedOutputs ...*openAIWSObservedOutputProvenance,
) ([]json.RawMessage, bool) {
	if !hasPreviousResponseID || !previousFullInputExists {
		return currentItems, currentExists
	}
	previousFullInput = sanitizeOpenAIWSHistoricalReplayToolCalls(previousFullInput, currentItems)
	if !currentExists || len(currentItems) == 0 {
		return previousFullInput, true
	}
	// An anchored request is an incremental input by default. Text overlap,
	// length, and client-supplied output-looking IDs do not prove full history.
	// A complete prefix may replace history only when it contains an exact
	// identified output actually collected on this response chain.
	if len(observedOutputs) == 1 && observedOutputs[0].provesPrefix(previousFullInput) && openAIWSRawItemsHasPrefix(currentItems, previousFullInput) {
		return currentItems, true
	}
	merged := make([]json.RawMessage, 0, len(previousFullInput)+len(currentItems))
	merged = append(merged, previousFullInput...)
	merged = append(merged, currentItems...)
	return merged, true
}

func buildOpenAIWSReplayInputSequence(
	previousFullInput []json.RawMessage,
	previousFullInputExists bool,
	currentPayload []byte,
	hasPreviousResponseID bool,
	observedOutputs ...*openAIWSObservedOutputProvenance,
) ([]json.RawMessage, bool, error) {
	currentItems, currentExists, currentErr := openAIWSExtractNormalizedInputSequence(currentPayload)
	if currentErr != nil {
		return nil, false, currentErr
	}
	items, exists := buildOpenAIWSReplayInputSequenceFromItems(
		previousFullInput,
		previousFullInputExists,
		currentItems,
		currentExists,
		hasPreviousResponseID,
		observedOutputs...,
	)
	return items, exists, nil
}

func setOpenAIWSPayloadInputSequence(
	payload []byte,
	fullInput []json.RawMessage,
	fullInputExists bool,
) ([]byte, error) {
	if !fullInputExists {
		return payload, nil
	}
	// Preserve [] vs null semantics when input exists but is empty.
	inputForMarshal := fullInput
	if inputForMarshal == nil {
		inputForMarshal = []json.RawMessage{}
	}
	inputRaw, marshalErr := json.Marshal(inputForMarshal)
	if marshalErr != nil {
		return nil, marshalErr
	}
	return sjson.SetRawBytes(payload, "input", inputRaw)
}

func wrapProvenOpenAIWSCurrentTurnFailover(err error, payload []byte, input []json.RawMessage, completeHistory bool, originalModel string) error {
	var failover *UpstreamFailoverError
	if !errors.As(err, &failover) {
		return err
	}
	retry, safe, buildErr := buildOpenAIWSCurrentTurnRetryPayload(payload, input, completeHistory, originalModel)
	if buildErr != nil || !safe {
		retry = nil
	}
	return newOpenAIWSCurrentTurnFailoverError(err, retry)
}

// A raw relay cannot reconstruct implicit history across a connection. Only
// retry a frame which explicitly starts a new, self-contained turn.
func openAIWSIndependentRetryPayload(payload []byte, originalModel string) []byte {
	originalModel = strings.TrimSpace(originalModel)
	if originalModel == "" || !gjson.GetBytes(payload, "input").Exists() || !OpenAIContinuationMaySwitchAccount(payload) {
		return nil
	}
	if gjson.GetBytes(payload, "model").Str == originalModel {
		return payload
	}
	retry, err := sjson.SetBytes(payload, "model", originalModel)
	if err != nil {
		return nil
	}
	return retry
}

func buildOpenAIWSCurrentTurnRetryPayload(
	payload []byte,
	fullInput []json.RawMessage,
	fullInputExists bool,
	originalModel string,
) ([]byte, bool, error) {
	if !fullInputExists {
		return nil, false, nil
	}
	// Preserve explicit original input for a new root. A reconstructed history
	// may contain turn references already scoped to the prior credential.
	if retry := openAIWSIndependentRetryPayload(payload, originalModel); len(retry) > 0 {
		return retry, true, nil
	}
	for _, item := range fullInput {
		if gjson.GetBytes(item, "internal_chat_message_metadata_passthrough.turn_id").Str != "" {
			return nil, false, nil
		}
	}
	retryPayload, err := setOpenAIWSPayloadInputSequence(payload, fullInput, true)
	if err != nil {
		return nil, false, err
	}
	// fullInputExists is supplied only after the caller proves the complete
	// root and every preceding response on this connection. Tool matching is
	// an additional portability check, never that history/ownership proof.
	if !openAIContinuationProofPermitsReplay(AnalyzeOpenAIContinuationReplayProof(retryPayload)) {
		return nil, false, nil
	}
	retryPayload = RemovePreviousResponseIDFromBody(retryPayload)
	if model := strings.TrimSpace(originalModel); model != "" {
		retryPayload, err = sjson.SetBytes(retryPayload, "model", model)
		if err != nil {
			return nil, false, err
		}
	}
	return retryPayload, true, nil
}

func shouldKeepIngressPreviousResponseID(
	previousPayload []byte,
	currentPayload []byte,
	lastTurnResponseID string,
	hasFunctionCallOutput bool,
) (bool, string, error) {
	if hasFunctionCallOutput {
		return true, "has_function_call_output", nil
	}
	currentPreviousResponseID := strings.TrimSpace(openAIWSPayloadStringFromRaw(currentPayload, "previous_response_id"))
	if currentPreviousResponseID == "" {
		return false, "missing_previous_response_id", nil
	}
	expectedPreviousResponseID := strings.TrimSpace(lastTurnResponseID)
	if expectedPreviousResponseID == "" {
		return false, "missing_last_turn_response_id", nil
	}
	if currentPreviousResponseID != expectedPreviousResponseID {
		return false, "previous_response_id_mismatch", nil
	}
	if len(previousPayload) == 0 {
		return false, "missing_previous_turn_payload", nil
	}

	previousComparable, previousComparableErr := normalizeOpenAIWSPayloadWithoutInputAndPreviousResponseID(previousPayload)
	if previousComparableErr != nil {
		return false, "non_input_compare_error", previousComparableErr
	}
	currentComparable, currentComparableErr := normalizeOpenAIWSPayloadWithoutInputAndPreviousResponseID(currentPayload)
	if currentComparableErr != nil {
		return false, "non_input_compare_error", currentComparableErr
	}
	if !bytes.Equal(previousComparable, currentComparable) {
		return false, "non_input_changed", nil
	}
	return true, "strict_incremental_ok", nil
}

type openAIWSIngressPreviousTurnStrictState struct {
	nonInputComparable []byte
}

func buildOpenAIWSIngressPreviousTurnStrictState(payload []byte) (*openAIWSIngressPreviousTurnStrictState, error) {
	if len(payload) == 0 {
		return nil, nil
	}
	nonInputComparable, nonInputErr := normalizeOpenAIWSPayloadWithoutInputAndPreviousResponseID(payload)
	if nonInputErr != nil {
		return nil, nonInputErr
	}
	return &openAIWSIngressPreviousTurnStrictState{
		nonInputComparable: nonInputComparable,
	}, nil
}

func shouldKeepIngressPreviousResponseIDWithStrictState(
	previousState *openAIWSIngressPreviousTurnStrictState,
	currentPayload []byte,
	lastTurnResponseID string,
	hasFunctionCallOutput bool,
) (bool, string, error) {
	if hasFunctionCallOutput {
		return true, "has_function_call_output", nil
	}
	currentPreviousResponseID := strings.TrimSpace(openAIWSPayloadStringFromRaw(currentPayload, "previous_response_id"))
	if currentPreviousResponseID == "" {
		return false, "missing_previous_response_id", nil
	}
	expectedPreviousResponseID := strings.TrimSpace(lastTurnResponseID)
	if expectedPreviousResponseID == "" {
		return false, "missing_last_turn_response_id", nil
	}
	if currentPreviousResponseID != expectedPreviousResponseID {
		return false, "previous_response_id_mismatch", nil
	}
	if previousState == nil {
		return false, "missing_previous_turn_payload", nil
	}

	currentComparable, currentComparableErr := normalizeOpenAIWSPayloadWithoutInputAndPreviousResponseID(currentPayload)
	if currentComparableErr != nil {
		return false, "non_input_compare_error", currentComparableErr
	}
	if !bytes.Equal(previousState.nonInputComparable, currentComparable) {
		return false, "non_input_changed", nil
	}
	return true, "strict_incremental_ok", nil
}

// Native incremental requests have no base prompt in their input tail. Typed
// per-item turn metadata ties them to the request's explicit continuation.
// This gates compatibility normalization only; it grants no identity or access.
func codexNativeContinuation(body map[string]any) bool {
	previous, _ := body["previous_response_id"].(string)
	metadata, _ := body["client_metadata"].(map[string]any)
	turn, _ := metadata["turn_id"].(string)
	if previous == "" || turn == "" {
		return false
	}
	input, _ := body["input"].([]any)
	for _, raw := range input {
		item, _ := raw.(map[string]any)
		meta, _ := item["internal_chat_message_metadata_passthrough"].(map[string]any)
		if value, ok := meta["turn_id"].(string); ok && value == turn {
			return true
		}
	}
	return false
}
