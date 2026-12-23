package service

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/apicompat"
	"github.com/Wei-Shaw/sub2api/internal/pkg/codextransport"
	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai_compat"
	"github.com/Wei-Shaw/sub2api/internal/util/responseheaders"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
	"go.uber.org/zap"
)

// The Responses-shaped shortcut forwards a raw body. Strip fields that the
// typed Chat Completions → Responses conversion omits for this upstream.
var cursorResponsesUnsupportedFields = []string{
	"prompt_cache_retention",
	"safety_identifier",
	"metadata",
	"stream_options",
	"stop",
}

// Kimi Chat can append function declarations to the conversation in system
// messages. Responses and Anthropic use a request-level tool list for the
// current generation. Native Chat forwarding keeps the declarations in place.
func parseChatRequestForBridge(body []byte, platform string, req *apicompat.ChatCompletionsRequest) error {
	if platform != PlatformKimi {
		return json.Unmarshal(body, req)
	}
	var wire struct {
		*apicompat.ChatCompletionsRequest
		Messages []struct {
			apicompat.ChatMessage
			Tools json.RawMessage `json:"tools"`
		} `json:"messages"`
	}
	wire.ChatCompletionsRequest = req
	if err := json.Unmarshal(body, &wire); err != nil {
		return err
	}
	req.Messages = make([]apicompat.ChatMessage, 0, len(wire.Messages))
	for i, msg := range wire.Messages {
		if msg.Role != "system" || msg.Tools == nil {
			req.Messages = append(req.Messages, msg.ChatMessage)
			continue
		}
		if msg.Content != nil {
			return fmt.Errorf("messages[%d]: Kimi system tools cannot be used with content", i)
		}
		var tools []apicompat.ChatTool
		if err := json.Unmarshal(msg.Tools, &tools); err != nil {
			return fmt.Errorf("messages[%d].tools: %w", i, err)
		}
		for j, tool := range tools {
			if tool.Type != "function" || tool.Function == nil || strings.TrimSpace(tool.Function.Name) == "" {
				return fmt.Errorf("messages[%d].tools[%d]: expected a named function", i, j)
			}
		}
		req.Tools = append(req.Tools, tools...)
	}
	return nil
}

// ForwardAsChatCompletions accepts a Chat Completions request body, converts it
// to OpenAI Responses API format, forwards to the OpenAI upstream, and converts
// the response back to Chat Completions format.
//
// 历史背景：该函数原本对所有 OpenAI 账号无差别走 CC→Responses 转换 + /v1/responses
// 端点——这在 OAuth（ChatGPT 内部 API 仅支持 Responses）和官方 APIKey 账号上是
// 正确的，但 sub2api 接入 DeepSeek/Kimi/GLM 等第三方 OpenAI 兼容上游后假设破裂：
// 这些上游普遍只支持 /v1/chat/completions，无 /v1/responses 端点。
//
// 当前路由策略：
//   - CN 账号以 credentials.api_protocol 为权威；adaptive/chat_completions 入站 Chat
//     直转原生 CC，anthropic 走原生 Anthropic，responses 走 Responses
//   - 其他 APIKey 账号仍按覆盖模式/探测标记分流（详见
//     openai_compat.ShouldUseResponsesAPI）
func (s *OpenAIGatewayService) ForwardAsChatCompletions(
	ctx context.Context,
	c *gin.Context,
	account *Account,
	body []byte,
	promptCacheKey string,
	defaultMappedModel string,
) (*OpenAIForwardResult, error) {
	return s.forwardAsChatCompletions(ctx, c, account, body, promptCacheKey, defaultMappedModel, false)
}

