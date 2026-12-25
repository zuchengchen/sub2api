package service

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"github.com/Wei-Shaw/sub2api/internal/pkg/codextransport"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/httputil"
	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai_compat"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

func shouldForwardOpenAIResponsesPromptCacheOptions(account *Account, model string, options gjson.Result) bool {
	if account == nil || !account.IsOpenAI() || !isOpenAIGPT56OrLaterModel(model) || !options.IsObject() {
		return false
	}

	fields := options.Map()
	if mode, ok := fields["mode"]; ok {
		if mode.Type != gjson.String || (mode.String() != "implicit" && mode.String() != "explicit") {
			return false
		}
	}
	for name := range fields {
		if name != "mode" && name != "ttl" {
			return false
		}
	}
	if ttl, ok := fields["ttl"]; ok && (ttl.Type != gjson.String || ttl.String() != "30m") {
		return false
	}
	return true
}

func filterOpenAIResponsesPromptCacheConfiguration(account *Account, model string, body []byte) ([]byte, bool, error) {
	if !strings.Contains(string(body), "prompt_cache_") {
		return body, false, nil
	}
	// Codex accepts native TTL-only options, but not Platform modes or
	// breakpoints. Keep the two contracts separate.
	if account != nil && account.UsesOpenAICodexProtocol() {
		filtered, changed, err := filterCodexPromptCacheConfiguration(body)
		if err != nil {
			return nil, false, fmt.Errorf("filter prompt cache configuration: %w", err)
		}
		return filtered, changed, nil
	}
	options := gjson.GetBytes(body, "prompt_cache_options")
	modelSupportsPromptCache := account != nil && account.IsOpenAI() && isOpenAIGPT56OrLaterModel(model)
	if modelSupportsPromptCache && (!options.Exists() || shouldForwardOpenAIResponsesPromptCacheOptions(account, model, options)) {
		return body, false, nil
	}
	filtered, changed, err := removeOpenAIPromptCacheConfiguration(body)
	if err != nil {
		return nil, false, fmt.Errorf("filter prompt cache configuration: %w", err)
	}
	return filtered, changed, nil
}

func isOpenAIGPT56OrLaterModel(model string) bool {
	normalized := canonicalizeOpenAIModelAliasSpelling(model)
	if !strings.HasPrefix(normalized, "gpt-") {
		return false
	}
	version := strings.TrimPrefix(normalized, "gpt-")
	if suffixIndex := strings.IndexByte(version, '-'); suffixIndex >= 0 {
		version = version[:suffixIndex]
	}
	parts := strings.Split(version, ".")
	if len(parts) == 0 || len(parts) > 2 {
		return false
	}
	major, err := strconv.Atoi(parts[0])
	if err != nil || major < 5 {
		return false
	}
	if major > 5 {
		return true
	}
	if len(parts) != 2 {
		return false
	}
	minor, err := strconv.Atoi(parts[1])
	return err == nil && minor >= 6
}

// Forward forwards request to OpenAI API
func (s *OpenAIGatewayService) Forward(ctx context.Context, c *gin.Context, account *Account, body []byte) (*OpenAIForwardResult, error) {
	if err := account.ValidateInitialProxy(); err != nil {
		return nil, s.handleOpenAIUpstreamTransportError(ctx, c, account, err, false)
	}
	if exhausted := s.quotaCooldownFailure(account); exhausted != nil {
		return nil, exhausted
	}
	if err := validateRetiredOpenAIRequestModel(account, gjson.GetBytes(body, "model").String(), isOpenAIResponsesCompactPath(c), ""); err != nil {
		writeOpenAIResponsesErrorJSON(c, http.StatusNotFound, gin.H{"error": gin.H{"type": "invalid_request_error", "code": "model_not_found", "message": err.Error()}})
		return nil, err
	}
	if err := s.CheckOpenAIAstraModelPolicy(ctx, account, gjson.GetBytes(body, "model").String()); err != nil {
		return nil, err
	}
	if responsesWebSearchEnabled(ctx, c, account, s.settingService, s.channelService) {
		return forwardHostedResponsesWebSearch(ctx, c, account, body, func(next []byte) (*OpenAIForwardResult, error) {
			return s.forwardWithoutHostedWebSearch(ctx, c, account, next)
		}, mergeOpenAIWebSearchResult, executeResponsesWebSearch)
	}
	s.bindMissingReasoningSource(c, account, body)
	next, err := normalizeResponsesWebSearchHistory(c, body, false)
	if err != nil {
		writeResponsesWebSearchRequestError(c, err)
		return nil, err
	}
	return s.forwardWithoutHostedWebSearch(ctx, c, account, next)
}

func (s *OpenAIGatewayService) forwardWithoutHostedWebSearch(ctx context.Context, c *gin.Context, account *Account, body []byte) (*OpenAIForwardResult, error) {
	var tiboRun *openAITiboRun
	result, err := s.forwardOpenAIResponsesAttempt(ctx, c, account, body, &tiboRun)
	s.finishOpenAITiboRun(tiboRun, result, err)
	return result, err
}