func (s *OpenAIGatewayService) forwardAsChatCompletions(
	ctx context.Context,
	c *gin.Context,
	account *Account,
	body []byte,
	promptCacheKey string,
	defaultMappedModel string,
	compatPromptCacheTenantIsolated bool,
) (forwardResult *OpenAIForwardResult, forwardErr error) {
	if err := account.ValidateInitialProxy(); err != nil {
		return nil, s.handleOpenAIUpstreamTransportError(ctx, c, account, err, false)
	}
	if exhausted := s.quotaCooldownFailure(account); exhausted != nil {
		return nil, exhausted
	}
	beginOpenAIResponsesValidation(c, body)
	isResponsesShape := !gjson.GetBytes(body, "messages").Exists() && gjson.GetBytes(body, "input").Exists()
	if isResponsesShape && account != nil && account.Platform == PlatformOpenAI {
		if err := ValidateOpenAIContinuationInput(body); err != nil {
			writeOpenAIContinuationContextError(c, err)
			return nil, err
		}
		if err := s.validateOpenAIResponseAuthOwner(ctx, c, account, gjson.GetBytes(body, "previous_response_id").String()); err != nil {
			writeOpenAIResponseAuthOwnerError(c, err)
			return nil, err
		}
	}
	cacheDiagnostic := beginUserCacheDiagnostic(c, body)
	requestedModel := gjson.GetBytes(body, "model").String()

	if err := validateRetiredOpenAIRequestModel(account, requestedModel, false, resolveOpenAIForwardModel(account, requestedModel, defaultMappedModel)); err != nil {
		writeChatCompletionsError(c, http.StatusNotFound, "invalid_request_error", err.Error())
		return nil, err
	}
	if err := s.CheckOpenAIAstraModelPolicy(ctx, account, resolveOpenAIForwardModel(account, requestedModel, defaultMappedModel)); err != nil {
		return nil, err
	}
	projected, selectionErr := s.prepareAuthConnection(ctx, c, account, account, resolveOpenAIForwardModel(account, requestedModel, defaultMappedModel))
	if selectionErr != nil {
		return nil, selectionErr
	}
	account = projected
	defer func() {
		if forwardResult != nil {
			forwardResult.AuthConnectionID = account.AuthConnectionID
		}
	}()
	nativeReplayModel := normalizeOpenAIModelForUpstream(account, resolveOpenAIForwardModel(account, requestedModel, defaultMappedModel))
	nativeReplayAuthorization := nativeReasoningChatAuthorization{mode: NativeReasoningReplayModeOff}
	if isCodexOAuthAccount(account) && !account.IsOpenAIAgentIdentity() && !account.IsOpenAIPersonalAccessToken() &&
		(s.pluginManager == nil || !s.pluginManager.ShouldRouteOpenAIOAuth(account)) {
		// A grant for the legacy 6.2 endpoint remains scoped to that endpoint.
		// Bind the replay and all cache checks to the actual upstream model.
		grantModel := nativeReplayModel
		if nativeReplayModel == openAIAstraRouteTarget {
			source := requestedModel
			if routeOpenAIAstraModel(source) != openAIAstraRouteTarget {
				source = configuredOpenAIForwardModel(account, requestedModel, defaultMappedModel)
			}
			if normalizeKnownOpenAICodexModel(source) == "gpt-6.2-astra" {
				grantModel = "gpt-6.2-astra"
			}
		}
		nativeReplayAuthorization = s.resolveNativeReasoningChatAuthorization(c, grantModel)
		nativeReplayAuthorization.model = nativeReplayModel
	}
	nativeChat := s.beginNativeReasoningChat(c, account, body, nativeReplayAuthorization)
	if nativeChat != nil {
		defer nativeChat.releasePublication()
	}
	body = s.rewriteOpenAIClientLocalTimeForModel(c, account, body, nativeReplayModel)
	rememberOpenCodeInboundBody(c, body)
	beginUpstreamResponseModelObservation(c)
	ClearActualOpenAIUpstreamEndpoint(c)
	if shouldForwardOpenAIResponsesViaRawChatCompletions(account) {
		SetActualOpenAIUpstreamEndpoint(c, "/v1/chat/completions")
	}
	setCodexToolNameReverse(c, nil)
	if _, err := s.prepareCodexAccountIdentitySource(ctx, c, account); err != nil {
		return nil, err
	}
	restoreClientSession := stageGPTChatClientSession(c, account, body, nativeReplayModel, nativeReplayAuthorization.targetReplayEnabled())
	defer restoreClientSession()
	s.codexWireProfileForRequest(c, account, body)

	restrictionResult := s.detectCodexClientRestriction(c, account, body)
	logCodexCLIOnlyDetection(ctx, c, account, getAPIKeyIDFromContext(c), restrictionResult, body)
	if restrictionResult.Enabled && !restrictionResult.Matched {
		MarkOpsClientBusinessLimited(c, OpsClientBusinessLimitedReasonLocalPolicyDenied)
		MarkResponseCommitted(c)
		c.JSON(http.StatusForbidden, gin.H{
			"error": gin.H{
				"type":    "forbidden_error",
				"message": "This account only allows Codex official clients",
			},
		})
		return nil, errors.New("codex_cli_only restriction: only codex official clients are allowed")
	}

	if account.Platform == PlatformGrok {
		if isResponsesShape {
			if err := codexExecNotificationConversionError(body); err != nil {
				writeOpenAIProtocolValidationError(c, err, false)
				return nil, err
			}
		}
		if account.IsGrokOAuth() {
			cleanedBody, cleanErr := sanitizeGrokChatSyntheticReasoningHistory(body)
			if cleanErr != nil {
				return nil, fmt.Errorf("sanitize grok chat synthetic reasoning: %w", cleanErr)
			}
			body = cleanedBody
			requestedModel := strings.TrimSpace(gjson.GetBytes(body, "model").String())
			mappedModel := account.GetMappedModel(requestedModel)
			mustUseResponses := grokChatOAuthMustUseResponses(requestedModel) ||
				grokChatOAuthMustUseResponses(mappedModel) ||
				grokChatOAuthMustUseResponses(defaultMappedModel)
			if eligible, reason := grokChatResponsesBridgeEligibility(body); eligible || mustUseResponses {
				return s.forwardGrokChatCompletionsViaResponses(ctx, c, account, body, promptCacheKey, defaultMappedModel)
			} else {
				logger.L().Debug("grok chat_completions: using raw fallback",
					zap.Int64("account_id", account.ID),
					zap.String("reason", reason),
				)
			}
		}
		return s.forwardAsRawChatCompletions(ctx, c, account, body, defaultMappedModel)
	}

	// Cursor compatibility: some clients send a Responses-shaped body to the
	// /v1/chat/completions URL. Detect it before protocol routing so adaptive
	// accounts never forward the body unchanged to a Chat Completions endpoint.
	inbound := APIProtocolChatCompletions
	if isResponsesShape {
		inbound = APIProtocolResponses
	}
	// 按模型分流与 adaptive 账号按请求体形状处理 Responses 形状入站；其余账号
	// 维持原样把请求体交给所选路径。
	convertResponsesShape := isResponsesShape && (account.routesByModel() || account.IsAdaptiveAPIProtocol())

	// 上游协议统一由 resolveUpstreamProtocol 判定（按模型分流时带上游模型目录）。Anthropic 分流必须先于
	// ShouldUseResponsesAPI：Anthropic 协议账号经 probe 落标
	// openai_responses_supported=false，否则会命中 CC 直转。
	routingModel := upstreamRoutingModel(account, body, defaultMappedModel)
	if account.IsOpenCodeGo() && IsOpenCodeUnsupportedModel(routingModel) {
		return nil, writeOpenCodeUnsupportedModelError(c, false, routingModel)
	}
	upstreamProtocol := s.resolveUpstreamProtocolFor(ctx, account, inbound, routingModel)
	if isResponsesShape && upstreamProtocol != APIProtocolResponses {
		if err := codexExecNotificationConversionError(body); err != nil {
			writeOpenAIProtocolValidationError(c, err, false)
			return nil, err
		}
	}
	if isResponsesShape && account.Platform == PlatformOpenAI && upstreamProtocol != APIProtocolResponses {
		proof := AnalyzeOpenAIContinuationReplayProof(body)
		if proof.HasPreviousResponseID || proof.HasConversation || proof.HasItemReference {
			contextErr := NewOpenAIContinuationContextError(body)
			writeOpenAIContinuationContextError(c, contextErr)
			return nil, contextErr
		}
	}
	switch upstreamProtocol {
	case APIProtocolAnthropic:
		if convertResponsesShape {
			return s.forwardResponsesViaNativeAnthropic(ctx, c, account, body, "")
		}
		// CC 入站经 CC→Responses→Anthropic 转换链直通供应商原生 Anthropic 端点。
		return s.forwardChatCompletionsViaNativeAnthropic(ctx, c, account, body, defaultMappedModel)
	case APIProtocolChatCompletions:
		if convertResponsesShape {
			chatBody, err := s.convertResponsesShapedChatBody(c, body)
			if err != nil {
				return nil, err
			}
			return s.forwardAsRawChatCompletions(ctx, c, account, chatBody, defaultMappedModel)
		}
		return s.forwardAsRawChatCompletions(ctx, c, account, body, defaultMappedModel)
	}
	// 上游为 Responses（含 adaptive 下 Responses 形状入站且供应商有原生
	// Responses 端点）：走下方 Chat Completions ↔ Responses 转换链。
	SetActualOpenAIUpstreamEndpoint(c, openAIResponsesUpstreamEndpoint)

	startTime := time.Now()

	if isResponsesShape {
		if validationErr := validateOpenAIReasoningReplay(body, account); validationErr != nil {
			writeOpenAIProtocolValidationError(c, validationErr, false)
			return nil, validationErr
		}
	}
	// 1. Parse Chat Completions request
	var chatReq apicompat.ChatCompletionsRequest
	if err := parseChatRequestForBridge(body, account.Platform, &chatReq); err != nil {
		if account.Platform == PlatformKimi {
			writeChatCompletionsError(c, http.StatusBadRequest, "invalid_request_error", err.Error())
		}
		return nil, fmt.Errorf("parse chat completions request: %w", err)
	}
	originalModel := chatReq.Model
	clientStream := chatReq.Stream

	// 2. Resolve model mapping early so compat prompt_cache_key injection can
	// derive a stable seed from the final upstream model family.
	billingModel := resolveOpenAIForwardModel(account, originalModel, defaultMappedModel)
	upstreamModel := normalizeOpenAIModelForUpstream(account, billingModel)
	if normalized, changed, err := normalizeOpenAIExplicitNoneFromContext(ctx, account, upstreamModel, body); err != nil {
		writeOpenAIProtocolValidationError(c, err, false)
		return nil, err
	} else if changed {
		body = normalized
		chatReq.ReasoningEffort = gjson.GetBytes(body, "reasoning_effort").String()
	}
	if err := validateGPT61CompatRequest(body, upstreamModel); err != nil {
		writeOpenAIProtocolValidationError(c, err, false)
		return nil, err
	}

	promptCacheKey = strings.TrimSpace(promptCacheKey)
	var clientChatCacheKey string
	if !isResponsesShape && account.IsOpenAI() && supportsOpenAIChatPromptCacheKey(upstreamModel) {
		// A client can send a session header for account affinity and a
		// different prompt_cache_key for the reusable prefix.
		if supplied := gjson.GetBytes(body, "prompt_cache_key"); supplied.Type == gjson.String {
			clientChatCacheKey = strings.TrimSpace(supplied.Str)
		}
		if promptCacheKey == "" {
			promptCacheKey = clientChatCacheKey
		}
	}
	compatPromptCacheInjected := false
	if promptCacheKey == "" && !isResponsesShape && (account.UsesOpenAICodexProtocol() || account.IsOpenAIApiKey()) && supportsCompatPromptCacheRouting(account, upstreamModel, getAPIKeyIDFromContext(c)) {
		promptCacheKey = deriveCompatPromptCacheKey(&chatReq, upstreamModel)
		compatPromptCacheInjected = promptCacheKey != ""
		if compatPromptCacheInjected && account.IsOpenAIApiKey() {
			promptCacheKey = isolateOpenAISessionID(getAPIKeyIDFromContext(c), promptCacheKey)
			compatPromptCacheTenantIsolated = true
		}
	}

	// 3. Build the upstream (Responses API) body.
	//
	// Cursor compatibility: some clients (notably Cursor cloud) send Responses
	// API shaped bodies — `input: [...]` with no `messages` field — to the
	// /v1/chat/completions URL. Running those through ChatCompletionsToResponses
	// would silently drop Cursor's `input` array (the struct has no Input field)
	// and produce `input: null`, which Codex upstreams reject with
	// "Invalid type for 'input': expected a string, but got an object".
	//
	// Forward that shape as-is, only rewriting `model`
	// to the resolved upstream model. The downstream codex OAuth transform will
	// still normalize store/stream/instructions/etc.
	var (
		responsesReq  *apicompat.ResponsesRequest
		responsesBody []byte
		err           error
	)
	if isResponsesShape {
		responsesBody, err = sjson.SetBytes(body, "model", upstreamModel)
		if err != nil {
			return nil, fmt.Errorf("rewrite model in responses-shape body: %w", err)
		}
		// Strip Responses API parameters that no Codex upstream accepts.
		// Because this branch forwards the raw body (the normal path rebuilds
		// it from ChatCompletionsRequest and drops unknown fields naturally),
		// we must filter these fields explicitly here — otherwise the upstream
		// rejects the request with "Unsupported parameter: ...".
		for _, field := range cursorResponsesUnsupportedFields {
			if stripped, derr := sjson.DeleteBytes(responsesBody, field); derr == nil {
				responsesBody = stripped
			}
		}
		var normalizedServiceTier string
		responsesBody, normalizedServiceTier, err = normalizeResponsesBodyServiceTier(responsesBody)
		if err != nil {
			return nil, fmt.Errorf("normalize service_tier in responses-shape body: %w", err)
		}
		// Minimal stub populated from the raw body so downstream billing
		// propagation (ServiceTier, ReasoningEffort) keeps working.
		responsesReq = &apicompat.ResponsesRequest{
			Model:       upstreamModel,
			ServiceTier: normalizedServiceTier,
		}
		if effort := gjson.GetBytes(responsesBody, "reasoning.effort").String(); effort != "" {
			responsesReq.Reasoning = &apicompat.ResponsesReasoning{Effort: effort}
		}
	} else {
		// Normal path: convert Chat Completions → Responses.
		// ChatCompletionsToResponses always sets Stream=true (upstream always streams).
		chatReq.Model = upstreamModel
		if account.IsOpenAI() {
			responsesReq, err = apicompat.ChatCompletionsToResponsesWithToolContract(&chatReq, configuredMinOutputTokens(s.cfg))
		} else {
			responsesReq, err = chatCompletionsToResponses(s.cfg, &chatReq)
		}
		if err != nil {
			writeOpenAIChatConversionContractError(c, err)
			return nil, fmt.Errorf("convert chat completions to responses: %w", err)
		}
		responsesReq.Model = upstreamModel
		responsesReq.PromptCacheKey = clientChatCacheKey
		normalizeResponsesRequestServiceTier(responsesReq)
		responsesBody, err = json.Marshal(responsesReq)
		if err != nil {
			return nil, fmt.Errorf("marshal responses request: %w", err)
		}
		// responsesReq lives until billing after the stream; only its scalar
		// fields are read from here on, so drop the body-sized input.
		responsesReq.Input = nil
		// Preserve the raw options object through the typed conversion so unknown
		// client fields reach the strict validator below instead of being silently
		// discarded by json.Unmarshal.
		if rawOptions := gjson.GetBytes(body, "prompt_cache_options"); rawOptions.Exists() {
			responsesBody, err = sjson.SetRawBytes(responsesBody, "prompt_cache_options", []byte(rawOptions.Raw))
			if err != nil {
				return nil, fmt.Errorf("preserve prompt_cache_options for validation: %w", err)
			}
		}
	}
	responsesBody, managedNonReasoning, err := enforceOpenAICompatibleNonReasoning(account, upstreamModel, responsesBody, openAICompatibleWireResponses)
	if err != nil {
		return nil, err
	}
	if managedNonReasoning {
		responsesReq.Reasoning = nil
	}
	// The upstream header is forwarded by buildUpstreamRequest. Apply the same
	// Lite contract as native Responses before synthesis and OAuth transforms.
	responsesLite := openAIResponsesLiteForNormalization(account, upstreamModel, c.GetHeader(responsesLiteHeader), responsesBody)
	if responsesLite {
		recordOpenAIFinalProtocolDiagnostic(c, account, upstreamModel, c.GetHeader(responsesLiteHeader), responsesBody)
		normalized, _, normalizeErr := normalizeOpenAIResponsesLitePayloadForAccount(responsesBody, account)
		if normalizeErr != nil {
			writeOpenAIProtocolValidationError(c, normalizeErr, false)
			return nil, normalizeErr
		}
		responsesBody = normalized
	}
	if contractErr := validateOpenAIChatResponseToolContract(responsesBody); contractErr != nil {
		writeOpenAIChatConversionContractError(c, contractErr)
		return nil, contractErr
	}
	promptCachePreparation := openAIPromptCachePreparation{}
	if account.IsOpenAI() && isOpenAIGPT56OrLaterModel(upstreamModel) {
		responsesBody, promptCachePreparation, err = prepareOpenAIPromptCaching(
			responsesBody,
			upstreamModel,
			!isResponsesShape,
			account.UsesOpenAICodexProtocol(),
		)
	} else {
		responsesBody, _, err = removeOpenAIPromptCacheConfiguration(responsesBody)
	}
	if err != nil {
		return nil, fmt.Errorf("prepare GPT-5.6 prompt caching: %w", err)
	}
	// Platform automatic caching modes and breakpoints do not apply to Codex.
	// Codex may carry only an explicitly supplied native TTL.
	if account.UsesOpenAICodexProtocol() {
		promptCachePreparation.EnsureBreakpoint = false
	}

	logFields := []zap.Field{
		zap.Int64("account_id", account.ID),
		zap.String("original_model", originalModel),
		zap.String("billing_model", billingModel),
		zap.String("upstream_model", upstreamModel),
		zap.Bool("stream", clientStream),
		zap.Bool("responses_shape", isResponsesShape),
	}
	if compatPromptCacheInjected {
		logFields = append(logFields,
			zap.Bool("compat_prompt_cache_key_injected", true),
			zap.String("compat_prompt_cache_key_sha256", hashSensitiveValueForLog(promptCacheKey)),
		)
	}
	if promptCachePreparation.AutoConfigured {
		logFields = append(logFields, zap.Bool("compat_prompt_cache_explicit_prefix_enabled", true))
	}
	logger.L().Debug("openai chat_completions: model mapping applied", logFields...)

	if account.UsesOpenAICodexProtocol() {
		var reqBody map[string]any
		if err := decodeOpenAIJSONUseNumber(responsesBody, &reqBody); err != nil {
			return nil, fmt.Errorf("unmarshal for codex transform: %w", err)
		}
		isJSONObjectFormat := strings.EqualFold(strings.TrimSpace(gjson.GetBytes(responsesBody, "text.format.type").String()), "json_object")
		var synthResult *codexSynthResult
		var fpIDs *codexFingerprintIDs
		var wireProfile codexWireProfile
		var wireProfilePtr *codexWireProfile
		if isCodexOAuthAccount(account) {
			wireProfile, _ = s.codexWireProfileForRequest(c, account, body)
			wireProfilePtr = &wireProfile
			fpIDs = resolveCodexFingerprintIDsForDecodedBody(c, account, nil, reqBody)
		}
		if isCodexOAuthAccount(account) && s.codexFullSynthesisEnabled() {
			deviceProfile, _ := codexDeviceProfileForRequest(account)
			synthOptions := codexSynthOptions{
				ResponsesLite: responsesLite,
				WireProfile:   wireProfile,
				WireVersion:   s.codexSessionClientVersion(c, account, body),
				Device:        deviceProfile,
				Now:           time.Now(),
				Strict:        s.cfg != nil && s.cfg.Gateway.CodexWire.Strict,
			}
			if fpIDs != nil {
				synthOptions.TurnID = fpIDs.turnID
				synthOptions.TurnStartedMs = fpIDs.turnStartedAtUnixMs
			}
			result, synthErr := synthesizeCodexOAuthRequest(reqBody, account, upstreamModel, synthOptions)
			if result.WebSearchInjected {
				MarkOpenAIResponsesValidationSearchSource(c, OpenAIResponsesValidationSearchSynthesis)
			}
			if synthErr != nil {
				if errors.Is(synthErr, ErrCodexSynthContextWindowExceeded) {
					WriteChatCompletionsContextLengthExceeded(c, codexSynthContextLengthMessage)
					return nil, synthErr
				}
				writeChatCompletionsError(c, http.StatusBadRequest, "invalid_request_error", synthErr.Error())
				return nil, synthErr
			}
			if result.Modified {
				synthResult = &result
				markCodexSynthesized(c)
			}
		}
		synthesized := synthResult != nil && synthResult.Modified
		var execNotificationIDs map[string]bool
		if isResponsesShape && isCodexOAuthAccount(account) {
			execNotificationIDs = codexExecNotificationIDs(parseRawJSONView(responsesBody).Get("input"))
		}
		codexResult := applyCodexOAuthTransformWithOptions(reqBody, codexOAuthTransformOptions{
			ResponsesLite:                       responsesLite,
			ExecNotificationIDs:                 execNotificationIDs,
			NativeItemIDs:                       isCodexOAuthAccount(account),
			SkipDefaultInstructions:             !isResponsesShape || synthesized,
			OmitPromotedSystemMessagesFromInput: !isResponsesShape && !isJSONObjectFormat,
			WireProfile:                         wireProfilePtr,
		})
		if codexResult.WebSearchHistoryInjected {
			MarkOpenAIResponsesValidationSearchSource(c, OpenAIResponsesValidationSearchHistory)
		}
		if codexResult.Error != nil {
			writeChatCompletionsError(c, http.StatusBadRequest, "invalid_request_error", codexResult.Error.Error())
			return nil, codexResult.Error
		}
		reverse := codexResult.ToolNameReverse
		if synthResult != nil && len(synthResult.ToolNameReverse) > 0 {
			reverse = mergeCodexToolNameReverseMaps(synthResult.ToolNameReverse, reverse)
		}
		setCodexToolNameReverse(c, reverse)
		if !isResponsesShape && !synthesized {
			ensureCodexOAuthInstructionsField(reqBody)
		}
		if codexResult.NormalizedModel != "" {
			upstreamModel = codexResult.NormalizedModel
		}
		if codexResult.PromptCacheKey != "" {
			promptCacheKey = codexResult.PromptCacheKey
		} else if promptCacheKey != "" {
			reqBody["prompt_cache_key"] = promptCacheKey
		}
		applyCodexAccountIdentityClientMetadataMap(reqBody, codexAccountIdentitySource(c, account), getAPIKeyIDFromContext(c), codexClientSessionID(c))
		if isCodexOAuthAccount(account) {
			if fpIDs != nil {
				applyCodexFingerprintClientMetadata(reqBody, fpIDs)
			}
			stageCodexFingerprintIDs(c, fpIDs)
		}
		responsesBody, err = json.Marshal(reqBody)
		if err != nil {
			return nil, fmt.Errorf("remarshal after codex transform: %w", err)
		}
	}
	// Codex transforms may normalize the model after the initial mapping pass;
	// record the final slug immediately before policy/auth/upstream dispatch.
	SetOpsUpstreamModel(c, upstreamModel)

	if account.Type == AccountTypeAPIKey {
		if trimmedKey := strings.TrimSpace(promptCacheKey); trimmedKey != "" {
			var reqBody map[string]any
			if err := decodeOpenAIJSONUseNumber(responsesBody, &reqBody); err != nil {
				return nil, fmt.Errorf("unmarshal for prompt cache key injection: %w", err)
			}
			if existing, ok := reqBody["prompt_cache_key"].(string); !ok || strings.TrimSpace(existing) == "" {
				reqBody["prompt_cache_key"] = trimmedKey
				responsesBody, err = json.Marshal(reqBody)
				if err != nil {
					return nil, fmt.Errorf("remarshal after prompt cache key injection: %w", err)
				}
			}
		}
	}
	if account.UsesOpenAICodexProtocol() {
		stripped, strippedCache, stripErr := filterCodexPromptCacheConfiguration(responsesBody)
		if stripErr != nil {
			return nil, fmt.Errorf("strip Codex unsupported prompt cache fields: %w", stripErr)
		}
		if strippedCache {
			logger.L().Debug("openai chat_completions: stripped Codex-unsupported prompt cache fields",
				zap.Int64("account_id", account.ID),
				zap.String("upstream_model", upstreamModel),
			)
		}
		responsesBody = stripped
	}
	if promptCachePreparation.EnsureBreakpoint {
		responsesBody, _, err = ensureOpenAIExplicitPromptCacheBreakpoint(responsesBody)
		if err != nil {
			return nil, fmt.Errorf("add GPT-5.6 prompt cache breakpoint: %w", err)
		}
	}

	// 4b. Apply post-mapping GPT-6.3 Persistent ceiling, sampling cleanup, and OpenAI fast policy.
	if cappedBody, changed, policyErr := enforceOpenAIGPT63PersistentCeilingFromContext(ctx, account, upstreamModel, responsesBody); policyErr != nil {
		if IsReasoningEffortPolicyDenied(policyErr) {
			MarkOpsClientBusinessLimited(c, OpsClientBusinessLimitedReasonLocalPolicyDenied)
			writeChatCompletionsError(c, http.StatusForbidden, "permission_error", policyErr.Error())
		}
		return nil, policyErr
	} else if changed {
		responsesBody = cappedBody
		if responsesReq != nil && responsesReq.Reasoning != nil {
			responsesReq.Reasoning.Effort = gjson.GetBytes(responsesBody, "reasoning.effort").String()
		}
	}
	responsesBody, _, err = normalizeGPT6ResponsesSampling(responsesBody, upstreamModel)
	if err != nil {
		return nil, err
	}
	updatedBody, policyErr := s.applyOpenAIFastPolicyToBody(ctx, account, upstreamModel, responsesBody)
	if policyErr != nil {
		var blocked *OpenAIFastBlockedError
		if errors.As(policyErr, &blocked) {
			MarkOpsClientBusinessLimited(c, OpsClientBusinessLimitedReasonLocalPolicyDenied)
			writeChatCompletionsError(c, http.StatusForbidden, "permission_error", blocked.Message)
		}
		return nil, policyErr
	}
	responsesBody = updatedBody
	responsesReq.ServiceTier = normalizedOpenAIServiceTierValue(gjson.GetBytes(responsesBody, "service_tier").String())

	if validationErr := validateOpenAIOAuthFinalRequest(c, account, upstreamModel, c.GetHeader(responsesLiteHeader), responsesBody); validationErr != nil {
		writeOpenAIProtocolValidationError(c, validationErr, false)
		return nil, validationErr
	}
	// Ollama Cloud 原生 Responses 出站 clamp：与 /v1/responses 入站路径（Forward）同一
	// 判据（实际 Responses 上游为 ollama.com + 映射后的出站模型为 DeepSeek 系），在此
	// 转换路径（Chat Completions 入站 → Responses 出站）独立补齐，模型映射与服务层
	// 改写全部完成后、构建上游请求前最后一次改写 body。
	responsesBody = ollamaCloudClampResponsesMaxOutputTokensBody(account, upstreamModel, responsesBody)

	// 5. Get access token
	siwcCtx, releaseSIWC, siwcErr := s.beginOpenAISIWCGatewayRequest(ctx, c, account, responsesBody)
	if siwcErr != nil {
		return nil, siwcErr
	}
	defer releaseSIWC()
	ctx = siwcCtx
	token, _, err := s.getRequestCredential(ctx, c, account)
	if err != nil {
		return nil, fmt.Errorf("get access token: %w", err)
	}

	proxyURL := ""
	if account.ProxyID != nil && account.Proxy != nil {
		proxyURL = account.Proxy.URL()
	}

	// 6-8. Build and send the upstream request. Compatibility retries are
	// bounded per inbound request and only remove fields explicitly rejected by
	// the upstream. Client disconnect cancels the in-flight upstream stream.
	cancelUpstream := func() {}
	defer func() { cancelUpstream() }()
	var resp *http.Response
	var cacheDiagnosticAttempt *userCacheDiagnosticAttempt
	rejectedFieldRetryState := openAIResponsesRejectedFieldRetryStateForRequest(c, responsesBody)
	diagnosticUpstreamAttempt := 0
	handleResponse := func() (*OpenAIForwardResult, error) {
		defer func() {
			cancelUpstream()
			_ = resp.Body.Close()
		}()

		// 9. Handle normal response
		var nativeCapture *NativeReasoningResponseCapture
		var nativeDelivery *NativeReasoningChatCapture
		captureLimits := DefaultNativeReasoningReplayLimits()
		if nativeChat != nil && nativeChat.eligible {
			captureLimits = nativeChat.runtime.limits
			nativeCapture = NewNativeReasoningResponseCapture(resp.Body, nativeChat.runtime.limits)
			resp.Body = nativeCapture
		}
		recordChatDelivery := cacheDiagnosticAttempt != nil && (upstreamModel == nativeReasoningReplayAllUsersModel ||
			(!isResponsesShape && cacheDiagnosticAttempt.diagnostic.matchesAssistantModel(upstreamModel)))
		if nativeCapture != nil || recordChatDelivery {
			originalWriter := c.Writer
			nativeDelivery = NewNativeReasoningChatCapture(originalWriter, clientStream, captureLimits)
			if clientStream && nativeChat.canHandoffCompletedStream() {
				nativeDelivery.onCompleteWrite = func() {
					nativeChat.handoffCompletedStream(ctx, c, resp, nativeCapture)
				}
			}
			c.Writer = nativeDelivery
			defer func() { c.Writer = originalWriter }()
		}
		var result *OpenAIForwardResult
		var handleErr error
		if clientStream {
			result, handleErr = s.handleChatStreamingResponse(resp, c, account, originalModel, billingModel, upstreamModel, startTime, body)
		} else {
			result, handleErr = s.handleChatBufferedStreamingResponse(resp, c, account, originalModel, billingModel, upstreamModel, startTime)
		}
		if _, retry := asOpenAIRejectedFieldStreamRetrySignal(handleErr); retry {
			// Keep the native publication lease for the next attempt; this
			// pre-output rejection must not finish or publish the chat turn.
			return nil, handleErr
		}
		if nativeCapture != nil {
			nativeChat.finish(ctx, c, resp, nativeCapture, nativeDelivery, handleErr)
			_ = resp.Body.Close()
		}
		if recordChatDelivery {
			cacheDiagnosticAttempt.chatDelivery(c, nativeDelivery, result, handleErr, nativeChat, upstreamModel)
		}
		stampOpenAIResponsesUpstreamEndpoint(c, result)

		// cyber_policy：标记已设、error 已按 Chat Completions 格式发给客户端。丢弃 result、
		// 返回哨兵，使 handler 落入 tokens=0 免费用量行（对齐 /v1/responses），不计费、不 failover。
		if GetOpsCyberPolicy(c) != nil {
			if handleErr == nil {
				handleErr = errOpenAICyberPolicyForwarded
			}
			return nil, handleErr
		}

		// Metered failures retain the same final outbound tier/effort as success.
		// Keep the observed upstream tier separate for the existing usage-time
		// resolution; a filtered request tier must stay absent.
		if result != nil {
			if tier := resolvedOpenAIUpstreamServiceTier(c, extractOpenAIServiceTierFromBody(responsesBody)); tier != nil {
				result.ServiceTier = tier
			}
			if responsesReq.Reasoning != nil && responsesReq.Reasoning.Effort != "" {
				re := responsesReq.Reasoning.Effort
				result.ReasoningEffort = &re
			}
		}

		// Extract and save Codex usage snapshot from response headers (for OAuth accounts).
		if handleErr == nil && account.Type == AccountTypeOAuth {
			if snapshot := ParseCodexRateLimitHeaders(resp.Header); snapshot != nil {
				s.updateCodexUsageSnapshot(ctx, account.ID, snapshot)
			}
		}

		return result, handleErr
	}
	for {
		cancelUpstream()
		upstreamCtx, releaseUpstreamCtx := detachUpstreamContext(ctx)
		if clientStream {
			var cancel context.CancelFunc
			upstreamCtx, cancel = context.WithCancel(upstreamCtx)
			// 交给外层 defer 与下一轮重试负责调用。
			cancelUpstream = cancel
		}
		upstreamReq, buildErr := s.buildUpstreamRequest(upstreamCtx, c, account, responsesBody, token, true, promptCacheKey, false)
		releaseUpstreamCtx()
		if buildErr != nil {
			return nil, fmt.Errorf("build upstream request: %w", buildErr)
		}

		// Codex OAuth accounts already carry the official session-id/thread-id
		// pair from buildUpstreamRequest (a UUIDv7 per conversation); an extra
		// underscored session_id is a header the Codex CLI never sends.
		if promptCacheKey != "" && !account.UsesOpenAICodexProtocol() {
			apiKeyID := getAPIKeyIDFromContext(c)
			sessionKey := promptCacheKey
			if !compatPromptCacheTenantIsolated {
				sessionKey = isolateOpenAIUpstreamSessionID(apiKeyID, codexAccountIdentitySource(c, account), promptCacheKey)
			}
			upstreamReq.Header.Set("session_id", generateSessionUUID(sessionKey))
		}

		upstreamReq, bindErr := nativeChat.prepareRequest(ctx, c, account, token, upstreamReq)
		if nativeChat.preSendFallback(bindErr) {
			continue
		}
		if bindErr != nil {
			return nil, bindErr
		}
		cacheDiagnosticAttempt = cacheDiagnostic.upstreamRequest(account, upstreamReq)
		diagnosticUpstreamAttempt++
		resp, err = s.doOpenAIInferenceUpstream(upstreamReq, proxyURL, account, upstreamModel)
		cacheDiagnosticAttempt.upstreamResponse(resp, err)
		if nativeChat.preSendFallback(err) {
			continue
		}
		if err != nil {
			return nil, s.handleOpenAIUpstreamTransportError(ctx, c, account, err, false)
		}
		if resp.StatusCode < 400 {
			result, handleErr := withOpenAIRejectedFieldRetryAttempt(c, responsesBody, rejectedFieldRetryState, handleResponse)
			if retry, ok := asOpenAIRejectedFieldStreamRetrySignal(handleErr); ok {
				responsesBody = retry.body
				logger.L().Info("openai chat_completions: retrying rejected stream field", zap.String("reason", retry.reason))
				continue
			}
			return result, handleErr
		}

		respBody, upstreamMsg, completeErrorBody := s.readOpenAIUpstreamErrorWithCompleteness(resp)
		if completeErrorBody && isSIWCEligibilityRejection(account, resp.StatusCode, respBody) {
			_ = resp.Body.Close()
			return nil, writeSIWCGatewayEligibilityRejection(c, account, resp, false)
		}
		diagnosticBody := responsesBody
		if nativeChat != nil && nativeChat.searchReplay != nil {
			diagnosticBody = nativeChat.searchReplay.body
		}
		appendOpenAIResponsesValidationDiagnostic(c, account, diagnosticBody, respBody, resp, diagnosticUpstreamAttempt)
		if partial, err := s.meteredOpenAIHTTPOverload(c, resp, account, respBody, upstreamModel, openAIModelErrorChat); partial != nil {
			_ = resp.Body.Close()
			stampOpenAIModelErrorPartialResult(c, partial, responsesBody, originalModel, billingModel, upstreamModel, clientStream, startTime)
			return partial, err
		}
		if incompleteErr := rustCodexIncompleteRejection(resp, completeErrorBody); incompleteErr != nil {
			return nil, incompleteErr
		}
		if nativeChat.rejectedFallback(ctx, c, resp.StatusCode, respBody, completeErrorBody) {
			_ = resp.Body.Close()
			continue
		}
		if !agentIdentityTaskRecoveryWasTried(ctx) && s.isAgentIdentityAccount(ctx, account) && isAgentIdentityTaskInvalidHTTPResponse(resp.StatusCode, respBody) {
			_ = resp.Body.Close()
			expectedTaskID := account.GetCredential("task_id")
			if err := s.recoverAgentIdentityTask(ctx, account, expectedTaskID); err != nil {
				s.recordOpenAIInferenceHTTPUnauthorized(ctx, resp, respBody)
				return nil, fmt.Errorf("agent identity task recovery failed: %w", err)
			}
			recoveryPromptCacheKey := promptCacheKey
			recoveryTenantIsolated := compatPromptCacheTenantIsolated
			if compatPromptCacheInjected {
				// Re-derive an automatically generated key from the original body so
				// GPT-5.6 cache options and the stable breakpoint are prepared again.
				// The tenant-isolation flag is recomputed together with the key.
				recoveryPromptCacheKey = ""
				recoveryTenantIsolated = false
			}
			return s.forwardAsChatCompletions(markAgentIdentityTaskRecoveryTried(ctx), c, account, body, recoveryPromptCacheKey, defaultMappedModel, recoveryTenantIsolated)
		}
		if retryBody, reason, changed, retryErr := normalizeOpenAIResponsesRejectedFieldRetryBody(resp.StatusCode, responsesBody, respBody); retryErr != nil {
			_ = resp.Body.Close()
			return nil, fmt.Errorf("normalize rejected Responses field retry body: %w", retryErr)
		} else if changed && ctx.Err() == nil && !openAIStreamClientOutputStarted(c, false) && rejectedFieldRetryState.Allow(retryBody) {
			_ = resp.Body.Close()
			responsesBody = retryBody
			logger.LegacyPrintf("service.openai_gateway", "[OpenAI] Retrying chat_completions compatibility request after %s (account: %s)", reason, account.Name)
			continue
		}

		defer func() { _ = resp.Body.Close() }()
		if account.Type == AccountTypeAPIKey &&
			!account.routesByModel() &&
			openai_compat.ResolveResponsesSupport(account.Extra) == openai_compat.ResponsesSupportUnknown &&
			!isResponsesEndpointSupportedByStatus(resp.StatusCode) {
			if isResponsesShape {
				if err := codexExecNotificationConversionError(body); err != nil {
					writeOpenAIProtocolValidationError(c, err, false)
					return nil, err
				}
			}
			if isResponsesShape && !OpenAIContinuationMaySwitchAccount(body) {
				contextErr := NewOpenAIContinuationContextError(body)
				writeOpenAIContinuationContextError(c, contextErr)
				return nil, contextErr
			}
			logger.L().Info("openai chat_completions: /responses unsupported, falling back to raw chat completions",
				zap.Int64("account_id", account.ID),
				zap.Int("upstream_status", resp.StatusCode),
				zap.String("upstream_message", upstreamMsg),
			)
			return s.forwardAsRawChatCompletionsWithStartTime(ctx, c, account, body, defaultMappedModel, startTime)
		}
		responsesMode, _ := account.Extra[openai_compat.ExtraKeyResponsesMode].(string)
		if account.IsOpenAIApiKey() &&
			openai_compat.NormalizeResponsesSupportMode(responsesMode) == openai_compat.ResponsesSupportModeAuto &&
			openai_compat.ResolveResponsesSupport(account.Extra) == openai_compat.ResponsesSupportYes &&
			!isResponsesShape &&
			(ctx == nil || ctx.Err() == nil) &&
			(c.Request == nil || c.Request.Context().Err() == nil) &&
			!IsResponseCommitted(c) &&
			!c.Writer.Written() &&
			completeErrorBody &&
			isConvertedResponsesInputStringRejection(resp.StatusCode, respBody) {
			logger.L().Info("openai chat_completions: structured Responses input rejected, falling back to raw chat completions",
				zap.Int64("account_id", account.ID),
				zap.Int("upstream_status", resp.StatusCode),
			)
			return s.forwardAsRawChatCompletionsWithStartTime(ctx, c, account, body, defaultMappedModel, startTime)
		}
		if foErr := s.failoverOpenAIUpstreamHTTPError(ctx, c, account, resp, respBody, upstreamMsg, upstreamModel); foErr != nil {
			return nil, foErr
		}
		partial, terminalErr := s.handleChatCompletionsErrorResponse(resp, c, account, billingModel)
		stampOpenAIModelErrorPartialResult(c, partial, responsesBody, originalModel, billingModel, upstreamModel, clientStream, startTime)
		return partial, terminalErr
	}

}

var responsesInputStringValidationError = regexp.MustCompile(`^['"]loc['"]\s*:\s*\(\s*['"]body['"]\s*,\s*['"]input['"]\s*,\s*['"]str['"]\s*\)$`)
var responsesStringValidationMessage = regexp.MustCompile(`^['"]msg['"]\s*:\s*['"]Input should be a valid string['"]$`)
var responsesStringValidationType = regexp.MustCompile(`^['"]type['"]\s*:\s*['"]string_type['"]$`)
var responsesValidationErrors = regexp.MustCompile(`(?s)^([1-9][0-9]*) validation errors?(?: for [^\r\n:]+)?:\s*(\[.*\])$`)
var responsesInvalidInputTypeMessage = regexp.MustCompile(`(?i)^(?:Invalid type for ['"]input['"]:\s*)?Expected a string(?: for input)?, but got an (?:array|object) instead\.?$`)

func isResponsesInputStringValidationMessage(message string) bool {
	match := responsesValidationErrors.FindStringSubmatch(strings.TrimSpace(message))
	if match == nil {
		return false
	}
	entries, ok := splitResponsesValidationFields(match[2][1 : len(match[2])-1])
	count, err := strconv.Atoi(match[1])
	if !ok || err != nil || count != len(entries) {
		return false
	}
	matched := false
	for _, entry := range entries {
		if !strings.HasPrefix(entry, "{") || !strings.HasSuffix(entry, "}") {
			return false
		}
		fields, ok := splitResponsesValidationFields(entry[1 : len(entry)-1])
		if !ok {
			return false
		}
		location, message, stringType := false, false, false
		keys := make(map[string]bool, len(fields))
		for _, field := range fields {
			key, value, found := strings.Cut(field, ":")
			key = strings.TrimSpace(key)
			if !found || len(key) < 3 || (key[0] != '\'' && key[0] != '"') || key[len(key)-1] != key[0] || strings.TrimSpace(value) == "" || keys[key[1:len(key)-1]] {
				return false
			}
			keys[key[1:len(key)-1]] = true
			location = location || responsesInputStringValidationError.MatchString(field)
			message = message || responsesStringValidationMessage.MatchString(field)
			stringType = stringType || responsesStringValidationType.MatchString(field)
		}
		matched = matched || (location && message && stringType)
	}
	return matched
}