// forwardOpenAIResponsesAttempt is one Forward attempt on account. When Tibo
// route selection applies it stores the route plan in *tiboRunOut so Forward
// can stamp the result after any return path.
func (s *OpenAIGatewayService) forwardOpenAIResponsesAttempt(ctx context.Context, c *gin.Context, account *Account, body []byte, tiboRunOut **openAITiboRun) (attemptResult *OpenAIForwardResult, attemptErr error) {
	beginOpenAIResponsesValidation(c, body)
	originalHTTPBody := body
	var httpFallbackSelected, httpFallbackStarted bool
	var inputProof OpenAIContinuationReplayProof
	if account != nil && account.Platform == PlatformOpenAI {
		inputProof = AnalyzeOpenAIContinuationReplayProof(body)
		if err := validateOpenAIContinuationInputProof(inputProof); err != nil {
			writeOpenAIContinuationContextError(c, err)
			return nil, err
		}
	}
	if err := s.validateOpenAIResponseAuthOwner(ctx, c, account, gjson.GetBytes(body, "previous_response_id").String()); err != nil {
		writeOpenAIResponseAuthOwnerError(c, err)
		return nil, err
	}
	var err error
	account, err = s.prepareAuthConnection(ctx, c, account, account, gjson.GetBytes(body, "model").String())
	if err != nil {
		return nil, err
	}
	defer func() {
		if attemptResult != nil {
			attemptResult.AuthConnectionID = account.AuthConnectionID
		}
	}()
	traceOpenAIInbound(ctx, c, account, body)
	var initialInputEffort string
	if account.IsOpenAIApiKey() {
		initialInputEffort = latestResponsesInputEffort(body)
	}
	setOpenAIImageOutputRequest(c, body)
	beginUpstreamResponseModelObservation(c)
	ClearActualOpenAIUpstreamEndpoint(c)
	// The handler reuses one context and response writer across failover
	// attempts; routing records from a previous account must not describe
	// this attempt.
	resetOpenAIRouteRecord(c)
	forceHTTPResponses := false
	if !forceHTTPResponses && shouldForwardOpenAIResponsesViaRawChatCompletions(account) {
		SetActualOpenAIUpstreamEndpoint(c, "/v1/chat/completions")
	}
	if account.IsOpenAI() {
		requested := gjson.GetBytes(body, "model").String()
		compact := isOpenAIResponsesCompactPath(c) && !shouldForwardOpenAIResponsesViaRawChatCompletions(account)
		model := resolveOpenAIAccountUpstreamModelForRequest(account, requested, compact)
		if compact {
			if fallback := s.resolveOpenAICompactFallbackModel(account, requested); fallback != "" {
				model = fallback
			}
		}
		normalized, _, err := normalizeOpenAIExplicitNoneFromContext(ctx, account, model, body)
		if err == nil {
			normalized, err = normalizeGPT63ResponsesRequest(normalized, model)
		}
		if err != nil {
			if StopOpenAICompactSSEKeepaliveCommitted(c) || (c.Writer.Written() && strings.HasPrefix(c.Writer.Header().Get("Content-Type"), "text/event-stream")) {
				MarkResponseCommitted(c)
				writeOpenAICompactSSEFailureMessage(c, http.StatusBadRequest, "invalid_request_error", err.Error())
			} else if _, invalidEffort := err.(*openAIReasoningEffortValidationError); invalidEffort {
				writeOpenAIProtocolValidationError(c, err, false)
			} else {
				writeOpenAIResponsesFallbackError(c, http.StatusBadRequest, "invalid_request_error", err.Error())
			}
			return nil, err
		}
		body = normalized
	}
	filteredBody, filterErr := filterOpenAIResponsesNoneReasoningEffortForAccount(account, body)
	if filterErr != nil {
		return nil, filterErr
	}
	body = s.rewriteOpenAIClientLocalTimeForRequest(c, account, filteredBody)
	clearGrokResponsesClientToolMapping(c)
	clearOpenAIResponsesClientToolMapping(c)
	clearOpenAIResponsesNamespaceNames(c)
	setCodexToolNameReverse(c, nil)
	rememberOpenAIResponsesClientInstructions(c, body)
	if _, err := s.prepareCodexAccountIdentitySource(ctx, c, account); err != nil {
		return nil, err
	}
	restoreClientSession := stageCodexHTTPClientSession(c, account, body)
	defer restoreClientSession()
	s.codexWireProfileForRequest(c, account, body)
	startTime := time.Now()
	body, stripErr := StripOpenAIImageGenerationToolsForGroup(apiKeyGroup(getAPIKeyFromContext(c)), body)
	if stripErr != nil {
		return nil, stripErr
	}
	// 固定渠道映射后的请求级 canonical body；账号 normalize/strip 不得改写跨 failover hint。
	canonicalImageIntentBody := body
	// 账号策略剥离只影响本次 attempt，之后按剥离后的 body 重算本次的生图意图。
	body, accountStrippedImageTools, stripErr := stripOpenAIImageGenerationToolsForAccount(account, body)
	if stripErr != nil {
		return nil, stripErr
	}

	restrictionResult := s.detectCodexClientRestriction(c, account, body)
	apiKeyID := getAPIKeyIDFromContext(c)
	wsDecision := s.getOpenAIWSProtocolResolver().Resolve(account)
	wsSessionScope := resolveOpenAIWSSessionScope(c, account, body)
	if wsSessionScope.Ephemeral {
		defer s.clearOpenAIWSSessionDisabled(wsSessionScope)
	}
	// 执行作用域必须取自客户端原始身份：后面的账号 namespace 改写与指纹收敛会改掉
	// 请求体里的 client_metadata / prompt_cache_key，用改写后的值取键会让不同会话
	// 落到同一个键，也会与 WS 接入路径按原始报文算出的键对不上。
	// Tibo 的 HTTP 路由也按同一原始会话绑定，普通 HTTP 请求无需额外扫描。
	tiboRoute := s.openAITiboRouteApplies(account)
	var wsExecutionScope string
	if tiboRoute || wsDecision.Transport == OpenAIUpstreamTransportResponsesWebsocketV2 {
		wsExecutionScope, _ = resolveOpenAIWSExecutionScope(c, body, apiKeyID)
	}
	logCodexCLIOnlyDetection(ctx, c, account, apiKeyID, restrictionResult, body)
	if restrictionResult.Enabled && !restrictionResult.Matched {
		MarkOpsClientBusinessLimited(c, OpsClientBusinessLimitedReasonLocalPolicyDenied)
		writeOpenAIResponsesErrorJSON(c, http.StatusForbidden, gin.H{
			"error": gin.H{
				"type":    "forbidden_error",
				"message": CodexClientRestrictionMessage(restrictionResult),
			},
		})
		return nil, errors.New("codex_cli_only restriction: only codex official clients are allowed")
	}
	if account.usesManagedBPS() {
		if err := validateOpenAIConnectionKind(account); err != nil {
			return nil, err
		}
		if openAIInferenceAccountDisabled(account) {
			return nil, withOpenAICredentialFailureAccount(errOpenAIInferenceAccountDisabled, account)
		}
		return s.forwardExcelBPS(ctx, c, account, body, startTime)
	}
	if account.IsSIWCEnabled() {
		return s.forwardOpenAISIWCGatewayRequest(ctx, c, account, body, startTime)
	}
	managedModel := strings.TrimSpace(gjson.GetBytes(body, "model").String())
	managedNonReasoning := false
	if managedModel != "" {
		managedModel = normalizeOpenAIModelForUpstream(account, resolveOpenAIForwardModel(account, managedModel, ""))
		managedBody, enforced, managedErr := enforceOpenAICompatibleNonReasoning(account, managedModel, body, openAICompatibleWireResponses)
		if managedErr != nil {
			return nil, managedErr
		}
		managedNonReasoning = enforced
		body = managedBody
	}

	// Tibo routing (openai_tibo_route*.go): HTTP is selected by Tibo verdict.
	// Healthy HTTP stays on HTTP; otherwise the request still uses plain HTTP.
	var tiboRun *openAITiboRun
	if tiboRoute {
		tiboRun = s.newOpenAITiboRun(ctx, c, account, body, wsExecutionScope)
		*tiboRunOut = tiboRun
	}

	normalizedBody, normalized, err := normalizeOpenAICodexCompactReasoningEffortForAccount(c, account, body)
	if err != nil {
		return nil, err
	}
	if normalized {
		body = normalizedBody
	}
	bodyValidated := isOpenAIRequestBodyJSONValidated(c)
	legacyIngressBody, legacyIngressChanged, legacyIngressErr := normalizeOpenAIResponsesLegacyIngressValidated(s.cfg, body, bodyValidated)
	if legacyIngressErr != nil {
		return nil, legacyIngressErr
	}
	if legacyIngressChanged {
		body = legacyIngressBody
	}
	// 在分流到 passthrough / Codex transform / 原生 ChatCompletions 之前统一修正
	// 显式为 null 的工具 Schema type，否则 upstream 的 400 会被归一成可重试的 502，
	// 同一份坏定义在账号池里反复重放。
	if sanitizedToolBody, toolSchemaSanitized, toolSchemaErr := sanitizeOpenAIResponsesToolSchemasForPlatform(body, account.Platform); toolSchemaErr != nil {
		return nil, toolSchemaErr
	} else if toolSchemaSanitized {
		body = sanitizedToolBody
	}
	if account.IsOpenAIOAuthLike() {
		reasoningBody, reasoningChanged, reasoningErr := normalizeOpenAIResponsesReasoningMode(body, resolveOpenAIForwardModel(account, gjson.GetBytes(body, "model").String(), ""))
		if reasoningErr != nil {
			return nil, fmt.Errorf("normalize OpenAI Responses reasoning.mode: %w", reasoningErr)
		}
		if reasoningChanged {
			body = reasoningBody
		}
	}
	_, liteModel := resolveOpenAIForwardMappedModels(account, gjson.GetBytes(body, "model").String(), isOpenAIResponsesCompactPath(c))
	if isOpenAIResponsesCompactPath(c) {
		if fallback := s.resolveOpenAICompactFallbackModel(account, gjson.GetBytes(body, "model").String()); fallback != "" {
			liteModel = fallback
		}
	}
	liteHeader := strings.TrimSpace(c.GetHeader(responsesLiteHeader))
	responsesLite := openAIResponsesLiteForNormalization(account, liteModel, liteHeader, body)
	if responsesLite {
		recordOpenAIFinalProtocolDiagnostic(c, account, liteModel, liteHeader, body)
		liteBody, changed, liteErr := normalizeOpenAIResponsesLitePayloadForAccount(body, account)
		if liteErr != nil {
			writeOpenAIProtocolValidationError(c, liteErr, false)
			return nil, liteErr
		}
		if changed {
			body = liteBody
		}
	}
	// Only OpenAI OAuth accounts opt HTTP clients into the account-controlled WS bridge.
	// Custom API-key relays keep their HTTP upstream contract.
	if GetOpenAIClientTransport(c) == OpenAIClientTransportHTTP &&
		(!account.IsOpenAI() || !account.IsOpenAIOAuthLike()) {
		wsDecision = openAIWSHTTPDecision("http_relay_preserved")
	}
	compactPath := isOpenAIResponsesCompactPath(c)
	if compactPath {
		// The compact endpoint is unary HTTP, not a WS response.create turn.
		wsDecision = openAIWSHTTPDecision("compact_http")
	}
	var disabledReason string
	if wsDecision.Transport == OpenAIUpstreamTransportResponsesWebsocket || wsDecision.Transport == OpenAIUpstreamTransportResponsesWebsocketV2 {
		ctx, disabledReason = s.beginOpenAIWSSessionRequest(ctx, c, wsSessionScope, body, time.Now())
	}
	if disabledReason != "" {
		wsDecision = openAIWSHTTPDecision("ws_session_disabled:" + disabledReason)
		logOpenAIWSModeInfo(
			"ws_session_disabled_skip account_id=%d reason=%s",
			account.ID,
			normalizeOpenAIWSLogValue(disabledReason),
		)
		if c != nil {
			c.Set("openai_ws_session_disabled_reason", disabledReason)
		}
	}
	// Cookie mode is a separately validated HTTP/WS -> WS route. Its explicit
	// account/model opt-in also overrides legacy HTTP passthrough settings.
	// Compaction turns (legacy /compact and native v2 compaction_trigger) stay
	// off Cookie WS: that route has no verified compaction contract, and an
	// empty compaction stream is fatal for Codex ("expected exactly one
	// compaction output item, got 0").
	cookieWS := false
	if tiboRun != nil {
		tiboRun.commit(c, openAITiboRouteHTTP)
	}
	cookieWSHTTPFallback := false
	passthroughEnabled := account.IsOpenAIPassthroughEnabled() && !cookieWS && !cookieWSHTTPFallback
	if shouldFlattenOpenAIResponsesNamespaces(account, wsDecision.Transport, passthroughEnabled, compactPath) {
		body, err = flattenOpenAIResponsesNamespaces(c, body)
		if err != nil {
			setOpsUpstreamError(c, http.StatusBadRequest, err.Error(), "")
			writeOpenAIResponsesErrorJSON(c, http.StatusBadRequest, gin.H{"error": gin.H{
				"type": "invalid_request_error", "message": err.Error(), "param": openAIProtocolValidationParam(err),
			}})
			return nil, err
		}
	}
	if shouldStripOpenAIResponsesInputNamespaces(account, wsDecision.Transport, passthroughEnabled) &&
		bytes.Contains(body, openAIResponsesNamespaceFieldBytes) {
		keepToolCallNamespaces := shouldKeepOpenAIResponsesToolCallNamespaces(
			account, wsDecision.Transport, passthroughEnabled, compactPath, body,
		)
		keepExternalMessageNamespaces := shouldKeepOpenAIResponsesExternalMessageNamespaces(
			account, wsDecision.Transport, passthroughEnabled, compactPath,
		)
		body, err = stripOpenAIResponsesInputNamespacesWithOptions(body, openAIResponsesInputNamespaceStripOptions{
			keepToolCallNamespaces:        keepToolCallNamespaces,
			keepExternalMessageNamespaces: keepExternalMessageNamespaces,
		})
		if err != nil {
			setOpsUpstreamError(c, http.StatusBadRequest, err.Error(), "")
			writeOpenAIResponsesErrorJSON(c, http.StatusBadRequest, gin.H{"error": gin.H{
				"type": "invalid_request_error", "message": err.Error(), "param": "input",
			}})
			return nil, err
		}
	}

	nativeCNResponses := account.UsesNativeCNResponses()
	nativeDeepSeekResponses := account.Platform == PlatformDeepseek && nativeCNResponses
	if nativeDeepSeekResponses && account.Type == AccountTypeAPIKey && !compactPath &&
		needsOpenAIResponsesClientToolAdaptation(body) {
		adaptedBody, mapping, adaptErr := adaptOpenAIResponsesClientTools(body)
		if adaptErr != nil {
			writeOpenAIChatConversionContractError(c, adaptErr)
			return nil, fmt.Errorf("adapt DeepSeek Responses client tools: %w", adaptErr)
		}
		body = adaptedBody
		setOpenAIResponsesClientToolMapping(c, mapping)
	}

	originalBody := body
	requestView := newOpenAIRequestView(body)
	rememberOpenCodeInboundSessionFromView(c, requestView)
	reqModel, reqStream, promptCacheKey := requestView.Model, requestView.Stream, requestView.PromptCacheKey
	originalModel := reqModel
	MarkOpenAIResponsesClientStream(c, reqStream)

	if account.Platform == PlatformGrok {
		return s.forwardGrokResponses(ctx, c, account, body, originalModel, reqStream, startTime)
	}

	// Check the input before store=false compatibility may remove replay-only
	// fields. Chat-only accounts use their independent conversion contract.
	if !shouldForwardOpenAIResponsesViaRawChatCompletions(account) {
		if validationErr := validateOpenAIReasoningReplay(body, account); validationErr != nil {
			writeOpenAIProtocolValidationError(c, validationErr, false)
			return nil, validationErr
		}
	}
	if account.IsOpenAIApiKey() {
		apiKeyBodyChanged := false
		if !responsesLite && requestView.HasParallelToolCalls {
			if normalized, changed, normalizeErr := normalizeOpenAIParallelToolCallsWithoutTools(body, responsesLite); normalizeErr != nil {
				return nil, normalizeErr
			} else if changed {
				body = normalized
				originalBody = normalized
				apiKeyBodyChanged = true
			}
		}
		if compactPath || requestView.StoreIsFalse {
			if normalized, changed, normalizeErr := normalizeOpenAIAPIKeyStoreFalseReasoningReplay(body, compactPath); normalizeErr != nil {
				return nil, normalizeErr
			} else if changed {
				body = normalized
				originalBody = normalized
				apiKeyBodyChanged = true
			}
		}
		if apiKeyBodyChanged {
			requestView = newOpenAIRequestView(body)
			reqModel, reqStream, promptCacheKey = requestView.Model, requestView.Stream, requestView.PromptCacheKey
			originalModel = reqModel
		}
	}

	// 上游协议统一由 resolveUpstreamProtocol 判定（按模型分流时带上游模型目录）。OpenAI API Key 账号只会落到
	// Responses / Chat Completions，上面的归一化对两条路径都生效。
	routingModel := upstreamRoutingModel(account, body, "")
	if account.IsOpenCodeGo() && IsOpenCodeUnsupportedModel(routingModel) {
		return nil, writeOpenCodeUnsupportedModelError(c, false, routingModel)
	}
	upstreamProtocol := s.resolveUpstreamProtocolFor(ctx, account, APIProtocolResponses, routingModel)
	if upstreamProtocol != APIProtocolResponses {
		if err := codexExecNotificationConversionError(body); err != nil {
			writeOpenAIProtocolValidationError(c, err, false)
			return nil, err
		}
	}
	switch upstreamProtocol {
	case APIProtocolAnthropic:
		// Responses 客户端 × Anthropic 上游：转成 Anthropic 请求走原生端点。不能落到
		// raw-CC 分支——其 URL 构造会把 anthropic base 当 CC base 用。
		// 账号映射未命中时以去除首尾空白的请求模型兜底，计费名与上游模型名一致。
		return s.forwardResponsesViaNativeAnthropic(ctx, c, account, body, reqModel)
	case APIProtocolChatCompletions:
		return s.forwardResponsesViaRawChatCompletions(ctx, c, account, body, startTime)
	}
	if gjson.GetBytes(body, "stop").Exists() {
		body, err = sjson.DeleteBytes(body, "stop")
		if err != nil {
			return nil, fmt.Errorf("remove stop from Responses request: %w", err)
		}
		originalBody = body
		requestView = newOpenAIRequestView(body)
	}
	SetActualOpenAIUpstreamEndpoint(c, openAIResponsesUpstreamEndpoint)
	if account.IsOpenAI() && (account.IsOpenAIApiKey() || account.IsOpenAIOAuthLike()) {
		sanitizedBody, changed, sanitizeErr := sanitizeOpenAIResponsesInputItemIDsWithAccountInput(body, requestView.Input, account)
		if sanitizeErr != nil {
			return nil, fmt.Errorf("sanitize OpenAI Responses input item IDs: %w", sanitizeErr)
		}
		if changed {
			body = sanitizedBody
			originalBody = sanitizedBody
			requestView = newOpenAIRequestView(sanitizedBody)
			reqModel, reqStream, promptCacheKey = requestView.Model, requestView.Stream, requestView.PromptCacheKey
			originalModel = reqModel
		}
	}

	compatMessagesBridge := isOpenAICompatMessagesBridgePromptCacheKey(requestView.PromptCacheKey) ||
		bytes.Contains(body, []byte(openAICompatClaudeCodeTodoGuardMarker))
	setOpenAICompatMessagesBridgeContext(c, compatMessagesBridge)
	// Detect Codex ≥ 0.162 base instructions on the original body: later
	// normalization strips internal_chat_message_metadata_passthrough, which is
	// the only marker of that input item.
	inputCarriesBaseInstructions := codexInputCarriesBaseInstructions(body)

	officialCodexClient := openai.IsCodexOfficialClientByHeaders(c.GetHeader("User-Agent"), c.GetHeader("originator"))
	// An official client with a custom model_provider strips the
	// model.base_instructions marker but still sends its base prompt as a
	// leading developer message; that request already owns its prompt.
	officialClientOwnsPrompt := officialCodexClient && codexInputLeadsWithDeveloperMessage(body)
	isCodexCLI := officialCodexClient || (s.cfg != nil && s.cfg.Gateway.ForceCodexCLI)
	codexImageGenerationExplicitToolPolicy := codexImageGenerationExplicitToolPolicyAllow
	if isCodexCLI {
		codexImageGenerationExplicitToolPolicy = account.CodexImageGenerationExplicitToolPolicy()
	}
	if c != nil {
		c.Set("openai_ws_transport_decision", string(wsDecision.Transport))
		c.Set("openai_ws_transport_reason", wsDecision.Reason)
	}
	if wsDecision.Transport == OpenAIUpstreamTransportResponsesWebsocketV2 {
		logOpenAIWSModeDebug(
			"selected account_id=%d account_type=%s transport=%s reason=%s model=%s stream=%v",
			account.ID,
			account.Type,
			normalizeOpenAIWSLogValue(string(wsDecision.Transport)),
			normalizeOpenAIWSLogValue(wsDecision.Reason),
			reqModel,
			reqStream,
		)
	}
	// 当前仅支持 WSv2；WSv1 命中时直接返回错误，避免出现“配置可开但行为不确定”。
	if wsDecision.Transport == OpenAIUpstreamTransportResponsesWebsocket {
		if c != nil {
			MarkOpsClientBusinessLimited(c, OpsClientBusinessLimitedReasonLocalFeatureGate)
			writeOpenAIResponsesErrorJSON(c, http.StatusBadRequest, gin.H{
				"error": gin.H{
					"type":    "invalid_request_error",
					"message": "OpenAI WSv1 is temporarily unsupported. Please enable responses_websockets_v2.",
				},
			})
		}
		return nil, errors.New("openai ws v1 is temporarily unsupported; use ws v2")
	}
	if passthroughEnabled {
		attemptImageIntentInvalidated := accountStrippedImageTools
		if isCodexCLI && codexImageGenerationExplicitToolPolicy == codexImageGenerationExplicitToolPolicyStrip {
			strippedBody, changed, stripErr := stripOpenAIImageGenerationToolsFromRawPayload(body)
			if stripErr != nil {
				return nil, stripErr
			}
			if changed {
				body = strippedBody
				originalBody = strippedBody
				attemptImageIntentInvalidated = true
				logger.LegacyPrintf("service.openai_gateway", "[OpenAI] Stripped /responses image_generation tool for Codex client by account policy")
			}
		}
		// 透传分支只需要轻量提取字段，避免热路径全量 Unmarshal。
		mappedModel := resolveOpenAIForwardModel(account, reqModel, "")
		promptCacheModel := resolveOpenAIAccountUpstreamModelForRequest(account, reqModel, compactPath)
		filteredBody, filtered, filterErr := filterOpenAIResponsesPromptCacheConfiguration(account, promptCacheModel, originalBody)
		if filterErr != nil {
			return nil, filterErr
		}
		if filtered {
			originalBody = filteredBody
		}
		reasoningEffort := extractOpenAIReasoningEffortFromBody(body, mappedModel)
		// 国产模型默认 effort 补充：也要用 mappedModel 判定是否是 passback-required 上游。
		reasoningEffort = ApplyThinkingEnabledFallback(reasoningEffort, body, mappedModel)
		return s.forwardOpenAIPassthrough(
			ctx,
			c,
			account,
			originalBody,
			canonicalImageIntentBody,
			reqModel,
			attemptImageIntentInvalidated,
			reasoningEffort,
			reqStream,
			startTime,
		)
	}

	bodyModified := false
	clientPromptCacheKey := promptCacheKey
	var reqBody map[string]any
	// Each patched body supersedes the previous one, so this attempt holds only
	// the live output's budget, returned when Forward ends rather than retained
	// across failover attempts until the handler returns.
	releasePatchedBodyMemory := func() {}
	defer func() { releasePatchedBodyMemory() }()
	flushPatches := func() error {
		if !requestView.HasPatches() {
			return nil
		}
		patchCtx, releasePatch := httputil.WithRequestBodyMemoryScope(ctx)
		patchedBody, patchErr := requestView.ApplyPatches(patchCtx)
		if patchErr == nil {
			releasePatchedBodyMemory()
			releasePatchedBodyMemory = releasePatch
			body = patchedBody
			requestView = newOpenAIRequestView(body)
			reqBody = nil
			bodyModified = false
			return nil
		}
		releasePatch()
		if errors.Is(patchErr, httputil.ErrRequestBodyMemoryBudget) {
			return patchErr
		}
		// Raw edits cannot express this patch set. Replay it on the decoded
		// body so the map-based fallback still applies every edit.
		if reqBody == nil {
			decoded, decodeErr := requestView.Decode(c)
			if decodeErr != nil {
				return decodeErr
			}
			reqBody = decoded
		}
		requestView.MovePatchesTo(reqBody)
		return nil
	}
	ensureReqBody := func() (map[string]any, error) {
		if err := flushPatches(); err != nil {
			return nil, err
		}
		if reqBody != nil {
			return reqBody, nil
		}
		decoded, decodeErr := requestView.Decode(c)
		if decodeErr != nil {
			return nil, decodeErr
		}
		reqBody = decoded
		return reqBody, nil
	}
	markPatchSet := func(path string, value any) {
		bodyModified = true
		if requestView.patchesDisabled {
			if reqBody != nil {
				setOpenAIRequestMapPath(reqBody, path, value)
			}
			return
		}
		requestView.MarkPatchSet(path, value)
	}
	markPatchDelete := func(path string) {
		bodyModified = true
		if requestView.patchesDisabled {
			if reqBody != nil {
				deleteOpenAIRequestMapPath(reqBody, path)
			}
			return
		}
		requestView.MarkPatchDelete(path)
	}
	disablePatch := func() {
		requestView.DisablePatches()
	}
	markDecodedModified := func() {
		bodyModified = true
		disablePatch()
	}

	apiKey := getAPIKeyFromContext(c)
	imageGenerationAllowed := GroupAllowsImageGeneration(nil)
	if apiKey != nil {
		imageGenerationAllowed = GroupAllowsImageGeneration(apiKey.Group)
	}
	codexImageGenerationBridgeEnabled := isCodexCLI &&
		!isOpenAIResponsesLiteHeader(liteHeader) &&
		imageGenerationAllowed &&
		codexImageGenerationExplicitToolPolicy != codexImageGenerationExplicitToolPolicyStrip &&
		s.isCodexImageGenerationBridgeEnabled(ctx, account, apiKey)
	if codexImageGenerationBridgeEnabled && liteHeader == "" && account.IsOpenAIOAuthLike() && openAIResponsesHasWebSearchHistory(body) {
		// Clients can also declare Lite in frame metadata. Replaying a search
		// on standard Responses must preserve their image tool preferences.
		codexImageGenerationBridgeEnabled = !isOpenAIResponsesLiteWebSocketPayload(body)
	}
	var imageIntent bool
	canonicalImageIntent := resolveOpenAIImageIntentHint(c, reqModel, canonicalImageIntentBody, IsImageGenerationIntent)
	if isCodexCLI && codexImageGenerationExplicitToolPolicy == codexImageGenerationExplicitToolPolicyStrip {
		decoded, decodeErr := ensureReqBody()
		if decodeErr != nil {
			return nil, decodeErr
		}
		if stripOpenAIImageGenerationTools(decoded) {
			markDecodedModified()
			logger.LegacyPrintf("service.openai_gateway", "[OpenAI] Stripped /responses image_generation tool for Codex client by account policy")
		}
		imageIntent = IsImageGenerationIntentMap(openAIResponsesEndpoint, reqModel, decoded)
	} else if accountStrippedImageTools {
		imageIntent = IsImageGenerationIntent(openAIResponsesEndpoint, reqModel, body)
	} else {
		imageIntent = canonicalImageIntent
	}
	if imageIntent && !imageGenerationAllowed {
		MarkOpsClientBusinessLimited(c, OpsClientBusinessLimitedReasonLocalFeatureGate)
		writeOpenAIResponsesErrorJSON(c, http.StatusForbidden, gin.H{"error": gin.H{"type": "permission_error", "message": ImageGenerationPermissionMessage()}})
		return nil, errors.New("image generation disabled for group")
	}

	isCompactRequest := compactPath
	requestedModel := reqModel
	billingModel, upstreamModel := resolveOpenAIForwardMappedModels(account, requestedModel, isCompactRequest)
	if isCompactRequest {
		if compactModel := s.resolveOpenAICompactFallbackModel(account, requestedModel); compactModel != "" {
			upstreamModel = compactModel
		}
	}
	instructions := gjson.GetBytes(body, "instructions")
	instructionsEmpty := !instructions.Exists() || instructions.Type != gjson.String || strings.TrimSpace(instructions.String()) == ""
	// Codex ≥ 0.162 has no top-level instructions: the base instructions are the
	// first input item, a developer message tagged model.base_instructions
	// (codex-api/src/common.rs, core/src/client.rs; golden 0.163.0). Injecting a
	// synthetic prompt there would send the base prompt twice plus a key the
	// official request never carries.
	// Official clients with a custom model_provider strip the marker but still
	// carry their own base prompt as input[0]; treat them like the marker case.
	if instructionsEmpty && account.UsesOpenAICodexProtocol() && !compatMessagesBridge && !nativeCNResponses && !cookieWS &&
		!inputCarriesBaseInstructions && !officialClientOwnsPrompt && (!isCodexOAuthAccount(account) || !s.codexFullSynthesisEnabled() || compactPath) {
		markPatchSet("instructions", defaultCodexSynthInstructions(upstreamModel))
	}
	if billingModel != requestedModel {
		logger.LegacyPrintf("service.openai_gateway", "[OpenAI] Model mapping applied: %s -> %s (account: %s, isCodexCLI: %v)", requestedModel, billingModel, account.Name, isCodexCLI)
	}
	reqModel = billingModel
	if upstreamModel != requestedModel {
		markPatchSet("model", upstreamModel)
	}
	if upstreamModel != billingModel {
		if isCompactRequest {
			logger.LegacyPrintf("service.openai_gateway", "[OpenAI] Compact model mapping applied: %s -> %s (account: %s, isCodexCLI: %v)", requestedModel, upstreamModel, account.Name, isCodexCLI)
		} else {
			logger.LegacyPrintf("service.openai_gateway", "[OpenAI] Upstream model resolved: %s -> %s (account: %s, type: %s, isCodexCLI: %v)", billingModel, upstreamModel, account.Name, account.Type, isCodexCLI)
		}
	}
	if strings.TrimSpace(gjson.GetBytes(body, "text.format.type").String()) == "json_schema" ||
		strings.TrimSpace(gjson.GetBytes(body, "response_format.type").String()) == "json_schema" {
		decoded, decodeErr := ensureReqBody()
		if decodeErr != nil {
			return nil, decodeErr
		}
		if normalizeOpenAIResponseFormatSchemas(decoded) {
			markDecodedModified()
			logger.LegacyPrintf("service.openai_gateway", "[OpenAI] Normalized Responses JSON schema compatibility")
		}
	}

	imageIntent = imageIntent || IsImageGenerationIntent(openAIResponsesEndpoint, reqModel, nil) || isOpenAIImageGenerationModel(upstreamModel)
	if imageIntent && !imageGenerationAllowed {
		MarkOpsClientBusinessLimited(c, OpsClientBusinessLimitedReasonLocalFeatureGate)
		writeOpenAIResponsesErrorJSON(c, http.StatusForbidden, gin.H{"error": gin.H{"type": "permission_error", "message": ImageGenerationPermissionMessage()}})
		return nil, errors.New("image generation disabled for group")
	}

	// /responses/compact 是会话压缩请求：上游不接受 tool_choice（400 unknown_parameter），
	// 注入 image_generation 工具也没有意义，整块豁免。
	if imageGenerationAllowed && !isCompactRequest && (codexImageGenerationBridgeEnabled || isOpenAIImageGenerationModel(requestView.Model) || openAIRequestBodyImageGenerationToolNeedsNormalization(body) || isOpenAIImageGenerationModel(upstreamModel)) {
		decoded, decodeErr := ensureReqBody()
		if decodeErr != nil {
			return nil, decodeErr
		}
		if normalizeOpenAIResponsesImageGenerationTools(decoded) {
			markDecodedModified()
			logger.LegacyPrintf("service.openai_gateway", "[OpenAI] Normalized /responses image_generation tool payload")
		}
		if normalizeOpenAIResponsesImageOnlyModel(decoded) {
			markDecodedModified()
			if model, ok := decoded["model"].(string); ok {
				upstreamModel = strings.TrimSpace(model)
			}
			logger.LegacyPrintf("service.openai_gateway", "[OpenAI] Normalized /responses image-only model request inbound_model=%s image_model=%s upstream_model=%s", requestView.Model, billingModel, upstreamModel)
		}
		// Normalize explicit image requests before adding bridge defaults.
		// Otherwise the injected PNG format wins over a top-level GIF request,
		// and tool_choice=auto weakens the required image_generation selection.
		if codexImageGenerationBridgeEnabled && ensureOpenAIResponsesImageGenerationTool(decoded) {
			markDecodedModified()
			logger.LegacyPrintf("service.openai_gateway", "[OpenAI] Injected /responses image_generation tool for Codex client")
		}
		if codexImageGenerationBridgeEnabled && ensureOpenAIResponsesImageGenerationToolChoiceAuto(decoded) {
			markDecodedModified()
			logger.LegacyPrintf("service.openai_gateway", "[OpenAI] Set /responses image_generation tool_choice=auto for Codex client")
		}
		if err := validateOpenAIResponsesImageModel(decoded, upstreamModel); err != nil {
			setOpsUpstreamError(c, http.StatusBadRequest, err.Error(), "")
			writeOpenAIResponsesErrorJSON(c, http.StatusBadRequest, gin.H{"error": gin.H{"type": "invalid_request_error", "message": err.Error(), "param": "model"}})
			return nil, err
		}
		if hasOpenAIImageGenerationTool(decoded) {
			imageIntent = true
			logger.LegacyPrintf("service.openai_gateway", "[OpenAI] /responses image_generation request inbound_model=%s mapped_model=%s account_type=%s", requestView.Model, upstreamModel, account.Type)
		}
		if codexImageGenerationBridgeEnabled && applyCodexImageGenerationBridgeInstructions(decoded) {
			markDecodedModified()
			logger.LegacyPrintf("service.openai_gateway", "[OpenAI] Added Codex image_generation bridge instructions")
		}
	} else if imageGenerationAllowed && imageIntent && openAIRequestBodyHasImageGenerationDeclaration(body) {
		// 完整 image_generation tool 只做 raw 计费读取，校验/桥接/旧字段迁移命中时才展开大 input map。
		logger.LegacyPrintf("service.openai_gateway", "[OpenAI] /responses image_generation request inbound_model=%s mapped_model=%s account_type=%s", requestView.Model, upstreamModel, account.Type)
	}

	if account.UsesOpenAICodexProtocol() {
		decoded, decodeErr := ensureReqBody()
		if decodeErr != nil {
			return nil, decodeErr
		}
		// Codex OAuth scope: generic clients are rebuilt into the full Codex
		// request shape. The guard is the per-attempt account, so a failover to
		// an API-key/SetupToken account re-enters with the original body.
		var synthResult *codexSynthResult
		var attemptFingerprintIDs *codexFingerprintIDs
		fingerprintPreResolved := false
		var requestWireProfile codexWireProfile
		var wireProfilePtr *codexWireProfile
		if isCodexOAuthAccount(account) {
			requestWireProfile, _ = s.codexWireProfileForRequest(c, account, body)
			wireProfilePtr = &requestWireProfile
		}
		if isCodexOAuthAccount(account) && s.codexFullSynthesisEnabled() && !isCompactRequest {
			var clientHeaders http.Header
			if c != nil && c.Request != nil {
				clientHeaders = c.Request.Header
			}
			// The compat messages bridge deletes prompt_cache_key inside the
			// transform, so resolve its IDs after the transform (header based)
			// like before. Native/generic lanes can share the pre-transform
			// evidence, which is what the synthesized item metadata uses.
			if !compatMessagesBridge {
				attemptFingerprintIDs = resolveCodexFingerprintIDsForDecodedBody(c, account, clientHeaders, decoded)
				fingerprintPreResolved = true
			}
			deviceProfile, _ := codexDeviceProfileForRequest(account)
			synthOptions := codexSynthOptions{
				ResponsesLite:  responsesLite,
				IsCompact:      isCompactRequest,
				WireProfile:    requestWireProfile,
				WireVersion:    s.codexSessionClientVersion(c, account, body),
				Device:         deviceProfile,
				Now:            time.Now(),
				Strict:         s.cfg != nil && s.cfg.Gateway.CodexWire.Strict,
				OfficialClient: officialCodexClient,
			}
			if attemptFingerprintIDs != nil {
				synthOptions.TurnID = attemptFingerprintIDs.turnID
				synthOptions.TurnStartedMs = attemptFingerprintIDs.turnStartedAtUnixMs
			}
			result, synthErr := synthesizeCodexOAuthRequest(decoded, account, upstreamModel, synthOptions)
			if result.WebSearchInjected {
				MarkOpenAIResponsesValidationSearchSource(c, OpenAIResponsesValidationSearchSynthesis)
			}
			if synthErr != nil {
				setOpsUpstreamError(c, http.StatusBadRequest, synthErr.Error(), "")
				if errors.Is(synthErr, ErrCodexSynthContextWindowExceeded) {
					WriteOpenAIResponsesContextLengthExceeded(c, codexSynthContextLengthMessage)
					return nil, synthErr
				}
				// The handler must not append a second fallback error
				// (response.failed/upstream_error) after this JSON body.
				MarkResponseCommitted(c)
				writeOpenAIResponsesErrorJSON(c, http.StatusBadRequest, gin.H{"error": gin.H{
					"type": "invalid_request_error", "message": synthErr.Error(), "param": "input",
				}})
				return nil, synthErr
			}
			if result.Modified {
				synthResult = &result
				markDecodedModified()
				markCodexSynthesized(c)
			}
		}
		synthesized := synthResult != nil && synthResult.Modified
		nativeInput := inputCarriesBaseInstructions || officialClientOwnsPrompt || codexNativeContinuation(decoded)
		// Responses OAuth 与 Chat 兼容入口保持一致：纯文本 system 可以无损提升后删除，
		// JSON object 模式仍需在 input 中保留 JSON 指令供上游兼容校验。
		omitPromotedSystemMessages := !strings.EqualFold(requestView.TextFormatType, "json_object")
		codexResult := codexTransformResult{}
		if compatMessagesBridge {
			codexResult = applyCodexOAuthTransformWithOptions(decoded, codexOAuthTransformOptions{
				IsCodexCLI:                          isCodexCLI,
				NativeItemIDs:                       isCodexOAuthAccount(account),
				IsCompact:                           isCompactRequest,
				SkipDefaultInstructions:             true,
				PreserveToolCallIDs:                 true,
				OmitPromotedSystemMessagesFromInput: omitPromotedSystemMessages,
				ResponsesLite:                       responsesLite,
				WireProfile:                         wireProfilePtr,
			})
			if !synthesized {
				ensureCodexOAuthInstructionsField(decoded)
			}
			markDecodedModified()
		} else {
			preserveCallIDs := nativeInput
			var execNotificationIDs map[string]bool
			if !nativeInput && isCodexOAuthAccount(account) {
				execNotificationIDs = codexExecNotificationIDs(parseRawJSONView(body).Get("input"))
			}
			if !nativeInput && !isCompactRequest && !imageIntent && isCodexOAuthAccount(account) &&
				responsesCacheAffinityEnabled(c, upstreamModel) && c.Request.URL != nil &&
				strings.HasSuffix(strings.TrimRight(c.Request.URL.Path, "/"), "/responses") {
				preserveCallIDs = codexResponsesHaveNativeFunctionPairs(inputProof, body, decoded)
			}
			codexResult = applyCodexOAuthTransformWithOptions(decoded, codexOAuthTransformOptions{
				IsCodexCLI:                          isCodexCLI,
				NativeItemIDs:                       isCodexOAuthAccount(account),
				IsCompact:                           isCompactRequest,
				SkipDefaultInstructions:             synthesized || cookieWS || nativeInput,
				PreserveNativeInput:                 nativeInput,
				PreserveSourceToolUUIDs:             s.preserveCodexToolUUIDs(c, account, body),
				PreserveToolCallIDs:                 preserveCallIDs,
				ExecNotificationIDs:                 execNotificationIDs,
				OmitPromotedSystemMessagesFromInput: omitPromotedSystemMessages,
				ResponsesLite:                       responsesLite,
				WireProfile:                         wireProfilePtr,
			})
			if cookieWS && !synthesized {
				// Keep the caller's instructions, including an intentionally
				// empty string, as in the validated HTTP/WS Cookie request.
				ensureCodexOAuthInstructionsField(decoded)
				markDecodedModified()
			}
		}
		if codexResult.WebSearchHistoryInjected {
			MarkOpenAIResponsesValidationSearchSource(c, OpenAIResponsesValidationSearchHistory)
		}
		if codexResult.Error != nil {
			writeOpenAIResponsesErrorJSON(c, http.StatusBadRequest, gin.H{"error": gin.H{"type": "invalid_request_error", "message": codexResult.Error.Error()}})
			return nil, codexResult.Error
		}
		reverse := codexResult.ToolNameReverse
		if synthResult != nil && len(synthResult.ToolNameReverse) > 0 {
			reverse = mergeCodexToolNameReverseMaps(synthResult.ToolNameReverse, reverse)
		}
		setCodexToolNameReverse(c, reverse)
		if codexResult.Modified {
			markDecodedModified()
		}
		// 带真实 device_id 时补齐 client_metadata 安装标识，与真实 Codex 对齐（compact 形态不同，跳过）。
		if !isCompactRequest && applyCodexClientMetadata(decoded, account) {
			markDecodedModified()
		}
		if currentClientPromptCacheKey, ok := decoded["prompt_cache_key"].(string); ok {
			clientPromptCacheKey = currentClientPromptCacheKey
		}
		if isCodexOAuthAccount(account) && !isCompactRequest && !fingerprintPreResolved {
			attemptFingerprintIDs = resolveCodexFingerprintIDsForDecodedBody(c, account, nil, decoded)
			fingerprintPreResolved = true
		}
		// Account namespace is orthogonal to fingerprint convergence: preserve
		// each client's identity cardinality, but never reuse it across OAuth
		// credentials after scheduler failover.
		if !isCompactRequest && applyCodexAccountIdentityClientMetadataMap(decoded, codexAccountIdentitySource(c, account), getAPIKeyIDFromContext(c), codexClientSessionID(c)) {
			markDecodedModified()
		}
		stageCodexFingerprintIDs(c, nil)
		// 指纹收敛：一次性解析收敛 ID，请求体和出站头共享同一份 IDs（保证 turn_id 等随机字段一致）。
		// fingerprintIDs 在此处解析，后续 buildUpstreamRequest 中使用同一份。
		if !isCompactRequest {
			var clientHeaders http.Header
			if c != nil && c.Request != nil {
				clientHeaders = c.Request.Header
			}
			fpIDs := attemptFingerprintIDs
			if !fingerprintPreResolved {
				fpIDs = resolveCodexFingerprintIDsForDecodedBody(c, account, clientHeaders, decoded)
			}
			if fpIDs != nil {
				if applyCodexFingerprintClientMetadata(decoded, fpIDs) {
					markDecodedModified()
				}
			}
			// 将 fpIDs 存入 gin context，供 buildUpstreamRequest 中头改写使用。
			// 无条件覆写（含 nil）：failover 从收敛账号切到 off 账号时，上一
			// 账号的 IDs 不得残留（stageCodexFingerprintIDs 注释）。
			stageCodexFingerprintIDs(c, fpIDs)
			source := codexAccountIdentitySource(c, account)
			stageCodexConvergenceBodyIdentityMap(c, source, decoded)
		} else if applyCodexCompactPromptCacheKey(c, account, decoded) {
			markDecodedModified()
		}
		if codexResult.NormalizedModel != "" {
			upstreamModel = codexResult.NormalizedModel
		}
		if strings.TrimSpace(clientPromptCacheKey) != "" {
			// The body now carries an account-scoped value. Keep the original here
			// so the header builder derives the same namespace exactly once.
			promptCacheKey = clientPromptCacheKey
		} else if currentPromptCacheKey, ok := decoded["prompt_cache_key"].(string); ok && currentPromptCacheKey != "" {
			// Fingerprint convergence may inject a default key when the client did
			// not provide one; preserve that existing fallback.
			promptCacheKey = currentPromptCacheKey
		} else if codexResult.PromptCacheKey != "" {
			promptCacheKey = codexResult.PromptCacheKey
		}
	}

	if !SupportsVerbosity(upstreamModel) && requestView.HasTextVerbosity {
		markPatchDelete("text.verbosity")
	}

	if !isCodexCLI {
		maxOutputTokens := requestView.MaxOutputTokens
		if maxOutputTokens.Exists() {
			switch account.Platform {
			case PlatformOpenAI, PlatformDeepseek, PlatformOllamaCloud:
				// Preserve Responses-native output limits unless the selected upstream
				// explicitly rejects the field in the bounded HTTP retry loop below.
				// Ollama Cloud over-cap values are clamped after this switch.
			case PlatformAnthropic:
				decoded, decodeErr := ensureReqBody()
				if decodeErr != nil {
					return nil, decodeErr
				}
				delete(decoded, "max_output_tokens")
				if _, hasMaxTokens := decoded["max_tokens"]; !hasMaxTokens {
					decoded["max_tokens"] = maxOutputTokens.Value()
				}
				markDecodedModified()
			default:
				markPatchDelete("max_output_tokens")
			}
		}
		// /v1/responses 的规范输出上限字段是 max_output_tokens；部分客户端仍按
		// Chat Completions 习惯发送 max_tokens，兼容 Responses 上游会拒绝该字段（#4417）。
		// 仅对 OpenAI 平台归一化：Anthropic 合法使用 max_tokens，其 max_output_tokens
		// 反向转换已在上方 switch 中处理。
		if account.Platform == PlatformOpenAI {
			if maxTokens := requestView.MaxTokens; maxTokens.Exists() {
				if !maxOutputTokens.Exists() {
					markPatchSet("max_output_tokens", maxTokens.Value())
				}
				markPatchDelete("max_tokens")
			}
		}
		if requestView.HasMaxCompletionTokens && (account.Type == AccountTypeAPIKey || account.Platform != PlatformOpenAI) {
			markPatchDelete("max_completion_tokens")
		}
		for _, unsupportedField := range []string{"prompt_cache_retention", "safety_identifier"} {
			if gjson.GetBytes(body, unsupportedField).Exists() {
				markPatchDelete(unsupportedField)
			}
		}
	}
	// Ollama Cloud（实际 Responses 上游为 ollama.com）输出上限 clamp：对 Codex 与
	// 非 Codex 客户端一律执行（真实 Codex 客户端同样会带超限 max_output_tokens 被
	// ollama.com 以 400 拒绝）。在 `!isCodexCLI` 归一化块之后独立调用：非 Codex 时
	// 位于平台字段归一化之后，不跳过原有平台 switch（patch 按追加顺序应用，set 在
	// 先前的 delete/set 之后生效）；Codex 请求不做归一化，直接按 body 现值判定。
	// 生效值来自 max_tokens（无 max_output_tokens 的非 openai 平台）时，
	// markPatchDelete("max_tokens") 与第 601 行一样按追加顺序在 set 之后应用。
	if clampedCap, ok, sourceField := ollamaCloudResponsesMaxOutputTokensClamp(account, upstreamModel, body); ok {
		markPatchSet("max_output_tokens", clampedCap)
		if sourceField == "max_tokens" {
			markPatchDelete("max_tokens")
		}
	}
	if wsDecision.Transport != OpenAIUpstreamTransportResponsesWebsocketV2 &&
		!account.IsOpenAIApiKey() && strings.TrimSpace(gjson.GetBytes(body, "previous_response_id").String()) != "" {
		if account.Platform == PlatformOpenAI {
			contextErr := &OpenAIContinuationContextError{Param: "previous_response_id"}
			writeOpenAIContinuationContextError(c, contextErr)
			return nil, contextErr
		}
		markPatchDelete("previous_response_id")
	}
	if openAIRequestBodyMayContainEmptyBase64InputImage(body) {
		decoded, decodeErr := ensureReqBody()
		if decodeErr != nil {
			return nil, decodeErr
		}
		if sanitizeEmptyBase64InputImagesInOpenAIRequestBodyMap(decoded) {
			markDecodedModified()
		}
	}

	rawTier := requestView.ServiceTier
	if forcedTier := openAIGroupForcedServiceTier(ctx, account, upstreamModel); forcedTier != "" {
		rawTier = forcedTier
		if requestView.ServiceTier != forcedTier {
			markPatchSet("service_tier", forcedTier)
		}
	}
	if rawTier != "" {
		if normTier := normalizedOpenAIServiceTierValue(rawTier); normTier != "" {
			action, errMsg := s.evaluateOpenAIFastPolicy(ctx, account, upstreamModel, normTier)
			switch action {
			case BetaPolicyActionBlock:
				msg := errMsg
				if msg == "" {
					msg = fmt.Sprintf("openai service_tier=%s is not allowed for model %s", normTier, upstreamModel)
				}
				blocked := &OpenAIFastBlockedError{Message: msg}
				writeOpenAIFastPolicyBlockedResponse(c, blocked)
				return nil, blocked
			case BetaPolicyActionFilter:
				markPatchDelete("service_tier")
			case OpenAIFastPolicyActionForcePriority:
				if rawTier != OpenAIFastTierPriority {
					markPatchSet("service_tier", OpenAIFastTierPriority)
				}
			default:
				if normTier != rawTier {
					markPatchSet("service_tier", normTier)
				}
			}
		}
	} else if s.shouldForceOpenAIFastPriorityForMissingTier(ctx, account, upstreamModel) {
		markPatchSet("service_tier", OpenAIFastTierPriority)
	}

	if account.UsesOpenAICodexProtocol() {
		decoded, decodeErr := ensureReqBody()
		if decodeErr != nil {
			return nil, decodeErr
		}
		if input, ok := decoded["input"].([]any); ok && sanitizeOpenAIResponsesOrphanToolOutputs(
			decoded,
			input,
			strings.TrimSpace(firstNonEmptyString(decoded["previous_response_id"])) != "",
		) {
			markDecodedModified()
		}
	}
	if reqBody != nil || openAIResponsesInputMayNeedTruncation(body) {
		decoded, decodeErr := ensureReqBody()
		if decodeErr != nil {
			return nil, decodeErr
		}
		if truncateOpenAIResponsesInputText(decoded) {
			markDecodedModified()
		}
	}

	if bodyModified {
		if err := flushPatches(); err != nil {
			return nil, err
		}
		if bodyModified {
			decoded, decodeErr := ensureReqBody()
			if decodeErr != nil {
				return nil, decodeErr
			}
			previousBody := body
			var marshalErr error
			body, marshalErr = marshalOpenAIUpstreamJSON(decoded)
			if marshalErr != nil {
				return nil, fmt.Errorf("serialize request body: %w", marshalErr)
			}
			if account.UsesOpenAICodexProtocol() {
				// 全 map 重编码会把顶层键排成字母序；官方 Codex 客户端按 serde
				// 声明序输出，且上游会在解析完大 input 之前增量读取路由前缀。
				// 还原原始顶层顺序，网关新增字段按官方声明序落位。
				body = restoreOpenAIUpstreamJSONTopLevelOrder(previousBody, body)
			}
			requestView = newOpenAIRequestView(body)
		}
	}
	if cappedBody, changed, policyErr := enforceOpenAIGPT63PersistentCeilingFromContext(ctx, account, upstreamModel, body); policyErr != nil {
		if IsReasoningEffortPolicyDenied(policyErr) {
			writeOpenAIReasoningEffortPolicyDeniedResponse(c, policyErr)
		}
		return nil, policyErr
	} else if changed {
		body = cappedBody
		requestView = newOpenAIRequestView(body)
		reqBody = nil
	}
	// Run after orphan-output filtering and all request-map rebuilds so a
	// Run after all request-map rebuilds so a
	// compaction trigger cannot remain ahead of surviving history items.
	if normalizedBody, changed, normalizeErr := normalizeCompactionTriggerInputOrderValidated(body, bodyValidated); normalizeErr != nil {
		return nil, fmt.Errorf("normalize compaction trigger order: %w", normalizeErr)
	} else if changed {
		body = normalizedBody
		requestView = newOpenAIRequestView(body)
		reqBody = nil
	}
	if filteredBody, changed, filterErr := filterOpenAIResponsesPromptCacheConfiguration(account, upstreamModel, body); filterErr != nil {
		return nil, filterErr
	} else if changed {
		body = filteredBody
		requestView = newOpenAIRequestView(body)
		reqBody = nil
	}
	// 剥离本会话已被上游判定失效的加密项（invalid_encrypted_content lineage），
	// 阻断同一失效密文随客户端历史在每一轮重复触发"被拒→剥离→重试/重连"。
	// lineage 会话键统一按进场形态的 body 派生：后续重试可能改写 body，
	// 延迟计算会与下一请求的进场键漂移。
	lineageGroupID := getOpenAIGroupIDFromContext(c)
	lineageEntryBody := body
	lineageSessionHash := ""
	if stateStore := s.getOpenAIWSStateStore(); stateStore != nil && stateStore.HasAnySessionInvalidEncryptedContent() {
		lineageSessionHash = s.GenerateSessionHash(c, body)
		if invalidDigests := stateStore.GetSessionInvalidEncryptedContentDigests(lineageGroupID, lineageSessionHash); len(invalidDigests) > 0 {
			strippedBody, strippedCount := s.stripSessionInvalidEncryptedContentLogged(
				body, invalidDigests, "invalid_encrypted_lineage_strip", account.ID, 0,
			)
			if strippedCount > 0 {
				body = strippedBody
				requestView = newOpenAIRequestView(body)
				reqBody = nil
			}
		}
	}
	imageBillingModel := ""
	imageSizeTier := ""
	imageInputSize := ""
	if imageIntent {
		var imageCfg OpenAIResponsesImageBillingConfig
		var imageCfgErr error
		if reqBody != nil {
			imageCfg, imageCfgErr = resolveOpenAIResponsesImageBillingConfigDetailed(reqBody, billingModel)
		} else {
			imageCfg, imageCfgErr = resolveOpenAIResponsesImageBillingConfigDetailedFromBody(body, billingModel)
		}
		if imageCfgErr != nil {
			setOpsUpstreamError(c, http.StatusBadRequest, imageCfgErr.Error(), "")
			writeOpenAIResponsesErrorJSON(c, http.StatusBadRequest, gin.H{"error": gin.H{"type": "invalid_request_error", "message": imageCfgErr.Error(), "param": "size"}})
			return nil, imageCfgErr
		}
		imageBillingModel = imageCfg.Model
		imageSizeTier = imageCfg.SizeTier
		imageInputSize = imageCfg.InputSize
	}
	if validationErr := validateOpenAIOAuthFinalRequest(c, account, upstreamModel, liteHeader, body); validationErr != nil {
		writeOpenAIProtocolValidationError(c, validationErr, false)
		return nil, validationErr
	}
	// Get access token
	token, _, err := s.getRequestCredential(ctx, c, account)
	if err != nil {
		return nil, err
	}
	SetOpsUpstreamModel(c, upstreamModel)

	// 命中 WS 时仅走 WebSocket Mode；不再自动回退 HTTP。
	if wsDecision.Transport == OpenAIUpstreamTransportResponsesWebsocketV2 {
		// WS 分支需要结构化 payload 与重连恢复，命中后再触发 full-map decode。
		wsReqBody, err := ensureReqBody()
		if err != nil {
			return nil, err
		}
		_, hasPreviousResponseID := wsReqBody["previous_response_id"]
		logOpenAIWSModeDebug(
			"forward_start account_id=%d account_type=%s model=%s stream=%v has_previous_response_id=%v",
			account.ID,
			account.Type,
			upstreamModel,
			reqStream,
			hasPreviousResponseID,
		)
		maxAttempts := openAIWSReconnectRetryLimit + 1
		wsAttempts := 0
		var wsResult *OpenAIForwardResult
		var wsErr error
		wsLastFailureReason := ""
		agentTaskRecoveryTried := false
		wsPrevResponseRecoveryTried := false
		wsInvalidEncryptedContentRecoveryTried := false
		recoverPrevResponseNotFound := func(attempt int) bool {
			if cookieWS {
				// HTTP callers may send only the current delta. A rotated Cookie
				// connection cannot silently discard the missing history anchor.
				return false
			}
			if wsPrevResponseRecoveryTried {
				return false
			}
			previousResponseID := openAIWSPayloadString(wsReqBody, "previous_response_id")
			if previousResponseID == "" {
				// 客户端未自带锚点时，可能是网关注入的 delta 链锚点被上游
				// 拒绝：删掉链快照让下一尝试回退到完整上下文。
				if account.UsesOpenAICodexProtocol() && s.isOpenAIWSDeltaContextEnabled() {
					if store := s.getOpenAIWSStateStore(); store != nil {
						scope := strings.TrimSpace(wsExecutionScope)
						if scope == "" {
							scope = openAIWSLocalStateScope(c, apiKeyID)
						}
						if scope != "" {
							store.DeleteSessionDeltaChain(lineageGroupID, scope)
							wsPrevResponseRecoveryTried = true
							logOpenAIWSModeInfo(
								"reconnect_prev_response_recovery account_id=%d attempt=%d action=drop_delta_chain retry=1",
								account.ID,
								attempt,
							)
							return true
						}
					}
				}
				logOpenAIWSModeInfo(
					"reconnect_prev_response_recovery_skip account_id=%d attempt=%d reason=missing_previous_response_id previous_response_id_present=false",
					account.ID,
					attempt,
				)
				return false
			}
			// This is a caller-supplied anchor. Even an input with no tools can
			// be only a delta; the local delta-chain recovery above is the only
			// case with independently retained complete request history.
			return false
		}
		recoverInvalidEncryptedContent := func(attempt int) bool {
			if wsInvalidEncryptedContentRecoveryTried {
				return false
			}
			// 写入 lineage 后，同一失效密文在后续 turn 进场时被预剥离，不再重复
			// 触发上游拒绝与重连。摘要取自进场形态的 body（密文项只可能来自
			// 客户端进场请求，重复摘要幂等）。
			invalidDigests := collectOpenAIEncryptedContentDigestsRaw(lineageEntryBody)
			removedReasoningItems := trimOpenAIEncryptedReasoningItems(wsReqBody)
			if !removedReasoningItems {
				logOpenAIWSModeInfo(
					"reconnect_invalid_encrypted_content_recovery_skip account_id=%d attempt=%d reason=missing_encrypted_reasoning_items",
					account.ID,
					attempt,
				)
				return false
			}
			if len(invalidDigests) > 0 {
				if lineageSessionHash == "" {
					lineageSessionHash = s.GenerateSessionHash(c, lineageEntryBody)
				}
				s.markOpenAIWSInvalidEncryptedContentLineage(lineageGroupID, lineageSessionHash, invalidDigests)
			}
			previousResponseID := openAIWSPayloadString(wsReqBody, "previous_response_id")
			hasFunctionCallOutput := HasFunctionCallOutput(wsReqBody)
			// Invalid encrypted reasoning is independently repairable; it does
			// not prove that an explicit response anchor can be discarded.
			wsInvalidEncryptedContentRecoveryTried = true
			logOpenAIWSModeInfo(
				"reconnect_invalid_encrypted_content_recovery account_id=%d attempt=%d action=drop_encrypted_reasoning_items retry=1 previous_response_id_present=%v previous_response_id=%s previous_response_id_kind=%s has_function_call_output=%v dropped_previous_response_id=%v",
				account.ID,
				attempt,
				previousResponseID != "",
				truncateOpenAIWSLogValue(previousResponseID, openAIWSIDValueMaxLen),
				normalizeOpenAIWSLogValue(ClassifyOpenAIPreviousResponseIDKind(previousResponseID)),
				hasFunctionCallOutput,
				false,
			)
			return true
		}
		retryBudget := s.openAIWSRetryTotalBudget()
		retryStartedAt := time.Now()
		wsRejectedFieldRetryState := s.openAIResponsesRetryState(c, account, body)
		wsAuthAttempt := &openAIWSUnauthorizedAttemptCapture{resolve: s.openAIInferenceAuthAttemptAccount}
		// Normalization replaces the input slice. Only evaluate the original
		// request for this transport, never for ordinary HTTP forwarding.
		originalHTTPRoot := account.IsOpenAIOAuth() && s.openAIWSSessionDisableEnabled() && openAIWSHTTPRoot(originalHTTPBody, inputProof)
		wsCtx := context.WithValue(ctx, openAIWSHTTPRootKey{}, originalHTTPRoot)
	wsRetryLoop:
		for attempt := 1; attempt <= maxAttempts; attempt++ {
			wsAttempts = attempt
			wsAuthAttempt.rejected = nil
			wsResult, wsErr = withOpenAIRejectedFieldRetryAttempt(c, body, wsRejectedFieldRetryState, func() (*OpenAIForwardResult, error) {
				return s.forwardOpenAIWSV2(
					wsCtx,
					c,
					account,
					wsReqBody,
					body,
					clientPromptCacheKey,
					wsExecutionScope,
					token,
					wsDecision,
					isCodexCLI,
					reqStream,
					originalModel,
					upstreamModel,
					startTime,
					attempt,
					wsLastFailureReason,
					&agentTaskRecoveryTried,
					wsAuthAttempt,
				)
			})
			if codextransport.IsTransportError(wsErr) {
				// Keep partial usage and pricing metadata. Retry and protocol
				// fallback are both forbidden for indeterminate delivery.
				break
			}
			if signal, ok := asOpenAIRejectedFieldStreamRetrySignal(wsErr); ok {
				// Keep the repaired final input (including the instructions item)
				// and strip only the WS transport envelope for HTTP fallback.
				body, err = sjson.DeleteBytes(signal.body, "type")
				if err != nil {
					return nil, err
				}
				requestView = newOpenAIRequestView(body)
				wsReqBody, err = requestView.Decode(c)
				reqBody = wsReqBody
				if err != nil {
					return nil, err
				}
				// Field repairs use their shared budget, independently of the
				// existing bounded transport reconnect attempts.
				wsCtx = context.WithValue(ctx, openAIWSHTTPRootKey{}, false)
				attempt--
				continue
			}
			if wsErr == nil || IsOpenAIMissingReasoningError(wsErr) {
				break
			}
			if c != nil && c.Writer != nil && c.Writer.Written() {
				break
			}
			var localEdge *UpstreamFailoverError
			if errors.As(wsErr, &localEdge) && localEdge.Reason == OpenAIWSEdgeForbiddenReason && localEdge.WSRecovery != nil && localEdge.NextAccountAction == NextAccountStop {
				recordOpenAIWSEdgeAction("http_denied_reason")
				return wsResult, localEdge
			}
			var taskRecoveredErr *agentIdentityTaskRecoveredError
			if errors.As(wsErr, &taskRecoveredErr) {
				continue
			}

			reason, retryable := classifyOpenAIWSReconnectReason(wsErr)
			if reason != "" {
				wsLastFailureReason = reason
			}
			if reason == "auto_continuation_miss" && !wsPrevResponseRecoveryTried && attempt < maxAttempts {
				wsPrevResponseRecoveryTried = true
				continue // Original full request; no further inferred-anchor retry.
			}
			if strings.TrimPrefix(reason, "prewarm_") == "previous_response_not_found" {
				if recoverPrevResponseNotFound(attempt) {
					continue
				}
				if openAIWSPayloadString(wsReqBody, "previous_response_id") != "" {
					contextErr := &OpenAIContinuationContextError{Param: "previous_response_id"}
					writeOpenAIContinuationContextError(c, contextErr)
					return wsResult, contextErr
				}
			}
			if strings.TrimPrefix(reason, "prewarm_") == "invalid_encrypted_content" && recoverInvalidEncryptedContent(attempt) {
				continue
			}
			if retryable && attempt < maxAttempts {
				backoff := max(s.openAIWSRetryBackoff(attempt), time.Until(openAIWSFallbackRetryAt(wsErr)))
				if (retryBudget > 0 && backoff > retryBudget-time.Since(retryStartedAt)) || !allowOpenAIRecoveryWait(ctx, backoff) {
					s.recordOpenAIWSRetryExhausted()
					logOpenAIWSModeInfo(
						"reconnect_budget_exhausted account_id=%d attempts=%d max_retries=%d reason=%s elapsed_ms=%d budget_ms=%d",
						account.ID,
						attempt,
						openAIWSReconnectRetryLimit,
						normalizeOpenAIWSLogValue(reason),
						time.Since(retryStartedAt).Milliseconds(),
						retryBudget.Milliseconds(),
					)
					break
				}
				s.recordOpenAIWSRetryAttempt(backoff)
				logOpenAIWSModeInfo(
					"reconnect_retry account_id=%d retry=%d max_retries=%d reason=%s backoff_ms=%d",
					account.ID,
					attempt,
					openAIWSReconnectRetryLimit,
					normalizeOpenAIWSLogValue(reason),
					backoff.Milliseconds(),
				)
				if backoff > 0 {
					timer := time.NewTimer(backoff)
					select {
					case <-ctx.Done():
						if !timer.Stop() {
							<-timer.C
						}
						wsErr = wrapOpenAIWSFallback("retry_backoff_canceled", ctx.Err())
						break wsRetryLoop
					case <-timer.C:
					}
				}
				continue
			}
			if retryable {
				s.recordOpenAIWSRetryExhausted()
				logOpenAIWSModeInfo(
					"reconnect_exhausted account_id=%d attempts=%d max_retries=%d reason=%s",
					account.ID,
					attempt,
					openAIWSReconnectRetryLimit,
					normalizeOpenAIWSLogValue(reason),
				)
			} else if reason != "" {
				s.recordOpenAIWSNonRetryableFastFallback()
				logOpenAIWSModeInfo(
					"reconnect_stop account_id=%d attempt=%d reason=%s",
					account.ID,
					attempt,
					normalizeOpenAIWSLogValue(reason),
				)
			}
			break
		}
		if wsResult != nil {
			// Failed turns may still carry authoritative partial usage/media.
			// Keep the same pricing context as a completed WS response.
			wsResult.UpstreamModel = upstreamModel
			if wsResult.BillingModel == "" {
				wsResult.BillingModel = billingModel
			}
			if wsResult.ImageCount > 0 {
				wsResult.ImageSize = imageSizeTier
				wsResult.ImageInputSize = imageInputSize
				wsResult.BillingModel = imageBillingModel
			}
		}
		if codextransport.IsTransportError(wsErr) || IsOpenAIMissingReasoningError(wsErr) {
			return wsResult, wsErr
		}
		if wsErr == nil {
			firstTokenMs := int64(0)
			hasFirstTokenMs := wsResult != nil && wsResult.FirstTokenMs != nil
			if hasFirstTokenMs {
				firstTokenMs = int64(*wsResult.FirstTokenMs)
			}
			requestID := ""
			if wsResult != nil {
				requestID = strings.TrimSpace(wsResult.RequestID)
			}
			logOpenAIWSModeDebug(
				"forward_succeeded account_id=%d request_id=%s stream=%v has_first_token_ms=%v first_token_ms=%d ws_attempts=%d",
				account.ID,
				requestID,
				reqStream,
				hasFirstTokenMs,
				firstTokenMs,
				wsAttempts,
			)

			return wsResult, nil
		}
		// 官方 Codex FallbackToHttp 语义：WS 失败先按原因分类——能力信号与
		// 重试预算耗尽把账号会话级标记为 WS 禁用；随后在下游尚未开始接收
		// 输出时，把同一请求透明改走 HTTP（同账号、含 WS 恢复路径对请求体
		// 的合法变异）。本地池争用只回本请求，超大帧触发临时回退。
		// Cookie WS 保留既有语义：不可用即 failover 到其他账号，不走本路径。
		wsHTTPFallback := false
		fallbackAction := openAIWSSessionFallbackActionFor(openAIWSSessionFallbackReason(wsErr))
		switch {
		case cookieWS || (!s.openAIWSSessionDisableEnabled() && fallbackAction.reason != "payload_too_large"):
			recordOpenAIWSEdgeAction("http_denied_disabled")
		case !fallbackAction.fallbackHTTP:
			recordOpenAIWSEdgeAction("http_denied_reason")
		case wsResult != nil || openAIStreamClientOutputStarted(c, false):
			recordOpenAIWSEdgeAction("http_denied_output")
		}
		if !cookieWS && (s.openAIWSSessionDisableEnabled() || openAIWSSessionFallbackReason(wsErr) == "payload_too_large") {
			action := fallbackAction
			if errors.Is(wsErr, errOpenAIWSLocalBridgeThreshold) {
				// Nothing was sent. Keep this socket and its last acknowledged
				// checkpoint usable for a smaller branch or a compacted window.
				action.markDisable = false
			}
			advice := openAIWSFallbackRetryAt(wsErr)
			if action.markDisable {
				s.markOpenAIWSSessionFailure(wsSessionScope, openAIWSSessionGeneration(ctx), action.reason, time.Now(), advice)
			}
			if action.fallbackHTTP && wsResult == nil && !openAIStreamClientOutputStarted(c, false) {
				if account.Platform == PlatformOpenAI && !account.IsOpenAIApiKey() && openAIWSPayloadString(wsReqBody, "previous_response_id") != "" {
					recordOpenAIWSEdgeAction("http_denied_continuation")
					contextErr := &OpenAIContinuationContextError{Param: "previous_response_id"}
					writeOpenAIContinuationContextError(c, contextErr)
					return wsResult, contextErr
				}
				// Changing transport cannot bypass the server's retry deadline.
				if !openAIWSWaitForFallback(ctx, c, retryStartedAt, retryBudget, advice) {
					recordOpenAIWSEdgeAction("http_denied_deadline")
					if ctx.Err() != nil {
						return wsResult, ctx.Err()
					}
					s.writeOpenAIWSFallbackErrorResponse(c, account, wsErr)
					return wsResult, wsErr
				}
				if marshaled, marshalErr := marshalOpenAIUpstreamJSON(wsReqBody); marshalErr == nil {
					if account.UsesOpenAICodexProtocol() {
						// 全 map 重编码会按字母序重排顶层键；还原为官方声明序。
						marshaled = restoreOpenAIUpstreamJSONTopLevelOrder(body, marshaled)
					}
					body = marshaled
					requestView = newOpenAIRequestView(body)
					wsDecision = openAIWSHTTPDecision("ws_session_fallback:" + action.reason)
					if c != nil {
						c.Set("openai_ws_transport_decision", string(wsDecision.Transport))
						c.Set("openai_ws_transport_reason", wsDecision.Reason)
						c.Set("openai_ws_session_fallback_reason", action.reason)
						c.Set("openai_ws_auto_incremental", false)
						c.Set("openai_ws_auto_incremental_succeeded", false)
						c.Set("openai_ws_auto_incremental_reason", "http_fallback")
					}
					logOpenAIWSModeInfo(
						"ws_http_fallback account_id=%d model=%s reason=%s session_marked=%v cause=%s",
						account.ID,
						upstreamModel,
						normalizeOpenAIWSLogValue(action.reason),
						action.markDisable,
						normalizeOpenAIWSLogValue(wsErr.Error()),
					)
					appendOpsUpstreamError(c, OpsUpstreamErrorEvent{
						Kind:           "ws_session_fallback",
						Stage:          "forward",
						AccountID:      account.ID,
						AccountName:    account.Name,
						Reason:         action.reason,
						Message:        sanitizeUpstreamErrorMessage(wsErr.Error()),
						SkipMonitoring: true,
					})
					if tiboRun != nil {
						tiboRun.advance()
						tiboRun.commit(c, openAITiboRouteHTTP)
					}
					wsHTTPFallback = true
					httpFallbackSelected = true
					recordOpenAIWSEdgeAction("http_allowed")
					defer func() {
						switch {
						case !httpFallbackStarted:
							recordOpenAIWSEdgeAction("http_not_sent")
						case attemptErr != nil || attemptResult == nil || attemptResult.ClientDisconnect || attemptResult.ProviderOverloaded:
							recordOpenAIWSEdgeAction("http_failure")
						default:
							recordOpenAIWSEdgeAction("http_success")
						}
					}()
				} else {
					recordOpenAIWSEdgeAction("http_denied_marshal")
					logOpenAIWSModeInfo(
						"ws_http_fallback_skipped account_id=%d reason=marshal_failed cause=%s",
						account.ID,
						normalizeOpenAIWSLogValue(marshalErr.Error()),
					)
				}
			}
		}
		if !wsHTTPFallback {
			// Local OAuth reload/refresh recovery has already finished. A rejected
			// handshake has sent no model request, so the ordinary bounded handler
			// loop may try another account without replaying on this credential.
			var dialErr *openAIWSDialError
			if errors.As(wsErr, &dialErr) && dialErr != nil && dialErr.StatusCode == http.StatusUnauthorized {
				s.recordOpenAIInferenceUnauthorized(ctx, wsAuthAttempt.rejected, dialErr.ResponseBody)
				if ctx.Err() == nil && !openAIStreamClientOutputStarted(c, false) {
					message := sanitizeUpstreamErrorMessage(strings.TrimSpace(extractUpstreamErrorMessage(dialErr.ResponseBody)))
					if message == "" {
						message = "upstream websocket authentication failed"
					}
					if s.shouldFailoverOpenAIUpstreamResponse(account, dialErr.StatusCode, message, dialErr.ResponseBody) {
						shouldDisable := account.IsOpenAI()
						if !shouldDisable {
							shouldDisable = s.handleOpenAIAccountUpstreamError(ctx, account, dialErr.StatusCode, dialErr.ResponseHeaders, dialErr.ResponseBody, resolveOpenAIErrorSchedulingModel(billingModel, upstreamModel))
						}
						return nil, s.newOpenAIAccountFailoverError(account, dialErr.StatusCode, dialErr.ResponseHeaders, dialErr.ResponseBody, message, shouldDisable, false)
					}
				}
			}
			var failoverErr *UpstreamFailoverError
			if cookieWS {
				wsErr = openAICookieWSUnavailableFailover(wsErr)
			}
			if cookieWS && errors.As(wsErr, &failoverErr) && (c == nil || c.Writer == nil || !c.Writer.Written()) {
				return nil, failoverErr
			}
			s.writeOpenAIWSFallbackErrorResponse(c, account, wsErr)
			return wsResult, wsErr
		}
	}

	reasoningEffort := extractOpenAIReasoningEffortFromView(requestView, upstreamModel, billingModel, originalModel)
	// API-key Responses providers historically report the explicit wire field
	// separately from the requested input update. Preserve that contract unless
	// compatibility actually rewrote the active update (e.g. none to low).
	if initialInputEffort != "" && initialInputEffort == latestResponsesInputEffort(body) {
		if top := firstNonEmpty(requestView.ReasoningEffort, requestView.ReasoningEffortTop); top != "" {
			reasoningEffort = optionalTrimmedStringPtr(normalizeOpenAIReasoningEffortForModel(top, upstreamModel))
		}
	}
	// 国产模型默认 effort 补充：此处 reqModel 已被 mapping 重写为 billingModel。
	reasoningEffort = ApplyThinkingEnabledFallback(reasoningEffort, body, reqModel)
	if managedNonReasoning {
		// The provider policy owns this request's reasoning mode. The wire body
		// intentionally carries the provider-specific non-reasoning marker (for
		// example reasoning.effort=none), but that marker must not become a
		// billable reasoning effort in the result metadata.
		reasoningEffort = nil
	}
	reasoningEffortValue := ""
	if reasoningEffort != nil {
		reasoningEffortValue = *reasoningEffort
	}
	firstOutputTimeout := time.Duration(0)
	if reqStream && account.Platform == PlatformOpenAI {
		firstOutputTimeout = s.openAIFirstOutputTimeout(reasoningEffortValue)
	}

	httpInvalidEncryptedContentRetryTried := false
	compactModelFallbackRetried := false
	agentTaskRecoveryTried := false
	rejectedFieldRetryState := s.openAIResponsesRetryState(c, account, body)
	diagnosticUpstreamAttempt := 0
	// #8933: the whole request gets at most one extra attempt after an upstream
	// connection reset that happened before any byte reached the client. The
	// retry stays on the same account and is invisible to failover accounting.
	connectionResetRetryUsed := false
	for {
		if validationErr := validateOpenAIOAuthFinalRequest(c, account, upstreamModel, liteHeader, body); validationErr != nil {
			writeOpenAIProtocolValidationError(c, validationErr, false)
			return nil, validationErr
		}
		// Build upstream request
		upstreamCtx, releaseUpstreamCtx := detachUpstreamContext(ctx)
		if account.IsCancelUpstreamOnClientDisconnectEnabled() {
			upstreamCtx = ctx
		}
		var headerGuard *openAIFirstOutputHeaderGuard
		if firstOutputTimeout > 0 {
			upstreamCtx, headerGuard = newOpenAIFirstOutputHeaderGuard(
				upstreamCtx, releaseUpstreamCtx, startTime.Add(firstOutputTimeout),
			)
		}
		syncOpenAIResponsesInstructionsEchoRaw(c, requestView.HasInstructions, requestView.InstructionsRaw)
		upstreamReq, err := s.buildUpstreamRequest(upstreamCtx, c, account, body, token, reqStream, promptCacheKey, isCodexCLI)
		if headerGuard == nil {
			releaseUpstreamCtx()
		}
		if err != nil {
			if headerGuard != nil {
				headerGuard.close()
			}
			return nil, err
		}

		// Get proxy URL
		proxyURL := ""
		if account.ProxyID != nil && account.Proxy != nil {
			proxyURL = account.Proxy.URL()
		}

		// Send request
		diagnosticUpstreamAttempt++
		traceOpenAIUpstream(ctx, c, account, diagnosticUpstreamAttempt, upstreamReq)
		upstreamStart := time.Now()
		attemptOutputSizeBefore := OpenAICompactKeepaliveAdjustedWrittenSize(c)
		if httpFallbackSelected && !httpFallbackStarted {
			httpFallbackStarted = true
			recordOpenAIWSEdgeAction("http_attempt")
		}
		if rustCodexTarget(account, upstreamReq.Header) && !httpFallbackSelected && diagnosticUpstreamAttempt == 1 &&
			openAIWSHTTPRoot(originalHTTPBody, inputProof) && openAIWSHTTPFresh(context.WithValue(ctx, openAIWSHTTPRootKey{}, true), c, account, 1, body) {
			upstreamReq = upstreamReq.WithContext(context.WithValue(upstreamReq.Context(), codexFreshRequestKey{}, true))
		}
		resp, err := s.doOpenAIResponsesUpstream(c, upstreamReq, proxyURL, account, reqStream, upstreamModel)
		traceOpenAIUpstreamResult(c, account, diagnosticUpstreamAttempt, resp, err)
		SetOpsLatencyMs(c, OpsUpstreamLatencyMsKey, time.Since(upstreamStart).Milliseconds())
		if headerGuard != nil && headerGuard.stopHeaderWait() {
			if resp != nil && resp.Body != nil {
				_ = resp.Body.Close()
			}
			headerGuard.close()
			timeoutErr := s.newOpenAIFirstOutputTimeoutError(
				ctx, c, account, opsUpstreamProxyID(account), opsUpstreamProxyName(account),
				startTime, originalModel, reasoningEffortValue,
				firstOutputTimeout, "response_headers", nil,
			)
			if codextransport.IsTransportError(err) || codexHTTPNoReplay(resp) {
				timeoutErr.NextAccountAction = NextAccountStop
			}
			return nil, timeoutErr
		}
		if err != nil {
			if resp != nil && resp.Body != nil {
				_ = resp.Body.Close()
			}
			if headerGuard != nil {
				headerGuard.close()
			}
			// #8933: a reset/EOF on the established upstream connection failed this
			// request before the first client byte. The same account is still healthy
			// (the shared connection died), so replay once on a fresh connection
			// instead of turning the incident into an account failure / 502.
			if !codextransport.IsTransportError(err) && !connectionResetRetryUsed && !openAIUpstreamRequestMayHaveReachedUpstreamViaPlugin(err) && openAIUpstreamResetRetryAllowed(
				c, upstreamReq, ctx, attemptOutputSizeBefore, isOpenAIUpstreamConnectionResetError(err),
			) {
				connectionResetRetryUsed = true
				logger.LegacyPrintf("service.openai_gateway", "[OpenAI] Retrying once on the same account after upstream connection reset before any client output (account: %s): %v", account.Name, err)
				continue
			}
			// Transport-level failure (proxy/DNS/TCP/TLS — no HTTP response). Convert to
			// a failover so the handler switches to a healthy account, and temporarily
			// unschedule the account on durable faults (e.g. rejected proxy credentials).
			return nil, s.handleOpenAIUpstreamTransportError(ctx, c, account, err, false)
		}
		if resp == nil {
			if headerGuard != nil {
				headerGuard.close()
			}
			return nil, s.handleOpenAIUpstreamTransportError(ctx, c, account, errors.New("empty upstream response"), false)
		}
		if headerGuard != nil {
			resp.Body = &openAIRequestContextReadCloser{ReadCloser: resp.Body, cleanup: headerGuard.close, turn: isCodexTurnResponse(resp)}
		}

		// Handle error response
		rejectedFieldRetryState.checkMissingReasoningOwner(account, resp)
		if resp.StatusCode >= 400 {
			respBody, incompleteErr := s.readUpstreamErrorBodyForRetry(resp)
			_ = resp.Body.Close()
			resp.Body = io.NopCloser(bytes.NewReader(respBody))
			appendOpenAIResponsesValidationDiagnostic(c, account, body, respBody, resp, diagnosticUpstreamAttempt)
			if partial, err := s.meteredOpenAIHTTPOverload(c, resp, account, respBody, upstreamModel, openAIModelErrorResponses); partial != nil {
				stampOpenAIModelErrorPartialResult(c, partial, body, originalModel, billingModel, upstreamModel, reqStream, startTime)
				return partial, err
			}

			if incompleteErr != nil {
				return nil, incompleteErr
			}
			if codexTurnRejectionBlocksReplay(resp, respBody) {
				partial, terminalErr := s.handleErrorResponse(ctx, resp, c, account, body, resolveOpenAIErrorSchedulingModel(billingModel, upstreamModel))
				if GetOpsCyberPolicy(c) == nil {
					partial = openAIMeteredErrorPartialResult(c, resp, respBody, upstreamModel, codexTurnRejectionUsage(account, respBody))
				}
				stampOpenAIModelErrorPartialResult(c, partial, body, originalModel, billingModel, upstreamModel, reqStream, startTime)
				return partial, terminalErr
			}
			upstreamMsg := strings.TrimSpace(extractUpstreamErrorMessage(respBody))
			upstreamMsg = sanitizeUpstreamErrorMessage(upstreamMsg)
			upstreamCode := extractUpstreamErrorCode(respBody)
			if !agentTaskRecoveryTried && s.isAgentIdentityAccount(ctx, account) && isAgentIdentityTaskInvalidHTTPResponse(resp.StatusCode, respBody) {
				agentTaskRecoveryTried = true
				expectedTaskID := account.GetCredential("task_id")
				if err := s.recoverAgentIdentityTask(ctx, account, expectedTaskID); err != nil {
					s.recordOpenAIInferenceHTTPUnauthorized(ctx, resp, respBody)
					return nil, fmt.Errorf("agent identity task recovery failed: %w", err)
				}
				continue
			}
			respBody = s.redactAgentIdentitySensitiveBody(ctx, account, respBody)
			resp.Body = io.NopCloser(bytes.NewReader(respBody))
			if retry, metered, matched := rejectedFieldRetryState.missingReasoningHTTP(ctx, c, account, resp, body, respBody, false); matched {
				if retry != nil {
					body = retry
					requestView = newOpenAIRequestView(body)
					reqBody = nil
					continue
				}
				partial := openAIMeteredErrorPartialResult(c, resp, respBody, upstreamModel, metered)
				stampOpenAIModelErrorPartialResult(c, partial, body, originalModel, billingModel, upstreamModel, reqStream, startTime)
				return partial, openAIMissingReasoningError()
			}
			invalidEncryptedContentError := upstreamCode == "invalid_encrypted_content" ||
				(upstreamCode == "thinking_signature_invalid" &&
					strings.Contains(upstreamMsg, "The encrypted content") &&
					strings.Contains(upstreamMsg, "could not be verified") &&
					strings.Contains(upstreamMsg, "could not be decrypted or parsed"))
			if !httpInvalidEncryptedContentRetryTried && resp.StatusCode == http.StatusBadRequest && invalidEncryptedContentError {
				decoded, decodeErr := ensureReqBody()
				if decodeErr != nil {
					return nil, decodeErr
				}
				invalidDigests := collectOpenAIEncryptedContentDigestsRaw(lineageEntryBody)
				if trimOpenAIEncryptedReasoningItems(decoded) {
					previousBody := body
					body, err = marshalOpenAIUpstreamJSON(decoded)
					if err != nil {
						return nil, fmt.Errorf("serialize invalid_encrypted_content retry body: %w", err)
					}
					if account.UsesOpenAICodexProtocol() {
						body = restoreOpenAIUpstreamJSONTopLevelOrder(previousBody, body)
					}
					requestView = newOpenAIRequestView(body)
					if len(invalidDigests) > 0 {
						if lineageSessionHash == "" {
							lineageSessionHash = s.GenerateSessionHash(c, lineageEntryBody)
						}
						s.markOpenAIWSInvalidEncryptedContentLineage(lineageGroupID, lineageSessionHash, invalidDigests)
					}
					httpInvalidEncryptedContentRetryTried = true
					rejectedFieldRetryState.remember(body)
					logger.LegacyPrintf("service.openai_gateway", "[OpenAI] Retrying non-WSv2 request once after invalid_encrypted_content (account: %s)", account.Name)
					continue
				}
				logger.LegacyPrintf("service.openai_gateway", "[OpenAI] Skip non-WSv2 invalid_encrypted_content retry because encrypted reasoning items are missing (account: %s)", account.Name)
			}
			if retryBody, reason, changed, retryErr := normalizeOpenAIResponsesRejectedFieldRetryBody(resp.StatusCode, body, respBody); retryErr != nil {
				return nil, fmt.Errorf("normalize rejected Responses field retry body: %w", retryErr)
			} else if changed && ctx.Err() == nil && !openAIStreamClientOutputStarted(c, false) && rejectedFieldRetryState.Allow(retryBody) {
				body = retryBody
				requestView = newOpenAIRequestView(body)
				reqBody = nil
				logger.LegacyPrintf("service.openai_gateway", "[OpenAI] Retrying non-WSv2 request after %s (account: %s)", reason, account.Name)
				continue
			}
			if retryBody, fallbackModel, retry := s.prepareOpenAICompactFallbackRetry(
				c, account, requestedModel, body, resp.StatusCode, upstreamMsg, respBody, compactModelFallbackRetried,
			); retry {
				s.appendOpenAICompactFallbackRetryOps(c, account, resp, respBody, upstreamMsg, false)
				fromModel := requestView.Model
				body = retryBody
				requestView = newOpenAIRequestView(body)
				reqBody = nil
				upstreamModel = fallbackModel
				compactModelFallbackRetried = true
				SetOpsUpstreamModel(c, fallbackModel)
				logger.LegacyPrintf(
					"service.openai_gateway",
					"[OpenAI] Retrying explicit compact request once with fallback model (account: %s, from: %s, to: %s, upstream_code: %s)",
					account.Name, fromModel, fallbackModel, upstreamCode,
				)
				continue
			}
			if s.shouldFailoverOpenAIUpstreamResponse(account, resp.StatusCode, upstreamMsg, respBody) {
				upstreamDetail := ""
				if s.cfg != nil && s.cfg.Gateway.LogUpstreamErrorBody {
					maxBytes := s.cfg.Gateway.LogUpstreamErrorBodyMaxBytes
					if maxBytes <= 0 {
						maxBytes = 2048
					}
					upstreamDetail = truncateString(string(respBody), maxBytes)
				}
				appendOpsUpstreamError(c, OpsUpstreamErrorEvent{
					ProxyID:            opsUpstreamProxyID(account),
					ProxyName:          opsUpstreamProxyName(account),
					Platform:           account.Platform,
					AccountID:          account.ID,
					AccountName:        account.Name,
					UpstreamStatusCode: resp.StatusCode,
					Billing:            openAIHTTPOverloadEvidence(account, respBody).diagnostic(false),
					UpstreamRequestID:  resp.Header.Get("x-request-id"),
					Kind:               "failover",
					Message:            upstreamMsg,
					Detail:             upstreamDetail,
				})

				shouldDisable := s.handleOpenAIInferenceHTTPError(ctx, account, resp, respBody, upstreamModel)
				return nil, s.newOpenAIAccountFailoverError(
					account,
					resp.StatusCode,
					resp.Header,
					respBody,
					upstreamMsg,
					shouldDisable,
					!shouldDisable && account.IsPoolMode() && (account.IsPoolModeRetryableStatus(resp.StatusCode) || isOpenAITransientProcessingError(resp.StatusCode, upstreamMsg, respBody)),
				)
			}
			partial, terminalErr := s.handleErrorResponse(ctx, resp, c, account, body, resolveOpenAIErrorSchedulingModel(billingModel, upstreamModel))
			stampOpenAIModelErrorPartialResult(c, partial, body, originalModel, billingModel, upstreamModel, reqStream, startTime)
			return partial, terminalErr
		}
		defer func() { _ = resp.Body.Close() }()

		if mapping, ok := openAIResponsesClientToolMapping(c); ok && isEventStreamResponse(resp.Header) {
			maxLineSize := defaultMaxLineSize
			if s.cfg != nil && s.cfg.Gateway.MaxLineSize > 0 {
				maxLineSize = s.cfg.Gateway.MaxLineSize
			}
			resp.Body = newResponsesClientToolStreamBody(resp.Body, mapping, maxLineSize, s.cfg)
		}

		serviceTier := normalizeOpenAIServiceTier(requestView.ServiceTier)
		// 上游接受后只保留计费需要的标量，避免响应处理期间继续保活完整 input/tools map。
		reqBody = nil

		// Handle normal response
		var usage *OpenAIUsage
		var estimatedUsage bool
		var responseErr error
		var firstTokenMs *int
		responseID := ""
		imageCount := 0
		searchCount := 0
		var imageOutputSizes []string
		if reqStream {
			stashOpenAIUsageEstimateRequestBody(c, body)
			streamResult, err := withOpenAIRejectedFieldRetryAttempt(c, body, rejectedFieldRetryState, func() (*openaiStreamingResult, error) {
				return s.handleStreamingResponseWithReasoning(ctx, resp, c, account, startTime, originalModel, upstreamModel, reasoningEffortValue)
			})
			if signal, ok := asOpenAIRejectedFieldStreamRetrySignal(err); ok {
				_ = resp.Body.Close()
				body = signal.body
				requestView = newOpenAIRequestView(body)
				reqBody = nil
				continue
			}
			if err != nil {
				// #8933: the upstream stream was reset after the connection was
				// established but before any byte reached the client. Replay once on
				// the same account; the reset is a transport incident, not an account
				// failure, so no failover/health bookkeeping is involved.
				var resetFailoverErr *UpstreamFailoverError
				if !codexHTTPNoReplay(resp) && !connectionResetRetryUsed && errors.As(err, &resetFailoverErr) && openAIUpstreamResetRetryAllowed(
					c, upstreamReq, ctx, attemptOutputSizeBefore, resetFailoverErr.ConnectionResetBeforeOutput,
				) {
					connectionResetRetryUsed = true
					if resp.Body != nil {
						_ = resp.Body.Close()
					}
					logger.LegacyPrintf("service.openai_gateway", "[OpenAI] Retrying once on the same account after upstream stream connection reset before any client output (account: %s): %v", account.Name, err)
					continue
				}
				if signal, ok := asOpenAICompactFallbackSignal(err); ok {
					if retryBody, fallbackModel, retry := s.prepareOpenAICompactFallbackRetry(
						c, account, requestedModel, body, http.StatusBadRequest, signal.message, signal.payload, compactModelFallbackRetried,
					); retry {
						s.appendOpenAICompactFallbackRetryOps(c, account, resp, signal.payload, signal.message, false)
						body = retryBody
						requestView = newOpenAIRequestView(body)
						upstreamModel = fallbackModel
						compactModelFallbackRetried = true
						SetOpsUpstreamModel(c, fallbackModel)
						continue
					}
					if resp.Body != nil {
						_ = resp.Body.Close()
					}
					compactResp, compactBody := openAICompactFallbackErrorResponse(resp, signal)
					if s.shouldFailoverOpenAIUpstreamResponse(account, compactResp.StatusCode, signal.message, compactBody) {
						appendOpsUpstreamError(c, OpsUpstreamErrorEvent{
							ProxyID:            opsUpstreamProxyID(account),
							ProxyName:          opsUpstreamProxyName(account),
							Platform:           account.Platform,
							AccountID:          account.ID,
							AccountName:        account.Name,
							UpstreamStatusCode: compactResp.StatusCode,
							UpstreamRequestID:  compactResp.Header.Get("x-request-id"),
							Kind:               "failover",
							Message:            signal.message,
						})
						shouldDisable := s.handleFailoverSideEffects(ctx, compactResp, account, compactBody, upstreamModel)
						return nil, s.newOpenAIAccountFailoverError(
							account, compactResp.StatusCode, compactResp.Header, compactBody, signal.message, shouldDisable,
							!shouldDisable && account.IsPoolMode() && (account.IsPoolModeRetryableStatus(compactResp.StatusCode) || isOpenAITransientProcessingError(compactResp.StatusCode, signal.message, compactBody)),
						)
					}
					partial, terminalErr := s.handleErrorResponse(ctx, compactResp, c, account, body, resolveOpenAIErrorSchedulingModel(billingModel, upstreamModel))
					stampOpenAIModelErrorPartialResult(c, partial, body, originalModel, billingModel, upstreamModel, reqStream, startTime)
					return partial, terminalErr
				}
				var failoverErr *UpstreamFailoverError
				if streamResult == nil || errors.As(err, &failoverErr) || GetOpsCyberPolicy(c) != nil ||
					(!openAIUsageHasTokens(&streamResult.upstreamUsage) && streamResult.imageCount == 0 && streamResult.searchCount == 0) {
					return nil, err
				}
				responseErr = err
			}
			usage = streamResult.usage
			if responseErr != nil {
				usage = &streamResult.upstreamUsage
			} else {
				estimatedUsage = usage != nil && usage.OutputTokens > 0 && streamResult.upstreamUsage.OutputTokens <= 0
			}
			firstTokenMs = streamResult.firstTokenMs
			responseID = strings.TrimSpace(streamResult.responseID)
			imageCount = streamResult.imageCount
			imageOutputSizes = streamResult.imageOutputSizes
			searchCount = streamResult.searchCount
		} else {
			nonStreamResult, err := withOpenAIRejectedFieldRetryAttempt(c, body, rejectedFieldRetryState, func() (*openaiNonStreamingResult, error) {
				return s.handleNonStreamingResponse(ctx, resp, c, account, originalModel, upstreamModel)
			})
			if signal, ok := asOpenAIRejectedFieldStreamRetrySignal(err); ok {
				_ = resp.Body.Close()
				body = signal.body
				requestView = newOpenAIRequestView(body)
				reqBody = nil
				continue
			}
			if err != nil {
				if signal, ok := asOpenAICompactFallbackSignal(err); ok {
					if retryBody, fallbackModel, retry := s.prepareOpenAICompactFallbackRetry(
						c, account, requestedModel, body, http.StatusBadRequest, signal.message, signal.payload, compactModelFallbackRetried,
					); retry {
						s.appendOpenAICompactFallbackRetryOps(c, account, resp, signal.payload, signal.message, false)
						body = retryBody
						requestView = newOpenAIRequestView(body)
						upstreamModel = fallbackModel
						compactModelFallbackRetried = true
						SetOpsUpstreamModel(c, fallbackModel)
						continue
					}
				}
				var failoverErr *UpstreamFailoverError
				if nonStreamResult == nil || errors.As(err, &failoverErr) || GetOpsCyberPolicy(c) != nil ||
					(!openAIUsageHasTokens(nonStreamResult.usage) && nonStreamResult.imageCount == 0 && nonStreamResult.searchCount == 0) {
					return nil, err
				}
				responseErr = err
			}
			usage = nonStreamResult.usage
			responseID = strings.TrimSpace(nonStreamResult.responseID)
			imageCount = nonStreamResult.imageCount
			imageOutputSizes = nonStreamResult.imageOutputSizes
			searchCount = nonStreamResult.searchCount
		}
		if responseErr == nil {
			s.bindHTTPResponseAccount(ctx, c, account, responseID)
		}

		// Extract and save Codex usage snapshot from response headers (for OAuth accounts).
		if responseErr == nil && account.UsesOpenAICodexProtocol() {
			if snapshot := ParseCodexRateLimitHeaders(resp.Header); snapshot != nil {
				s.updateCodexUsageSnapshot(ctx, account.ID, snapshot)
			}
		}

		if usage == nil {
			usage = &OpenAIUsage{}
		}

		forwardResult := &OpenAIForwardResult{
			EstimatedUsage:                estimatedUsage,
			RequestID:                     resp.Header.Get("x-request-id"),
			UpstreamHeaders:               resp.Header,
			ResponseID:                    responseID,
			Usage:                         *usage,
			Model:                         originalModel,
			BillingModel:                  billingModel,
			UpstreamModel:                 upstreamModel,
			UpstreamResponseModel:         observedUpstreamResponseModel(c),
			UpstreamResponseModelConflict: observedUpstreamResponseModelConflict(c),
			UpstreamResponseServiceTier:   observedUpstreamResponseServiceTier(c),
			ServiceTier:                   resolvedOpenAIUpstreamServiceTier(c, serviceTier),
			ReasoningEffort:               reasoningEffort,
			Stream:                        reqStream,
			OpenAIWSMode:                  false,
			Duration:                      time.Since(startTime),
			FirstTokenMs:                  firstTokenMs,
		}
		if imageCount > 0 {
			forwardResult.ImageCount = imageCount
			forwardResult.ImageSize = imageSizeTier
			forwardResult.ImageInputSize = imageInputSize
			forwardResult.ImageOutputSizes = imageOutputSizes
			forwardResult.BillingModel = imageBillingModel
		}
		// Grok-native web_search / x_search / tool_search tool invocations (per-1k pricing).
		// Token cost still applies separately when usage is present; search is additive only
		// when search_price_per_1k is configured (nil price → $0 from CalculateSearchCost).
		if searchCount > 0 && account != nil && account.IsGrok() {
			forwardResult.SearchCount = searchCount
		}
		stampOpenAIResponsesUpstreamEndpoint(c, forwardResult)
		return forwardResult, responseErr
	}
}