func splitResponsesValidationFields(value string) ([]string, bool) {
	var fields []string
	var brackets []byte
	var quote byte
	escaped := false
	start := 0
	for index := 0; index < len(value); index++ {
		character := value[index]
		if quote != 0 {
			if escaped {
				escaped = false
			} else if character == '\\' {
				escaped = true
			} else if character == quote {
				quote = 0
			}
			continue
		}
		switch character {
		case '\'', '"':
			quote = character
		case '{', '[', '(':
			brackets = append(brackets, character)
		case '}', ']', ')':
			if len(brackets) == 0 {
				return nil, false
			}
			opening := brackets[len(brackets)-1]
			if (character == '}' && opening != '{') || (character == ']' && opening != '[') || (character == ')' && opening != '(') {
				return nil, false
			}
			brackets = brackets[:len(brackets)-1]
		case ',':
			if len(brackets) == 0 {
				field := strings.TrimSpace(value[start:index])
				if field == "" {
					return nil, false
				}
				fields = append(fields, field)
				start = index + 1
			}
		}
	}
	if quote != 0 || len(brackets) != 0 {
		return nil, false
	}
	if field := strings.TrimSpace(value[start:]); field != "" {
		fields = append(fields, field)
	}
	return fields, len(fields) > 0
}

func isConvertedResponsesInputStringRejection(status int, responseBody []byte) bool {
	if status != http.StatusBadRequest || !json.Valid(responseBody) {
		return false
	}
	envelope := gjson.ParseBytes(responseBody)
	for _, object := range []gjson.Result{envelope, envelope.Get("error")} {
		if !object.IsObject() {
			return false
		}
		keys := make(map[string]bool)
		unambiguous := true
		object.ForEach(func(key, value gjson.Result) bool {
			name := key.String()
			if keys[name] {
				unambiguous = false
				return false
			}
			keys[name] = true
			switch name {
			case "usage", "output", "output_text", "choices", "tool_calls", "response", "status", "incomplete_details":
				unambiguous = false
			case "code":
				code := strings.ToLower(strings.TrimSpace(value.String()))
				unambiguous = code == "" || code == "invalid_type" || code == "invalid_request_error"
			case "param":
				param := strings.ToLower(strings.TrimSpace(value.String()))
				unambiguous = param == "" || param == "input"
			case "type":
				errorType := strings.ToLower(strings.TrimSpace(value.String()))
				unambiguous = errorType == "" || errorType == "invalid_type" || errorType == "invalid_request_error"
			}
			return unambiguous
		})
		if !unambiguous {
			return false
		}
	}
	message := gjson.GetBytes(responseBody, "error.message").String()
	if isResponsesInputStringValidationMessage(message) {
		return true
	}
	code := strings.ToLower(strings.TrimSpace(gjson.GetBytes(responseBody, "error.code").String()))
	typ := strings.ToLower(strings.TrimSpace(gjson.GetBytes(responseBody, "error.type").String()))
	if code != "invalid_type" && typ != "invalid_type" {
		return false
	}
	param := strings.ToLower(strings.TrimSpace(gjson.GetBytes(responseBody, "error.param").String()))
	if param != "input" {
		return false
	}
	message = strings.ToLower(strings.TrimSpace(message))
	return responsesInvalidInputTypeMessage.MatchString(message)
}

func normalizeResponsesRequestServiceTier(req *apicompat.ResponsesRequest) {
	if req == nil {
		return
	}
	req.ServiceTier = normalizedOpenAIServiceTierValue(req.ServiceTier)
}

func normalizeResponsesBodyServiceTier(body []byte) ([]byte, string, error) {
	if len(body) == 0 {
		return body, "", nil
	}
	rawServiceTier := gjson.GetBytes(body, "service_tier").String()
	if rawServiceTier == "" {
		return body, "", nil
	}
	normalizedServiceTier := normalizedOpenAIServiceTierValue(rawServiceTier)
	if normalizedServiceTier == "" {
		trimmed, err := sjson.DeleteBytes(body, "service_tier")
		return trimmed, "", err
	}
	if normalizedServiceTier == rawServiceTier {
		return body, normalizedServiceTier, nil
	}
	trimmed, err := sjson.SetBytes(body, "service_tier", normalizedServiceTier)
	return trimmed, normalizedServiceTier, err
}

func normalizedOpenAIServiceTierValue(raw string) string {
	normalized := normalizeOpenAIServiceTier(raw)
	if normalized == nil {
		return ""
	}
	return *normalized
}

func openAICompatFailedResponseMessage(resp *apicompat.ResponsesResponse) string {
	if resp == nil || resp.Error == nil {
		return ""
	}
	return strings.TrimSpace(resp.Error.Message)
}

// handleChatCompletionsErrorResponse reads an upstream error and returns it in
// OpenAI Chat Completions error format.
func (s *OpenAIGatewayService) handleChatCompletionsErrorResponse(
	resp *http.Response,
	c *gin.Context,
	account *Account,
	requestedModel ...string,
) (*OpenAIForwardResult, error) {
	return s.handleCompatErrorResponse(resp, c, account, writeChatCompletionsCompatError, requestedModel...)
}

// handleChatBufferedStreamingResponse reads all Responses SSE events from the
// upstream, finds the terminal event, converts to a Chat Completions JSON
// response, and writes it to the client.
func (s *OpenAIGatewayService) handleChatBufferedStreamingResponse(
	resp *http.Response,
	c *gin.Context,
	account *Account,
	originalModel string,
	billingModel string,
	upstreamModel string,
	startTime time.Time,
) (*OpenAIForwardResult, error) {
	requestID := resp.Header.Get("x-request-id")

	var replayGuard openAIResponseReplayGuard
	finalResponse, usage, acc, priorModels, err := s.readOpenAICompatBufferedTerminal(resp, c, account, "openai chat_completions buffered", requestID, &replayGuard)
	if err != nil || finalResponse == nil {
		cause := err
		if cause == nil {
			cause = ErrOpenAIUpstreamStreamTruncated
		}
		defer priorModels.billing.beginReadFailure(c, account, requestID, cause, false, nil)()
	}
	if priorModels.billing.overloaded || priorModels.billing.confirmedInterruption() {
		usage = priorModels.billing.metered
	}

	partialResult := func() *OpenAIForwardResult {
		responseID := ""
		if finalResponse != nil {
			responseID = finalResponse.ID
		}
		return openAICompatPartialForwardResult(c, resp, usage, responseID, originalModel, billingModel, upstreamModel, startTime)
	}
	if err != nil {
		if codextransport.IsResponse(resp) || !replayGuard.CanReplay(c) {
			var readErr *openAICompatBufferedReadError
			if errors.As(err, &readErr) && shouldClassifyOpenAIUpstreamStreamReadError(readErr.cause, c.Request.Context()) {
				recordOpenAIStreamReadFailure(c, account, requestID, readErr.cause)
				return partialResult(), newOpenAIUpstreamStreamReadError(readErr.cause)
			}
			return partialResult(), err
		}
		return nil, s.newOpenAICompatBufferedReadFailoverError(c, account, resp, requestID, err)
	}

	if finalResponse == nil {
		message := s.recordOpenAIStreamUpstreamError(c, account, false, requestID, "request_error", nil, "Upstream stream ended without a terminal response event")
		writeChatCompletionsError(c, http.StatusBadGateway, "api_error", message)
		return partialResult(), fmt.Errorf("upstream stream ended without terminal event")
	}
	observer := upstreamResponseModelObserverFromContext(c)
	if observer == nil {
		observer = beginUpstreamResponseModelObservation(c)
	}
	priorModels.apply(observer)
	observer.Observe(finalResponse.Model, true)
	observer.ObserveServiceTier(finalResponse.ServiceTier, true)
	if strings.TrimSpace(finalResponse.Status) == "failed" {
		payload, _ := json.Marshal(gin.H{"type": "response.failed", "response": finalResponse})
		if len(priorModels.failurePayload) > 0 {
			// Keep the original type/param and duplicate-key evidence. The
			// typed compatibility response intentionally retains fewer fields.
			payload = priorModels.failurePayload
			s.observeForwardedOpenAIErrorEnvelope(resp, payload)
		} else if !priorModels.verifiedModelRejection {
			markOpenAIModelUnverifiedResponse(resp)
		}
		// cyber_policy 致命不可重试：不 failover，以 Chat Completions 错误格式回写（F4），
		// 标记供 handler 事后写风控/邮件/tokens=0 用量行。
		if hit, code, msg := detectOpenAICyberPolicy(payload); hit {
			MarkOpsCyberPolicy(c, CyberPolicyMark{
				Code:           code,
				Message:        msg,
				Body:           buildCyberPolicyMarkBody(payload),
				UpstreamStatus: http.StatusOK,
				UpstreamInTok:  usage.InputTokens,
				UpstreamOutTok: usage.OutputTokens,
			})
			clientMsg := msg
			if clientMsg == "" {
				clientMsg = "Request blocked by upstream cyber-security policy"
			}
			writeChatCompletionsError(c, http.StatusBadRequest, "invalid_request_error", clientMsg)
			return nil, fmt.Errorf("openai cyber_policy: %s", msg)
		}
		message := openAICompatFailedResponseMessage(finalResponse)
		// A staged bare error followed by EOF or an interrupted read
		// cannot stand in for an authoritative rejection.
		canRetry := replayGuard.CanReplay(c) && (!codextransport.IsResponse(resp) || gjson.GetBytes(payload, "type").String() != "error")
		if len(priorModels.failurePayload) > 0 && canRetry {
			if retry := newOpenAIRejectedFieldStreamRetrySignal(c, payload); retry != nil {
				return nil, retry
			}
		}
		shouldFailover := openAIStreamFailedEventShouldFailover(payload, message)
		if strings.TrimSpace(gjson.GetBytes(payload, "type").String()) == "error" {
			shouldFailover = openAIStreamErrorEventShouldFailover(payload, message)
		}
		if canRetry && shouldFailover {
			return nil, s.newOpenAIStreamFailoverErrorWithModel(c, account, false, requestID, payload, message, upstreamModel, resp)
		}
		message = s.recordOpenAIStreamBillingError(c, account, false, requestID, "http_error", payload, message, priorModels.billing.diagnostic(false))
		if isOpenAIModelUnavailableTerminalEvent(payload) {
			s.writeOpenAIHTTPModelUnavailableTerminal(c, resp, openAIModelErrorChat)
			return partialResult(), fmt.Errorf("upstream model unavailable")
		}
		// response.failed 到达在 HTTP 200 SSE 流上，无真实 HTTP 错误码；统一走语义
		// 状态推断 + body 归一化（与 /v1/responses 路径一致），使按错误码配置的规则可命中。
		if status, errType, errMsg, matched := applyOpenAIStreamFailedErrorPassthroughRule(
			c, account.Platform, payload, message,
		); matched {
			if errMsg == "" {
				errMsg = message
			}
			MarkResponseCommitted(c)
			writeChatCompletionsError(c, status, errType, errMsg)
			return partialResult(), fmt.Errorf("upstream response failed (passthrough): %s", errMsg)
		}
		if isOpenAIContextWindowError(message, payload) {
			WriteChatCompletionsContextLengthExceeded(c, message)
			return partialResult(), fmt.Errorf("upstream response failed: %s", message)
		}
		status, errType := openAIStreamFailureStatus(payload, message), "upstream_error"
		if status == http.StatusBadRequest {
			errType = "invalid_request_error"
		}
		writeChatCompletionsError(c, status, errType, message)
		return partialResult(), fmt.Errorf("upstream response failed: %s", message)
	}
	if strings.TrimSpace(finalResponse.Status) == "completed" {
		logOpenAISuccessMissingUsage(c.Request.Context(), c, account, resp, &usage, "response.completed", false)
	}

	if requiresBillableGrokChatUsage(account, billingModel, upstreamModel, finalResponse.Model) && !hasBillableGrokChatUsage(usage) {
		upstreamRequestID := firstNonEmpty(requestID, resp.Header.Get("xai-request-id"))
		return nil, newGrokMissingUsageFailoverError(c, account, upstreamRequestID)
	}

	// When the terminal event has an empty output array, reconstruct from
	// accumulated delta events so the client receives the full content.
	acc.SupplementResponseOutput(finalResponse)

	chatResp := apicompat.ResponsesToChatCompletions(finalResponse, originalModel)
	s.bindHTTPResponseAccount(c.Request.Context(), c, account, finalResponse.ID)

	if s.responseHeaderFilter != nil {
		responseheaders.WriteFilteredHeaders(c.Writer.Header(), resp.Header, s.responseHeaderFilter)
	}
	// 非流式响应必须为标准 JSON。上游被强制流式，其响应头 Content-Type 为
	// text/event-stream，会经 WriteFilteredHeaders 透传进来；而 c.JSON 走 Gin 的
	// writeContentType 仅在头不存在时才设置，无法覆盖。这里显式 Set 强制改回 JSON，
	// 否则下游"看头判流式"的中间层（如 new-api）会把本应聚合的 JSON 当成 SSE 处理。
	c.Writer.Header().Set("Content-Type", "application/json; charset=utf-8")
	c.JSON(http.StatusOK, chatResp)

	result := &OpenAIForwardResult{
		RequestID:                     requestID,
		ResponseID:                    finalResponse.ID,
		UpstreamHeaders:               resp.Header,
		Usage:                         usage,
		Model:                         originalModel,
		BillingModel:                  billingModel,
		UpstreamModel:                 upstreamModel,
		UpstreamResponseModel:         observedUpstreamResponseModel(c),
		UpstreamResponseModelConflict: observedUpstreamResponseModelConflict(c),
		UpstreamResponseServiceTier:   observedUpstreamResponseServiceTier(c),
		Stream:                        false,
		Duration:                      time.Since(startTime),
	}
	// Grok chat bridge: bill native search tools found in the terminal Responses body.
	if account != nil && account.IsGrok() && finalResponse != nil {
		if body, err := json.Marshal(finalResponse); err == nil {
			if n := countGrokNativeSearchCallsFromJSONBytes(body); n > 0 {
				result.SearchCount = n
			}
		}
	}
	return result, nil
}

func (s *OpenAIGatewayService) newOpenAICompatBufferedReadFailoverError(
	c *gin.Context,
	account *Account,
	resp *http.Response,
	requestID string,
	err error,
	replayBoundary ...OpsReplayBoundary,
) error {
	var readErr *openAICompatBufferedReadError
	if !errors.As(err, &readErr) || readErr == nil || errors.Is(readErr.cause, bufio.ErrTooLong) {
		return err
	}
	var requestContext context.Context
	if c != nil && c.Request != nil {
		requestContext = c.Request.Context()
	}
	if !shouldClassifyOpenAIUpstreamStreamReadError(readErr.cause, requestContext) {
		return err
	}

	classifiedErr := newOpenAIUpstreamStreamReadError(readErr.cause)
	code, message, ok := OpenAIUpstreamStreamReadErrorDetails(classifiedErr)
	if !ok {
		return err
	}
	payload, _ := json.Marshal(gin.H{
		"error": gin.H{
			"type":    "upstream_error",
			"code":    code,
			"message": message,
		},
	})
	failoverErr := s.newOpenAIStreamFailoverErrorWithModelAndReplayBoundary(c, account, false, requestID, payload, message, "", replayBoundary, resp)
	// 保留稳定错误码，确保重试耗尽后客户端和错误透传规则仍能识别传输故障。
	failoverErr.ResponseBody = payload
	return failoverErr
}