func shouldForwardOpenAIResponsesViaRawChatCompletions(account *Account) bool {
	if account == nil || account.Type != AccountTypeAPIKey {
		return false
	}
	if account.routesByModel() {
		// Model protocol_rules are the authority. Probe Extra must not collapse
		// Grok/GPT/Muse into Chat Completions.
		return false
	}
	if account.RoutesProtocolByInbound() {
		// 按入站协议分流的供应商（国产厂商等）：显式协议配置优先于异步探针
		// Extra；adaptive 仅在供应商有原生 Responses 端点时直转，否则回退
		// Chat Completions（如 GLM）。
		switch account.GetAPIProtocol() {
		case APIProtocolChatCompletions:
			return true
		case APIProtocolAdaptive:
			return !account.SupportsNativeCNResponses()
		default:
			return false
		}
	}
	if account.IsOllamaCloud() {
		// Ollama Cloud 无 protocol_rules：显式 CC 锁 CC，adaptive / responses
		// 走平台原生 Responses 端点（探针 Extra 不得把协议决策带偏）。
		switch account.GetAPIProtocol() {
		case APIProtocolChatCompletions:
			return true
		case APIProtocolAdaptive, APIProtocolResponses:
			return !account.SupportsNativeCNResponses()
		default:
			return false
		}
	}
	return !openai_compat.ShouldUseResponsesAPI(account.Extra)
}