// handleChatStreamingResponse reads Responses SSE events from upstream,
// converts each to Chat Completions SSE chunks, and writes them to the client.
func (s *OpenAIGatewayService) handleChatStreamingResponse(
	resp *http.Response,
	c *gin.Context,
	account *Account,
	originalModel string,
	billingModel string,
	upstreamModel string,
	startTime time.Time,
	requestBody []byte,
) (*OpenAIForwardResult, error) {
	requestID := resp.Header.Get("x-request-id")
	writeStreamHeaders := s.newStreamHeaderWriter(c, resp.Header)

	state := apicompat.NewResponsesEventToChatState()
	state.Model = originalModel
	state.XAIServerSideSearch = account != nil && account.IsGrok()
	// 网关作为计费链路的一环，不能把下游 usage 输出绑定到客户端是否显式请求。
	// raw Chat Completions 直转路径已经强制透出 usage，这里保持同样行为，避免级联代理计费为 0。
	state.IncludeUsage = true

	var usage OpenAIUsage
	usageSource := OpsReplayUsageAbsent
	billing := newOpenAIOverloadBilling(account)
	var streamedBilling strings.Builder
	var firstTokenMs *int
	lastVisibleAt := time.Now()
	grokDeadlineWarned := false
	lastGrokProgressMinute := 0
	var grokAbortErr error
	clientDisconnected := false
	clientOutputStarted := false
	var replayGuard openAIResponseReplayGuard
	pendingSSE := make([]string, 0, 4)
	refusalBodyLen := len(requestBody)
	if account != nil && account.IsGrok() {
		refusalBodyLen = 0
	}
	refusalDetector := newOpenAIChatSilentRefusalDetector(refusalBodyLen)
	var streamFailoverErr *UpstreamFailoverError
	var streamNonFailoverErr error
	terminalEventType := ""
	responseID := ""
	var pendingBareError []byte
	var overloadTimer *time.Timer
	var overloadClosed chan struct{}
	defer func() {
		if overloadTimer != nil && !overloadTimer.Stop() {
			<-overloadClosed
		}
	}()
	settlingBareError := false
	oauthStream := isCodexOAuthAccount(account)
	streamReadFailureCode := ""
	streamReadRetryRequested := false
	replayBoundarySnapshot := func(retryRequested bool) []OpsReplayBoundary {
		if !oauthStream {
			return nil
		}
		return []OpsReplayBoundary{{
			UpstreamProgressObserved: replayGuard.progressed,
			ClientOutputStarted:      clientOutputStarted,
			TerminalSeen:             terminalEventType != "",
			UsageSource:              usageSource,
			RetryRequested:           retryRequested,
		}}
	}
	defer func() {
		if !oauthStream || streamReadFailureCode == "" {
			return
		}
		// Fixed categories and booleans only: no payloads, IDs, transport URLs,
		// or credentials. A retry candidate is not a final request failure.
		logger.FromContext(c.Request.Context()).Info("openai chat_completions stream replay boundary",
			zap.String("code", streamReadFailureCode),
			zap.Bool("upstream_progress_observed", replayGuard.progressed),
			zap.Bool("client_output_started", clientOutputStarted),
			zap.Bool("terminal_seen", terminalEventType != ""),
			zap.String("usage_source", string(usageSource)),
			zap.Bool("retry_requested", streamReadRetryRequested),
		)
	}()
	// Grok chat bridge reuses Responses SSE; count native search tools for surcharge.
	searchCount := 0
	streamSearchSeen := make(map[string]struct{})
	countSearch := account != nil && account.IsGrok()
	observer := upstreamResponseModelObserverFromContext(c)
	if observer == nil {
		observer = beginUpstreamResponseModelObservation(c)
	}

	scanner := s.newUpstreamSSEScanner(resp.Body, resp.Header)

	streamInterval := s.codexStreamIdleTimeout(account)
	grokStream := account != nil && account.IsGrok()
	grokEffort := ""
	if grokStream {
		if effort := extractOpenAIReasoningEffortFromBody(requestBody, upstreamModel, billingModel, originalModel); effort != nil {
			grokEffort = *effort
		}
		cfgSec := 0
		if s.cfg != nil {
			cfgSec = s.cfg.Gateway.GrokStreamDataIntervalTimeout
		}
		streamInterval = resolveGrokChatStreamIdleTimeout(cfgSec, grokEffort)
	}
	// Grok idle is measured against model progress; keepalive bytes from the
	// upstream (vendor pings, comments) must not keep a stalled turn alive.
	var grokProgress *grokStreamProgress
	idleCheckInterval := streamInterval
	if grokStream {
		grokProgress = newGrokStreamProgress(time.Now())
		idleCheckInterval = grokStreamIdleCheckInterval(streamInterval)
	}
	var intervalTicker *time.Ticker
	if idleCheckInterval > 0 {
		intervalTicker = time.NewTicker(idleCheckInterval)
		defer intervalTicker.Stop()
	}
	var intervalCh <-chan time.Time
	if intervalTicker != nil {
		intervalCh = intervalTicker.C
	}

	prepareUsage := func() {
		if billing.overloaded || billing.confirmedInterruption() {
			if usageSource == OpsReplayUsageEstimated {
				return
			}
			usage = billing.metered
			if billing.skipEstimate() {
				return
			}
		}
		hadTokens := openAIUsageHasTokens(&usage)
		applyEstimatedOpenAIUsageIfMissing(&usage, originalModel, requestBody, streamedBilling.String())
		if !hadTokens && openAIUsageHasTokens(&usage) {
			usageSource = OpsReplayUsageEstimated
		}
	}
	resultWithUsage := func() *OpenAIForwardResult {
		prepareUsage()
		if billing.skipEstimate() {
			// Every settlement path, including asynchronous retries, requires
			// a result. Do not enqueue a per-request fee for an empty overload.
			return nil
		}
		out := &OpenAIForwardResult{
			EstimatedUsage:                usageSource == OpsReplayUsageEstimated,
			RequestID:                     requestID,
			ResponseID:                    responseID,
			UpstreamHeaders:               resp.Header,
			Usage:                         usage,
			Model:                         originalModel,
			BillingModel:                  billingModel,
			UpstreamModel:                 upstreamModel,
			UpstreamResponseModel:         observedUpstreamResponseModel(c),
			UpstreamResponseModelConflict: observedUpstreamResponseModelConflict(c),
			UpstreamResponseServiceTier:   observedUpstreamResponseServiceTier(c),
			Stream:                        true,
			Duration:                      time.Since(startTime),
			FirstTokenMs:                  firstTokenMs,
		}
		if searchCount > 0 {
			out.SearchCount = searchCount
		}
		return out
	}
	observeReplayState := func(payload []byte, eventType string) {
		replayGuard.Observe(payload, eventType)
		if !settlingBareError {
			billing.observe(payload, eventType)
			if billing.effectiveOutput {
				replayGuard.progressed = true
			}
		}
		s.parseSSEUsageBytesWithType(payload, eventType, &usage)
		if strings.Contains(string(payload), `"usage"`) {
			if _, ok := extractOpenAIUsageFromJSONBytes(payload); ok {
				usageSource = OpsReplayUsageUpstream
			}
		}
		if isOpenAICompatResponsesTerminalEvent(eventType) && json.Valid(payload) {
			terminalEventType = strings.TrimSpace(eventType)
		}
	}

	processDataLine := func(payload string) bool {
		rawPayload := []byte(payload)
		payload = string(restoreCodexToolNamesFromContext(c, []byte(payload)))
		if !billing.enabled && !grokStream && firstTokenMs == nil {
			ms := int(time.Since(startTime).Milliseconds())
			firstTokenMs = &ms
		}
		if countSearch {
			searchCount += countGrokNativeSearchCallsInSSEDataDedup([]byte(payload), streamSearchSeen)
			searchCount = grokSearchCountWithTerminalUsage(searchCount, []byte(payload))
		}

		var event apicompat.ResponsesStreamEvent
		if err := json.Unmarshal([]byte(payload), &event); err != nil {
			eventType := effectiveOpenAISSEEventType(rawPayload, "")
			if !gjson.ValidBytes(rawPayload) {
				billing.uncertain = true
			}
			if billing.enabled && (eventType == "error" || eventType == "response.failed") && isOpenAIUpstreamCapacityShedEvent(rawPayload) {
				// Invalid counters must not turn a valid overload envelope into
				// an ordinary interrupted stream eligible for estimation.
				event = apicompat.ResponsesStreamEvent{Type: eventType}
			} else {
				if billing.enabled {
					// A typed decoder failure cannot erase valid raw evidence of work.
					observeReplayState(rawPayload, eventType)
				}
				logger.L().Warn("openai chat_completions stream: failed to parse event",
					zap.Error(err),
					zap.String("request_id", requestID),
				)
				return false
			}
		}
		if billing.enabled && event.Type == "" && gjson.GetBytes(rawPayload, "error").IsObject() && isOpenAIUpstreamCapacityShedEvent(rawPayload) {
			event.Type = "error"
		}
		grokProgress.ObserveEvent(event.Type, []byte(payload))
		observer.ObserveOpenAI([]byte(payload), event.Type)
		observeReplayState([]byte(payload), event.Type)
		if firstTokenMs == nil && billing.effectiveOutput && event.Type != "error" && event.Type != "response.failed" {
			ms := int(time.Since(startTime).Milliseconds())
			firstTokenMs = &ms
		}
		refusalDetector.ObservePayload([]byte(payload))
		if grokStream && grokAbortErr == nil && grokChatWindowFuseExceeded(usage, []byte(payload)) {
			grokAbortErr = fmt.Errorf("%s: %s", grokChatReasoningWindowCode, grokChatReasoningWindowMsg)
			return true
		}
		if isOpenAIStreamedBillingDelta(event.Type) && event.Delta != "" {
			_, _ = streamedBilling.WriteString(event.Delta)
		}

		// A bare overload can be paired with a metered response.failed.
		// Reuse the bounded staging and EOF/timeout handling for that pair.
		stageOverload := billing.overloaded && event.Type == "error" && len(rawPayload) <= 64*1024
		if !settlingBareError && (stageOverload || shouldStageOpenAICompatParameterError(account, rawPayload)) {
			pendingBareError = append(pendingBareError[:0], rawPayload...)
			if stageOverload && overloadTimer == nil {
				// The provider may keep sending heartbeats instead of closing the
				// stream. Bound the wait for a paired terminal even with idle checks
				// disabled. Join the closer before returning ownership to the caller.
				stream := resp.Body
				overloadClosed = make(chan struct{})
				overloadTimer = time.AfterFunc(openAIWSErrorSettlementTimeout, func() {
					defer close(overloadClosed)
					_ = stream.Close()
				})
			}
			return false
		}
		if strings.TrimSpace(event.Type) != "error" && isOpenAICompatResponsesTerminalEvent(event.Type) {
			pendingBareError = nil
		}
		isTerminalEvent := isOpenAICompatResponsesTerminalEvent(event.Type)
		if isTerminalEvent {
			terminalEventType = strings.TrimSpace(event.Type)
			if event.Response != nil && event.Response.ID != "" {
				responseID = event.Response.ID
				s.bindHTTPResponseAccount(c.Request.Context(), c, account, responseID)
			}
			if event.Usage != nil {
				retainOpenAITerminalUsage(&usage, copyOpenAIUsageFromResponsesUsage(event.Usage))
			}
			if event.Response != nil && event.Response.Usage != nil {
				retainOpenAITerminalUsage(&usage, copyOpenAIUsageFromResponsesUsage(event.Response.Usage))
			}
		}
		if strings.TrimSpace(event.Type) == "response.failed" || strings.TrimSpace(event.Type) == "error" {
			payloadBytes := []byte(payload)
			message := extractOpenAISSEErrorMessage(payloadBytes)
			if hit, code, msg := detectOpenAICyberPolicy(payloadBytes); hit {
				// cyber_policy 致命且不可重试：不 failover。下发标准 error chunk +
				// [DONE]，让程序化客户端可感知并停止重试（F4）；标记供 handler 事后
				// 写风控/邮件。
				MarkOpsCyberPolicy(c, CyberPolicyMark{
					Code:           code,
					Message:        msg,
					Body:           buildCyberPolicyMarkBody(payloadBytes),
					UpstreamStatus: http.StatusOK,
					UpstreamInTok:  usage.InputTokens,
					UpstreamOutTok: usage.OutputTokens,
				})
				if !clientDisconnected {
					// 被 refusal 检测扣留的 pendingSSE 有意丢弃——cyber 拦截优先于部分内容下发。
					writeStreamHeaders()
					clientMsg := msg
					if clientMsg == "" {
						clientMsg = "Request blocked by upstream cyber-security policy"
					}
					if _, err := fmt.Fprint(c.Writer, buildChatStreamErrorSSE(code, clientMsg)); err == nil {
						_, _ = fmt.Fprint(c.Writer, "data: [DONE]\n\n")
						if fl, ok := c.Writer.(http.Flusher); ok {
							fl.Flush()
						}
					}
					// 无条件置位：成功路径防 finalizeStream 重复 [DONE]；写失败意味着连接已不可写，
					// finalizeStream 的 [DONE] 同样发不出去，统一抑制。
					clientDisconnected = true
				}
				return true
			}
			shouldFailover := openAIStreamFailedEventShouldFailover(payloadBytes, message)
			canRetry := !clientOutputStarted && replayGuard.CanReplay(c) && (!settlingBareError || !codextransport.IsResponse(resp))
			if canRetry {
				if retry := newOpenAIRejectedFieldStreamRetrySignal(c, rawPayload); retry != nil {
					streamNonFailoverErr = retry
					return true
				}
			}
			if strings.TrimSpace(event.Type) == "error" {
				shouldFailover = openAIStreamErrorEventShouldFailover(payloadBytes, message)
			}
			if canRetry && shouldFailover {
				streamFailoverErr = s.newOpenAIStreamFailoverErrorWithModel(c, account, false, requestID, payloadBytes, message, upstreamModel, resp)
				return true
			}
			s.handleOpenAIStreamTerminalAccountSideEffectsForResponse(c, account, payloadBytes, message, resp, resp.Header, upstreamModel)
			if billing.enabled {
				billing.terminal = "upstream_failure"
				prepareUsage()
			}
			message = s.recordOpenAIStreamBillingError(c, account, false, requestID, "http_error", payloadBytes, message, billing.diagnostic(usageSource == OpsReplayUsageEstimated))
			if isOpenAIModelUnavailableTerminalEvent(payloadBytes) {
				if !clientDisconnected {
					s.writeOpenAIHTTPModelUnavailableTerminal(c, resp, openAIModelErrorChat)
					clientOutputStarted = true
				}
				streamNonFailoverErr = fmt.Errorf("upstream model unavailable")
				return true
			}
			defaultStatus, defaultErrType, defaultMsg := openAIStreamFailureStatus(payloadBytes, message), "upstream_error", message
			if defaultStatus == http.StatusBadRequest {
				defaultErrType = "invalid_request_error"
			}
			defaultCode := ""
			if isOpenAIContextWindowError(message, payloadBytes) {
				defaultStatus, defaultErrType, defaultCode = http.StatusBadRequest, "invalid_request_error", OpenAIContextLengthExceededCode
			}
			// 统一走语义状态推断 + body 归一化（与 /v1/responses 路径一致），
			// 使按错误码配置的透传规则可命中。
			if status, errType, errMsg, matched := applyOpenAIStreamFailedErrorPassthroughRule(
				c, account.Platform, payloadBytes, message,
			); matched {
				if errMsg == "" {
					errMsg = defaultMsg
				}
				defaultStatus, defaultErrType, defaultMsg = status, errType, errMsg
				MarkResponseCommitted(c)
			}
			errorObject := gin.H{
				"type":    defaultErrType,
				"message": defaultMsg,
			}
			if defaultCode != "" {
				errorObject["code"] = defaultCode
			}
			errorPayload, _ := json.Marshal(gin.H{"error": errorObject})
			if c != nil && c.Writer != nil && !c.Writer.Written() {
				if defaultCode == OpenAIContextLengthExceededCode {
					WriteChatCompletionsContextLengthExceeded(c, defaultMsg)
				} else {
					writeChatCompletionsError(c, defaultStatus, defaultErrType, defaultMsg)
				}
				clientOutputStarted = true
			} else if c != nil && c.Writer != nil && !clientDisconnected {
				MarkOpsStreamFailure(c, defaultErrType, defaultCode, defaultMsg, defaultStatus)
				if _, err := fmt.Fprintf(c.Writer, "data: %s\n\n", errorPayload); err != nil {
					clientDisconnected = true
					logger.L().Info("openai chat_completions stream: client disconnected while writing upstream error",
						zap.String("request_id", requestID),
					)
				}
			}
			if !clientDisconnected {
				c.Writer.Flush()
			}
			streamNonFailoverErr = fmt.Errorf("upstream response failed: %s", message)
			return true
		}

		chunks := apicompat.ResponsesEventToChatChunks(&event, state)
		if !clientDisconnected {
			for _, chunk := range chunks {
				refusalDetector.ObserveChatChunk(chunk)
				sse, err := apicompat.ChatChunkToSSE(chunk)
				if err != nil {
					logger.L().Warn("openai chat_completions stream: failed to marshal chunk",
						zap.Error(err),
						zap.String("request_id", requestID),
					)
					continue
				}
				// response.created produces only an assistant-role chunk. Keep it
				// private until model output or a terminal, so lifecycle metadata
				// alone does not commit an otherwise safe OAuth recovery.
				stageMetadata := oauthStream && openAIStreamEventIsMetadata(event.Type) && !replayGuard.progressed
				if !clientOutputStarted && (stageMetadata || !refusalDetector.ShouldReleaseClientOutput()) {
					pendingSSE = append(pendingSSE, sse)
					continue
				}
				if !clientOutputStarted {
					writeStreamHeaders()
					for _, pending := range pendingSSE {
						if _, err := fmt.Fprint(c.Writer, pending); err != nil {
							clientDisconnected = true
							logger.L().Info("openai chat_completions stream: client disconnected while flushing pending chunks",
								zap.String("request_id", requestID),
							)
							break
						}
					}
					pendingSSE = pendingSSE[:0]
					clientOutputStarted = !clientDisconnected
					if clientDisconnected {
						break
					}
				}
				if _, err := fmt.Fprint(c.Writer, sse); err != nil {
					clientDisconnected = true
					logger.L().Info("openai chat_completions stream: client disconnected, continuing to drain upstream for billing",
						zap.String("request_id", requestID),
					)
					break
				}
			}
		}
		if grokStream && grokChatChunksHaveVisibleDelta(chunks) {
			lastVisibleAt = time.Now()
			if firstTokenMs == nil {
				ms := int(time.Since(startTime).Milliseconds())
				firstTokenMs = &ms
			}
		}
		if len(chunks) > 0 && !clientDisconnected && clientOutputStarted {
			c.Writer.Flush()
		}
		return isTerminalEvent || grokAbortErr != nil
	}

	writeGrokChatAbort := func(code, message string) {
		if clientDisconnected || c == nil || c.Writer == nil {
			return
		}
		writeStreamHeaders()
		for _, chunk := range grokChatAbortTerminalChunks(state, originalModel, message, grokChatAbortFinishReason(code)) {
			sse, err := apicompat.ChatChunkToSSE(chunk)
			if err != nil {
				continue
			}
			if _, err := fmt.Fprint(c.Writer, sse); err != nil {
				clientDisconnected = true
				return
			}
		}
		if _, err := fmt.Fprint(c.Writer, "data: [DONE]\n\n"); err != nil {
			clientDisconnected = true
			return
		}
		c.Writer.Flush()
		// The turn is closed; the handler must not append event: error
		// after [DONE].
		MarkResponseCommitted(c)
		clientDisconnected = true
		clientOutputStarted = true
	}
	writeGrokChatHeartbeat := func(text string) {
		if clientDisconnected || (refusalDetector.Enabled() && !clientOutputStarted) {
			return
		}
		writeStreamHeaders()
		chunk := grokChatReasoningHeartbeatChunk(state, originalModel, text)
		sse, err := apicompat.ChatChunkToSSE(chunk)
		if err != nil {
			return
		}
		if _, err := fmt.Fprint(c.Writer, sse); err != nil {
			clientDisconnected = true
			return
		}
		c.Writer.Flush()
		clientOutputStarted = true
		lastVisibleAt = time.Now()
	}

	finalizeStream := func() (*OpenAIForwardResult, error) {
		if grokAbortErr != nil {
			code := grokChatReasoningIdleTimeoutCode
			msg := grokAbortErr.Error()
			switch {
			case strings.Contains(msg, grokChatReasoningDeadlineCode):
				code = grokChatReasoningDeadlineCode
				msg = grokChatReasoningDeadlineAbortMsg
			case strings.Contains(msg, grokChatReasoningWindowCode):
				code = grokChatReasoningWindowCode
				msg = grokChatReasoningWindowMsg
			case strings.Contains(msg, grokChatReasoningUpstreamCutCode):
				code = grokChatReasoningUpstreamCutCode
				msg = grokChatReasoningUpstreamCutMsg
			case strings.Contains(msg, grokChatGatewayRestartCode):
				code = grokChatGatewayRestartCode
				msg = grokChatGatewayRestartMsg
			}
			writeGrokChatAbort(code, grokChatAbortUserMessage(code, msg))
			return resultWithUsage(), grokAbortErr
		}
		if streamFailoverErr != nil {
			if c == nil || c.Writer == nil || !c.Writer.Written() {
				return nil, streamFailoverErr
			}
			return resultWithUsage(), streamFailoverErr
		}
		if streamNonFailoverErr != nil {
			if _, retry := asOpenAIRejectedFieldStreamRetrySignal(streamNonFailoverErr); retry {
				return nil, streamNonFailoverErr
			}
			return resultWithUsage(), streamNonFailoverErr
		}
		if finalChunks := apicompat.FinalizeResponsesChatStream(state); len(finalChunks) > 0 && !clientDisconnected {
			for _, chunk := range finalChunks {
				refusalDetector.ObserveChatChunk(chunk)
				sse, err := apicompat.ChatChunkToSSE(chunk)
				if err != nil {
					continue
				}
				if !clientOutputStarted && !refusalDetector.ShouldReleaseClientOutput() {
					pendingSSE = append(pendingSSE, sse)
					continue
				}
				if !clientOutputStarted {
					writeStreamHeaders()
					for _, pending := range pendingSSE {
						if _, err := fmt.Fprint(c.Writer, pending); err != nil {
							clientDisconnected = true
							logger.L().Info("openai chat_completions stream: client disconnected during pending final flush",
								zap.String("request_id", requestID),
							)
							break
						}
					}
					pendingSSE = pendingSSE[:0]
					clientOutputStarted = !clientDisconnected
					if clientDisconnected {
						break
					}
				}
				if _, err := fmt.Fprint(c.Writer, sse); err != nil {
					clientDisconnected = true
					logger.L().Info("openai chat_completions stream: client disconnected during final flush",
						zap.String("request_id", requestID),
					)
					break
				}
			}
		}
		if !clientDisconnected && !clientOutputStarted {
			if refusalDetector.IsSilentRefusal() {
				return nil, newOpenAISilentRefusalFailoverError(c, account, requestID)
			}
			if len(pendingSSE) > 0 {
				writeStreamHeaders()
				for _, pending := range pendingSSE {
					if _, err := fmt.Fprint(c.Writer, pending); err != nil {
						clientDisconnected = true
						logger.L().Info("openai chat_completions stream: client disconnected during final pending flush",
							zap.String("request_id", requestID),
						)
						break
					}
				}
				pendingSSE = pendingSSE[:0]
				clientOutputStarted = !clientDisconnected
			}
		}
		// Send [DONE] sentinel
		if !clientDisconnected {
			writeStreamHeaders()
			if _, err := fmt.Fprint(c.Writer, "data: [DONE]\n\n"); err != nil {
				clientDisconnected = true
				logger.L().Info("openai chat_completions stream: client disconnected during done flush",
					zap.String("request_id", requestID),
				)
			}
			clientOutputStarted = !clientDisconnected
		}
		if !clientDisconnected {
			c.Writer.Flush()
		}
		logOpenAISuccessMissingUsage(c.Request.Context(), c, account, resp, &usage, terminalEventType, clientDisconnected)
		return resultWithUsage(), nil
	}

	handleScanErr := func(err error) {
		if !oauthStream && err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
			logger.FromContext(c.Request.Context()).Warn("openai chat_completions stream: read error",
				zap.Error(err),
				zap.String("upstream_request_id", requestID),
			)
		}
	}
	readFailover := func(cause error) *UpstreamFailoverError {
		// The handler owns the shared retry budget. Do not introduce an inner
		// retry loop or bypass its response-commit boundary (including keepalives).
		if codextransport.IsResponse(resp) || !oauthStream || clientDisconnected || clientOutputStarted || terminalEventType != "" ||
			IsResponseCommitted(c) || (c.Writer != nil && c.Writer.Written()) || !replayGuard.CanReplay(c) {
			return nil
		}
		err := s.newOpenAICompatBufferedReadFailoverError(c, account, resp, requestID, &openAICompatBufferedReadError{cause: cause}, replayBoundarySnapshot(true)...)
		var failover *UpstreamFailoverError
		if errors.As(err, &failover) {
			streamReadRetryRequested = true
			return failover
		}
		return nil
	}
	settleBareError := func() bool {
		if len(pendingBareError) == 0 {
			return false
		}
		payload := pendingBareError
		pendingBareError = nil
		settlingBareError = true
		if c.Request.Context().Err() != nil {
			clientDisconnected = true
		}
		defer func() { settlingBareError = false }()
		processDataLine(string(payload))
		return true
	}
	missingTerminalErr := func() (*OpenAIForwardResult, error) {
		if settleBareError() {
			return finalizeStream()
		}
		defer billing.beginReadFailure(c, account, requestID, ErrOpenAIUpstreamStreamTruncated, clientDisconnected, &usage)()
		streamReadFailureCode = OpenAIUpstreamStreamTruncatedCode
		if failover := readFailover(ErrOpenAIUpstreamStreamTruncated); failover != nil {
			// In particular, do not estimate/bill a request that may be replayed.
			return nil, failover
		}
		result := resultWithUsage()
		if !clientDisconnected {
			recordOpenAIStreamReadFailure(c, account, requestID, ErrOpenAIUpstreamStreamTruncated, replayBoundarySnapshot(false)...)
		}
		return result, fmt.Errorf("stream usage incomplete: missing terminal event")
	}
	failStreamRead := func(err error, parser *openAICompatSSEFrameParser) (*OpenAIForwardResult, error) {
		streamReadFailureCode, _ = classifyOpenAIUpstreamStreamReadError(err)
		if billing.enabled {
			// Scanner can deliver a complete data line and then a read error
			// before the blank frame delimiter. Observe it without publishing
			// an incomplete frame or interpreting it as a successful response.
			if frame, ok := parser.Finish(); ok {
				payload := []byte(openAICompatPayloadWithEventType(frame.Data, frame.EventType))
				observeReplayState(payload, effectiveOpenAISSEEventType(payload, frame.EventType))
			}
		}
		if settleBareError() {
			return finalizeStream()
		}
		defer billing.beginReadFailure(c, account, requestID, err, clientDisconnected, &usage)()
		handleScanErr(err)
		if clientDisconnected || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return resultWithUsage(), fmt.Errorf("stream usage incomplete: %w", err)
		}
		if grokStream && clientOutputStarted {
			grokAbortErr = fmt.Errorf("%s: %s", grokChatReasoningUpstreamCutCode, grokChatReasoningUpstreamCutMsg)
			return finalizeStream()
		}
		if failover := readFailover(err); failover != nil {
			return nil, failover
		}
		result := resultWithUsage()
		recordOpenAIStreamReadFailure(c, account, requestID, err, replayBoundarySnapshot(false)...)
		return result, newOpenAIUpstreamStreamReadError(err)
	}
	processFrame := func(frame openAICompatSSEFrame) bool {
		payload := openAICompatPayloadWithEventType(frame.Data, frame.EventType)
		if strings.TrimSpace(payload) == "[DONE]" {
			return false
		}
		return processDataLine(payload)
	}

	// Determine keepalive interval
	keepaliveInterval := time.Duration(0)
	if s.cfg != nil && s.cfg.Gateway.StreamKeepaliveInterval > 0 {
		keepaliveInterval = time.Duration(s.cfg.Gateway.StreamKeepaliveInterval) * time.Second
	}

	// No keepalive: fast synchronous path
	if streamInterval <= 0 && keepaliveInterval <= 0 {
		var parser openAICompatSSEFrameParser
		for scanner.Scan() {
			line := scanner.Text()
			frame, ok := parser.AddLine(line)
			if !ok {
				continue
			}
			if strings.TrimSpace(frame.Data) == "[DONE]" {
				return missingTerminalErr()
			}
			if processFrame(frame) {
				return finalizeStream()
			}
		}
		if err := scanner.Err(); err != nil {
			return failStreamRead(err, &parser)
		}
		if frame, ok := parser.Finish(); ok {
			if strings.TrimSpace(frame.Data) == "[DONE]" {
				return missingTerminalErr()
			}
			if processFrame(frame) {
				return finalizeStream()
			}
		}
		return missingTerminalErr()
	}

	// With keepalive: goroutine + channel + select
	type scanEvent struct {
		line string
		err  error
	}
	events := make(chan scanEvent, 16)
	done := make(chan struct{})
	var lastReadAt int64
	atomic.StoreInt64(&lastReadAt, time.Now().UnixNano())
	queueBudget := newSSEQueueBudget(s.cfg)
	sendEvent := func(ev scanEvent) bool {
		if !queueBudget.acquire(len(ev.line), done) {
			return false
		}
		select {
		case events <- ev:
			return true
		case <-done:
			queueBudget.release(len(ev.line))
			return false
		}
	}
	go func() {
		defer close(events)
		for scanner.Scan() {
			atomic.StoreInt64(&lastReadAt, time.Now().UnixNano())
			if !sendEvent(scanEvent{line: scanner.Text()}) {
				return
			}
		}
		if err := scanner.Err(); err != nil {
			_ = sendEvent(scanEvent{err: err})
		}
	}()
	defer close(done)

	var keepaliveTicker *time.Ticker
	if keepaliveInterval > 0 {
		keepaliveTicker = time.NewTicker(keepaliveInterval)
		defer keepaliveTicker.Stop()
	}
	var keepaliveCh <-chan time.Time
	if keepaliveTicker != nil {
		keepaliveCh = keepaliveTicker.C
	}
	lastDataAt := time.Now()
	var parser openAICompatSSEFrameParser
	grokHeartbeatInterval := keepaliveInterval
	if grokStream && grokHeartbeatInterval <= 0 {
		grokHeartbeatInterval = grokChatReasoningHeartbeatInterval
	}
	var grokHeartbeatTicker *time.Ticker
	var grokHeartbeatCh <-chan time.Time
	if grokStream && keepaliveInterval <= 0 && grokHeartbeatInterval > 0 {
		grokHeartbeatTicker = time.NewTicker(grokHeartbeatInterval)
		defer grokHeartbeatTicker.Stop()
		grokHeartbeatCh = grokHeartbeatTicker.C
	}

	var grokDrainCh <-chan struct{}
	if grokStream {
		grokDrainCh = GatewayDraining()
	}

	checkGrokWallClock := func() bool {
		if !grokStream || grokAbortErr != nil || clientDisconnected {
			return false
		}
		elapsed := time.Since(startTime)
		if elapsed >= grokChatWallClockAbort {
			grokAbortErr = fmt.Errorf("%s: %s", grokChatReasoningDeadlineCode, grokChatReasoningDeadlineAbortMsg)
			return true
		}
		if !grokDeadlineWarned && elapsed >= grokChatWallClockWarn {
			grokDeadlineWarned = true
			writeGrokChatHeartbeat(grokChatReasoningDeadlineWarnText)
		}
		return false
	}
	maybeWriteGrokHeartbeat := func() {
		if !grokStream || grokAbortErr != nil || clientDisconnected {
			return
		}
		if refusalDetector.Enabled() && !clientOutputStarted {
			return
		}
		if grokHeartbeatInterval > 0 && time.Since(lastVisibleAt) < grokHeartbeatInterval {
			return
		}
		elapsed := time.Since(startTime)
		if elapsed >= grokChatReasoningProgressInterval {
			minute := int(elapsed / grokChatReasoningProgressInterval)
			if minute > lastGrokProgressMinute {
				lastGrokProgressMinute = minute
				writeGrokChatHeartbeat(grokChatReasoningProgressText(elapsed))
				return
			}
		}
		writeGrokChatHeartbeat(grokChatReasoningHeartbeatMark)
	}

	for {
		select {
		case ev, ok := <-events:
			if ok {
				queueBudget.release(len(ev.line))
			}
			if !ok {
				if frame, ok := parser.Finish(); ok {
					if strings.TrimSpace(frame.Data) == "[DONE]" {
						return missingTerminalErr()
					}
					if processFrame(frame) {
						return finalizeStream()
					}
				}
				return missingTerminalErr()
			}
			if ev.err != nil {
				return failStreamRead(ev.err, &parser)
			}
			lastDataAt = time.Now()
			line := ev.line
			grokProgress.ObserveLine(line)
			frame, ok := parser.AddLine(line)
			if !ok {
				continue
			}
			if strings.TrimSpace(frame.Data) == "[DONE]" {
				return missingTerminalErr()
			}
			if processFrame(frame) {
				return finalizeStream()
			}

		case <-intervalCh:
			now := time.Now()
			lastRead := time.Unix(0, atomic.LoadInt64(&lastReadAt))
			if grokStream {
				// Measure against model progress, not raw bytes, so keepalive
				// frames cannot postpone the deadline indefinitely.
				idle := grokStreamEffectiveIdle(streamInterval, clientDisconnected)
				if grokProgress.SinceProgress(now) < idle {
					continue
				}
				detail := grokProgress.Summary(now, lastRead)
				_ = resp.Body.Close()
				if clientDisconnected {
					logger.L().Warn("openai chat_completions stream: grok drain stopped after client disconnect",
						zap.String("request_id", requestID),
						zap.String("model", originalModel),
						zap.Duration("idle", idle),
						zap.String("detail", detail),
					)
					return resultWithUsage(), fmt.Errorf("stream usage incomplete after timeout")
				}
				recordGrokStreamIdle(c, account, requestID, idle, detail)
				var idleCtx context.Context
				if c != nil && c.Request != nil {
					idleCtx = c.Request.Context()
				}
				s.tempUnscheduleGrok(idleCtx, account, grokStreamIdleCooldown, "grok stream idle timeout")
				if !clientOutputStarted && replayGuard.CanReplay(c) {
					return resultWithUsage(), grokStreamIdleFailoverError(account, idle)
				}
				grokAbortErr = fmt.Errorf("%s: %s", grokChatReasoningIdleTimeoutCode, grokStreamIdleMessage(idle))
				return finalizeStream()
			}
			if now.Sub(lastRead) < streamInterval {
				continue
			}
			// A complete data line may already carry real usage even when
			// the final blank delimiter never arrived before the idle timeout.
			if billing.enabled {
				if frame, ok := parser.Finish(); ok {
					payload := []byte(openAICompatPayloadWithEventType(frame.Data, frame.EventType))
					observeReplayState(payload, effectiveOpenAISSEEventType(payload, frame.EventType))
				}
			}
			defer billing.beginReadFailure(c, account, requestID, context.DeadlineExceeded, clientDisconnected, &usage)()
			if clientDisconnected {
				return resultWithUsage(), fmt.Errorf("stream usage incomplete after timeout")
			}
			if settleBareError() {
				return finalizeStream()
			}
			logger.L().Warn("openai chat_completions stream: data interval timeout",
				zap.String("request_id", requestID),
				zap.String("model", originalModel),
				zap.Duration("interval", streamInterval),
			)
			return resultWithUsage(), fmt.Errorf("stream data interval timeout")

		case <-keepaliveCh:
			if checkGrokWallClock() {
				return finalizeStream()
			}
			if grokStream {
				maybeWriteGrokHeartbeat()
				continue
			}
			if clientDisconnected {
				continue
			}
			if refusalDetector.Enabled() && !clientOutputStarted {
				continue
			}
			if time.Since(lastDataAt) < keepaliveInterval {
				continue
			}
			// Send SSE comment as keepalive
			writeStreamHeaders()
			if _, err := fmt.Fprint(c.Writer, ":\n\n"); err != nil {
				logger.L().Info("openai chat_completions stream: client disconnected during keepalive",
					zap.String("request_id", requestID),
				)
				clientDisconnected = true
				continue
			}
			c.Writer.Flush()
		case <-grokHeartbeatCh:
			if checkGrokWallClock() {
				return finalizeStream()
			}
			maybeWriteGrokHeartbeat()

		case <-grokDrainCh:
			// Server shutdown: end the turn with a normal terminal chunk so
			// the client finishes instead of seeing ECONNRESET. Before any
			// output the client gets an ordinary retryable error.
			_ = resp.Body.Close()
			if !clientOutputStarted {
				return resultWithUsage(), fmt.Errorf("%s: %s", grokChatGatewayRestartCode, grokChatGatewayRestartMsg)
			}
			grokAbortErr = fmt.Errorf("%s: %s", grokChatGatewayRestartCode, grokChatGatewayRestartMsg)
			return finalizeStream()
		}
	}
}

// writeChatCompletionsError writes an error response in OpenAI Chat Completions format.
func writeChatCompletionsError(c *gin.Context, statusCode int, errType, message string) {
	MarkResponseCommitted(c)
	c.JSON(statusCode, gin.H{
		"error": gin.H{
			"type":    errType,
			"message": message,
		},
	})
}

// buildChatStreamErrorSSE builds one SSE data frame carrying an OpenAI chat
// streaming error object. Used when the stream must terminate with a visible
// error (e.g. upstream cyber_policy), so programmatic clients stop retrying.
// Marshal 失败的兜底会丢弃 message 原文，仅保留 code 与固定提示。
func buildChatStreamErrorSSE(code, message string) string {
	payload, err := json.Marshal(gin.H{
		"error": gin.H{
			"type":    "invalid_request_error",
			"code":    code,
			"message": message,
		},
	})
	if err != nil {
		return "data: {\"error\":{\"type\":\"invalid_request_error\",\"code\":\"" + code + "\",\"message\":\"upstream error\"}}\n\n"
	}
	return "data: " + string(payload) + "\n\n"
}