func (s *OpenAIGatewayService) buildUpstreamRequest(ctx context.Context, c *gin.Context, account *Account, body []byte, token string, isStream bool, promptCacheKey string, isCodexCLI bool) (*http.Request, error) {
	if account.IsSIWCEnabled() {
		return buildOpenAISIWCGatewayRequest(ctx, c, account, body, token)
	}
	// Determine target URL based on account type
	var targetURL string
	switch account.Type {
	case AccountTypeOAuth:
		// OAuth accounts use ChatGPT internal API
		targetURL = chatgptCodexURL
	case AccountTypeSetupToken:
		if account.IsOpenAIOAuthLike() {
			targetURL = chatgptCodexURL
		} else {
			targetURL = openaiPlatformAPIURL
		}
	case AccountTypeAPIKey:
		// API Key accounts use Platform API or custom base URL
		baseURL := account.GetOpenAIBaseURL()
		if account.UsesNativeCNResponses() && account.IsAdaptiveAPIProtocol() {
			baseURL = account.GetCNProtocolBaseURL(APIProtocolResponses)
		}
		if baseURL == "" {
			if account.IsMultiProtocolAPIKey() {
				// 多协议网关缺 base 时必须显式失败：回落官方域名会把第三方 key
				// 明文发到 api.openai.com。
				return nil, fmt.Errorf("account %d has no openai responses base url", account.ID)
			}
			targetURL = openaiPlatformAPIURL
		} else {
			validatedURL, err := s.validateUpstreamBaseURL(baseURL)
			if err != nil {
				return nil, err
			}
			targetURL = buildOpenAIResponsesURLForPlatform(account.Platform, validatedURL)
		}
	default:
		targetURL = openaiPlatformAPIURL
	}
	targetURL = appendOpenAIResponsesRequestPathSuffix(targetURL, openAIResponsesRequestPathSuffix(c))

	// DeepSeek / Kimi / Ollama Cloud 原生 Responses 端点为无状态实现：强制
	// store=false、清除 previous_response_id；携带 conversation 时显式 400。
	body, err := normalizeDeepSeekResponsesRequestBody(account, body)
	if err != nil {
		var statelessErr *openAIResponsesStatelessFieldError
		if errors.As(err, &statelessErr) {
			respondOpenAIStatelessFieldError(c, statelessErr)
		}
		return nil, err
	}

	// Ollama Cloud 请求期定价预检：未定价模型在构造上游请求（即任何上游 I/O）之前
	// 显式 400，且 400 已由 helper 写出。非 UpstreamFailoverError ⇒ 不换号、不写账号处置。
	if err := s.enforceOllamaCloudRequestPricingPreflight(ctx, c, account, body); err != nil {
		return nil, err
	}

	// A WS fallback can carry the same state inside client_metadata.
	body, stateErr := s.guardOpenAICodexTurnStatePayload(c, account, body)
	if stateErr != nil {
		return nil, stateErr
	}
	req, err := http.NewRequestWithContext(ctx, "POST", targetURL, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req = req.WithContext(WithHTTPUpstreamProfile(req.Context(), HTTPUpstreamProfileOpenAI))

	// Build authentication for this request. Agent Identity signs a fresh
	// assertion here; OAuth/PAT/API-key keep their existing Bearer behavior.
	authHeaders, err := s.buildOpenAIAuthenticationHeaders(ctx, account, token)
	if err != nil {
		return nil, fmt.Errorf("build openai authentication headers: %w", err)
	}
	for key, values := range authHeaders {
		for _, value := range values {
			req.Header.Add(key, value)
		}
	}

	// Set headers specific to OAuth accounts (ChatGPT internal API)
	if account.UsesOpenAICodexProtocol() {
		// Required: set Host for ChatGPT API (must use req.Host, not Header.Set)
		req.Host = "chatgpt.com"
		if err := resolveAndSetOpenAIChatGPTAccountHeaders(ctx, s.accountRepo, req.Header, account); err != nil {
			return nil, fmt.Errorf("resolve chatgpt account headers: %w", err)
		}
	}

	// Whitelist passthrough headers. Custom OpenAI-compatible base_url also
	// copies session-id / x-session-id so a same-host hop (vm2api) can pin a slot.
	copyAllowedOpenAIClientHeaders(req.Header, c.Request.Header, openaiAllowedHeaders, account)
	rewriteClaudeClientUAForCustomOpenAIHop(req.Header, account)
	// 客户端回带的 x-codex-turn-state 若已知由其他账号铸造（failover 换号），
	// 剥离后再出站——异账号 blob 与本账号的（指纹收敛后）出站身份自相矛盾。
	s.guardOpenAICodexTurnStateEcho(c, account, req.Header)
	if err := s.applyOpenAICodexTicketForRequest(ctx, c, account, extractOpenAICodexTicketModel(body), req.Header); err != nil {
		return nil, err
	}
	if account.UsesOpenAICodexProtocol() {
		compatMessagesBridge := isOpenAICompatMessagesBridgeContext(c) || isOpenAICompatMessagesBridgeBody(body)
		// 清除客户端透传的 session 头，后续用隔离后的值重新设置，防止跨用户会话碰撞。
		clientConversationID := strings.TrimSpace(req.Header.Get("conversation_id"))
		req.Header.Del("conversation_id")
		req.Header.Del("session_id")

		if compatMessagesBridge {
			req.Header.Del("OpenAI-Beta")
			req.Header.Del("originator")
		} else {
			stripOpenAILegacyResponsesBeta(req.Header)
			req.Header.Set("originator", resolveOpenAIUpstreamOriginator(c, isCodexCLI))
		}
		apiKeyID := getAPIKeyIDFromContext(c)
		if isOpenAIResponsesCompactPath(c) {
			req.Header.Set("accept", "application/json")
			if req.Header.Get("version") == "" {
				req.Header.Set("version", CodexCanonicalClientVersion())
			}
			compactSession := resolveOpenAICompactSessionID(c)
			req.Header.Set("session_id", isolateOpenAIUpstreamSessionID(apiKeyID, codexAccountIdentitySource(c, account), compactSession))
		} else {
			req.Header.Set("accept", "text/event-stream")
		}
		if promptCacheKey != "" {
			isolated := isolateOpenAIUpstreamSessionID(apiKeyID, codexAccountIdentitySource(c, account), promptCacheKey)
			req.Header.Set("session_id", isolated)
			if !compatMessagesBridge || clientConversationID != "" {
				req.Header.Set("conversation_id", isolated)
			}
		}
	} else if isOpenAIResponsesCompactPath(c) {
		// compact 上游是 unary JSON 协议：API-key 账号也显式声明 Accept，
		// 避免 OpenAI 兼容网关按 SSE 返回（#3777 期望行为 4）。
		req.Header.Set("accept", "application/json")
	}

	// Apply custom User-Agent if configured
	customUA := account.GetOpenAIUserAgent()
	if customUA != "" {
		req.Header.Set("user-agent", customUA)
	}

	// 若开启 ForceCodexCLI，则强制将上游 User-Agent 伪装为规范 Codex 身份。
	// 用于网关未透传/改写 User-Agent 时，仍能命中 Codex 侧识别逻辑。
	if s.cfg != nil && s.cfg.Gateway.ForceCodexCLI {
		req.Header.Set("user-agent", CodexCanonicalUserAgent())
	}

	// 账号 namespace 不改变客户端身份基数，但确保 scheduler failover 后不会把
	// 同一组 Codex IDs 发送给另一份 OAuth 凭据。可选指纹收敛随后仍可覆盖这些值。
	applyCodexAccountIdentityHeaders(req.Header, codexAccountIdentitySource(c, account), getAPIKeyIDFromContext(c))

	// 指纹收敛：使用 Forward() 中预计算的收敛 ID 改写出站头，与请求体使用同一份 IDs。
	applyStagedCodexFingerprintHeaders(c, account, req.Header)
	applyCodexFingerprintConvergenceHeaders(c, codexAccountIdentitySource(c, account), req.Header)
	applyCodexDeviceWireProfile(c, account, req.Header, false)

	// 终态收口：强制统一 OAuth 出站身份（User-Agent / originator / version 同源自洽）。
	// 客户端自报身份不参与构造，浏览器型 UA 也因此不会再到达上游（原浏览器 UA 兜底已被吸收）。
	if account.UsesOpenAICodexProtocol() {
		enforceAccountCodexIdentityHeaders(req.Header, s.codexIdentityOverrideUA(account), account)
		s.applyCodexSessionIdentity(c, account, body, req.Header)
		restoreOpenAICodexTicketIdentity(c, req.Header)
	}

	// Ensure required headers exist
	if req.Header.Get("content-type") == "" {
		req.Header.Set("content-type", "application/json")
	}

	// 官方 OpenCode / Command Code 上游收敛为规范客户端 UA：客户端透传的编程库
	// UA 会命中其前置 Cloudflare bot 拦截（CF 1010/403），并被计入账号 403 strike。
	applyOpenCodeUpstreamUserAgent(account, targetURL, req.Header)

	// 账号级请求头覆写（仅 openai api_key 账号启用时生效；OAuth 路径 no-op）
	account.ApplyHeaderOverrides(req.Context(), req.Header)
	applyOpenCodeSessionHeader(c, account, targetURL, req.Header, body, openCodeSessionHintBody(promptCacheKey))
	// x-codex-beta-features：按真实 Codex 的会话级行为补注（在账号级覆写之后，
	// 保证不被覆盖丢失）。
	applyOpenAICodexBetaFeatures(c, account, req.Header)
	setOpenAICodexRoutingHintFromBody(req.Header, account, body)
	logOpenAIRoutingDiagnosticsFromBody(ctx, account, "http", req.Header, body, "not_applicable")

	legacyCompactRequest := isOpenAIResponsesCompactPath(c) && !isOpenAINativeCompactionV2(c)
	body, err = s.applyCodexRequestMetadata(req, body, account, legacyCompactRequest)
	if err != nil {
		return nil, err
	}
	if !legacyCompactRequest {
		body, err = s.applyCodexHTTPWireMetadata(req, body, account)
		if err != nil {
			return nil, err
		}
	}
	// HTTP 顶层字段按官方 ResponsesApiRequest 声明序输出；合成路径原本是
	// Go map 的字母序，必须收口，否则上游可逐字节识别。
	if isCodexOAuthAccount(account) && !legacyCompactRequest && codexRequestSynthesized(c) {
		if reordered, changed := reorderCodexRequestTopLevelJSON(body); changed {
			body = reordered
			if req.Body != nil {
				_ = req.Body.Close()
			}
			req.Body = io.NopCloser(bytes.NewReader(body))
			req.ContentLength = int64(len(body))
			req.GetBody = func() (io.ReadCloser, error) {
				return io.NopCloser(bytes.NewReader(body)), nil
			}
		}
	}
	// client_metadata 是官方 Rust HashMap：按键序随机。HTTP body 与 WS 帧使用
	// 同一份 seed（turn/session id），同一 turn 的重试保持同序，delta 链不被打断。
	if isCodexOAuthAccount(account) && s.codexMapOrderJitterEnabled() && !legacyCompactRequest {
		if reordered, changed := reorderCodexClientMetadataJSON(body); changed {
			body = reordered
			if req.Body != nil {
				_ = req.Body.Close()
			}
			req.Body = io.NopCloser(bytes.NewReader(body))
			req.ContentLength = int64(len(body))
			req.GetBody = func() (io.ReadCloser, error) {
				return io.NopCloser(bytes.NewReader(body)), nil
			}
		}
	}
	// HTTP 出站线序收口：所有改写（指纹收敛、账号 namespace、client_metadata 投影、
	// 账号级覆写、beta-features、routing hint）完成后，删官方不发的头并把 session_id/
	// conversation_id 的隔离值挪到官方 session-id/thread-id。与 WS 握手同一道收口。
	// legacy /responses/compact 与 messages 桥是不同上游契约，不参与收口。
	if account.UsesOpenAICodexProtocol() &&
		!isOpenAICompatMessagesBridgeContext(c) && !isOpenAICompatMessagesBridgeBody(body) &&
		!legacyCompactRequest {
		copyCodexResponseExclusions(c, account, req.Header)
		projectCodexOutboundHeaders(req.Header, false)
	}
	// messages 桥不过收口，但 session/full 收敛写下的下划线 session_id 同样是非官方
	// 线形（官方只有 session-id）：applyCodexRequestMetadata 回填后在此删除。
	// 未开收敛的桥请求保留自身隔离 session_id（device 模式也不写收敛 session）。
	if isOpenAICompatMessagesBridgeContext(c) || isOpenAICompatMessagesBridgeBody(body) {
		if ids := stagedCodexFingerprintIDs(c, account); ids != nil &&
			(ids.mode == codexFingerprintSession || ids.mode == codexFingerprintFull) {
			req.Header.Del("session_id")
		}
	}
	if err := applyOpenAIStandardResponsesCompatibility(req, account, body); err != nil {
		return nil, err
	}
	return req, nil
}

// codexIdentityOverrideUA 返回账号级显式配置的出站 User-Agent，供强制统一身份时作为覆写来源。
// ForceCodexCLI 语义是「强制使用 Codex CLI 身份」，等价于使用网关规范身份，故返回空串；
// 该优先级与历史行为一致（ForceCodexCLI 在账号自定义 UA 之后生效）。
func (s *OpenAIGatewayService) codexIdentityOverrideUA(account *Account) string {
	if s != nil && s.cfg != nil && s.cfg.Gateway.ForceCodexCLI {
		if usesMacOSCodexIdentity(account) {
			return resolveCodexOutboundIdentity("").withMacOSPlatform().userAgent
		}
		return ""
	}
	return codexAccountIdentityOverrideUA(account)
}

func codexAccountIdentityOverrideUA(account *Account) string {
	if !isCodexOAuthAccount(account) {
		return account.GetOpenAIUserAgent()
	}
	if ua := strings.TrimSpace(account.GetOpenAIUserAgent()); ua != "" {
		if usesMacOSCodexIdentity(account) {
			return resolveCodexOutboundIdentity(ua).withMacOSPlatform().userAgent
		}
		return ua
	}
	if profile, ok := resolveCodexDeviceProfile(account); ok {
		return profile.UserAgent
	}
	return ""
}
