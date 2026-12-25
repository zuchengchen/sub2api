package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/Wei-Shaw/sub2api/internal/pkg/requestmodel"
	coderws "github.com/coder/websocket"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

type openAIWSRejectedFieldRetryError struct {
	body   []byte
	reason string
}

func (e *openAIWSRejectedFieldRetryError) Error() string {
	if e == nil || strings.TrimSpace(e.reason) == "" {
		return "retry websocket turn after rejected field normalization"
	}
	return "retry websocket turn after rejected field normalization: " + e.reason
}

func openAIWSRejectedFieldRetryHTTPStatus(message []byte) int {
	for _, value := range gjson.GetManyBytes(message, "status", "status_code", "error.status", "error.status_code") {
		status := int(value.Int())
		if status >= 100 && status <= 599 {
			return status
		}
	}
	return openAIWSErrorHTTPStatus(message)
}

func (s *OpenAIGatewayService) openAIWSIngressInterTurnIdleTimeout() time.Duration {
	if s == nil || s.cfg == nil || s.cfg.Gateway.OpenAIWS.IngressInterTurnIdleTimeoutSeconds <= 0 {
		return 0
	}
	return time.Duration(s.cfg.Gateway.OpenAIWS.IngressInterTurnIdleTimeoutSeconds) * time.Second
}

// newOpenAIWSDownstreamWriteContext binds writes directly to the client
// lifecycle while excluding the separate ingress-lease cancellation signal.
// This lets a lease-loss path finish its current client write before
// ReadOpenAIWSClientMessage sends the retryable close frame.
func newOpenAIWSDownstreamWriteContext(controlCtx context.Context, hooks *OpenAIWSIngressHooks, timeout time.Duration) (context.Context, context.CancelFunc) {
	writeParent := controlCtx
	if hooks != nil && hooks.ClientLifecycleContext != nil {
		writeParent = hooks.ClientLifecycleContext
	}
	if writeParent == nil {
		writeParent = context.Background()
	}
	return context.WithTimeout(writeParent, timeout)
}

// A newer session takes over delivery, never ownership of an earlier
// upstream bill. Settle only evidenced work on the abandoned turn and
// exclude the interruption from account health statistics.
func settleOpenAIWSPreemptedUsage(hooks *OpenAIWSIngressHooks, turn int, result *OpenAIForwardResult) {
	if hooks == nil || hooks.AfterTurn == nil || result == nil || (result.ImageCount <= 0 && !openAIUsageHasTokens(&result.Usage)) {
		return
	}
	result.ClientInterrupted = true
	hooks.AfterTurn(turn, result, errOpenAIWSSessionPreempted)
}

func (s *OpenAIGatewayService) ProxyResponsesWebSocketFromClient(
	ctx context.Context,
	c *gin.Context,
	clientConn *coderws.Conn,
	account *Account,
	token string,
	firstClientMessage []byte,
	hooks *OpenAIWSIngressHooks,
) (returnErr error) {
	receivedAt := time.Now()
	if hooks != nil && !hooks.InitialTurnStartedAt.IsZero() {
		receivedAt = hooks.InitialTurnStartedAt
	}

	if s == nil {
		return errors.New("service is nil")
	}
	if c == nil {
		return errors.New("gin context is nil")
	}
	if clientConn == nil {
		return errors.New("client websocket is nil")
	}
	if account == nil {
		return errors.New("account is nil")
	}
	if exhausted := s.quotaCooldownFailure(account); exhausted != nil {
		return exhausted
	}
	if account.IsSIWCEnabled() {
		return NewOpenAIWSClientCloseError(coderws.StatusPolicyViolation, "SIWC accounts require HTTP/SSE", nil)
	}
	if err := s.validateLegacyOpenAITransport(ctx, account); err != nil {
		return NewOpenAIWSClientCloseError(coderws.StatusPolicyViolation, "This authorization requires HTTP/SSE", err)
	}
	if account.Platform == PlatformOpenAI {
		if err := ValidateOpenAIContinuationInput(firstClientMessage); err != nil {
			return NewOpenAIWSClientCloseError(coderws.StatusPolicyViolation, err.Error(), err)
		}
	}
	if err := validateRetiredOpenAIRequestModel(account, gjson.GetBytes(firstClientMessage, "model").String(), false, ""); err != nil {
		return NewOpenAIWSClientCloseError(coderws.StatusPolicyViolation, err.Error(), err)
	}
	// A handler may reuse the same gin context across account failover attempts.
	// Never let an OAuth attempt's response aliases leak into the next account.
	setCodexToolNameReverse(c, nil)
	if _, err := s.prepareCodexAccountIdentitySource(ctx, c, account); err != nil {
		return err
	}
	restoreClientSession := stageCodexHTTPClientSession(c, account, firstClientMessage)
	defer restoreClientSession()
	s.codexWireProfileForRequest(c, account, firstClientMessage)
	if err := validateOpenAIWSBearerToken(account, token); err != nil {
		return err
	}
	wsSessionScope := resolveOpenAIWSSessionScope(c, account, firstClientMessage)
	nativeTurnState := account.UsesOpenAICodexProtocol() || openai.IsCodexOfficialClientByHeaders(c.GetHeader("User-Agent"), c.GetHeader("originator"))
	if wsSessionScope.Ephemeral {
		defer s.clearOpenAIWSSessionDisabled(wsSessionScope)
	}

	// 预取一次 OpenAI Fast Policy settings，绑定到 ctx，让该 WS session
	// 内所有帧的 evaluateOpenAIFastPolicy 调用复用同一份快照，避免每帧
	// 进入 DB / settingRepo。Trade-off 见 withOpenAIFastPolicyContext 注释。
	if s.settingService != nil {
		if settings, err := s.settingService.GetOpenAIFastPolicySettings(ctx); err == nil && settings != nil {
			ctx = withOpenAIFastPolicyContext(ctx, settings)
		}
	}

	// The handler normally owns this registration across retry attempts. Direct
	// callers still get the same session-scoped preemption behavior here.
	if preemptCtx, cleanupPreempt, armed := s.BeginOpenAIWSIngressSessionPreemptionWithClient(ctx, c, account, firstClientMessage, clientConn); armed {
		ctx = preemptCtx
		defer cleanupPreempt()
		defer func() {
			if isOpenAIWSSessionPreempted(ctx) {
				returnErr = errOpenAIWSSessionPreempted
			}
		}()
	}

	// An earlier account may already have created the connection-owned reader.
	// Other transport modes consume that same queue, but retain their own close
	// semantics rather than treating a graceful peer close as control cancellation.
	if reader := openAIWSExistingInterruptClientReader(c, clientConn); reader != nil && reader.closed.Err() != nil {
		return nil
	}
	wsDecision := s.getOpenAIWSProtocolResolver().Resolve(account)
	firstRoutingModel := gjson.GetBytes(firstClientMessage, "model").String()
	if s.openAICookieWSModeConfigured() && hooks != nil && hooks.MapRequestModel != nil {
		mapped, mapErr := hooks.MapRequestModel(1, firstRoutingModel)
		if mapErr != nil {
			return mapErr
		}
		if strings.TrimSpace(mapped) != "" {
			firstRoutingModel = mapped
		}
	}
	// Native WS ingress always maps its response.create model, including
	// accounts whose HTTP requests otherwise use passthrough semantics.
	cookieWS := s.openAICookieWSEnabledForModel(account, normalizeOpenAIModelForUpstream(account, account.GetMappedModel(firstRoutingModel)))
	if cookieWS {
		wsDecision = OpenAIWSProtocolDecision{Transport: OpenAIUpstreamTransportResponsesWebsocketV2, Reason: "cookie_ws"}
	}
	forceHTTPBridge := account.Platform == PlatformGrok ||
		(s.pluginManager != nil && s.pluginManager.ShouldRouteOpenAIOAuth(account)) ||
		s.openAICookieWSHTTPOnlyModel(account, normalizeOpenAIModelForUpstream(account, account.GetMappedModel(firstRoutingModel)))
	if cookieWS {
		forceHTTPBridge = false
	} else if !forceHTTPBridge && wsDecision.Transport == OpenAIUpstreamTransportResponsesWebsocketV2 {
		var disabledReason string
		ctx, disabledReason = s.beginOpenAIWSSessionRequest(ctx, c, wsSessionScope, firstClientMessage, time.Now())
		forceHTTPBridge = disabledReason != ""
	}
	modeRouterV2Enabled := s != nil && s.cfg != nil && s.cfg.Gateway.OpenAIWS.ModeRouterV2Enabled
	ingressMode := OpenAIWSIngressModeCtxPool
	var passthroughBridge *openAIWSPassthroughEdgeBridge
	if modeRouterV2Enabled && !forceHTTPBridge && !cookieWS {
		ingressMode = account.ResolveOpenAIResponsesWebSocketV2Mode(s.cfg.Gateway.OpenAIWS.IngressModeDefault)
		if ingressMode == OpenAIWSIngressModeOff {
			return NewOpenAIWSClientCloseError(
				coderws.StatusPolicyViolation,
				"websocket mode is disabled for this account",
				nil,
			)
		}
		switch ingressMode {
		case OpenAIWSIngressModePassthrough:
			if wsDecision.Transport != OpenAIUpstreamTransportResponsesWebsocketV2 {
				return fmt.Errorf("websocket ingress requires ws_v2 transport, got=%s", wsDecision.Transport)
			}
			if s.shouldBridgeOpenAIWSPassthroughFirstMessage(account, firstClientMessage) {
				forceHTTPBridge = true
				break
			}
			// 首轮准入由握手路径完成；后续 response.create 会在写入上游前
			// 依次回调 BeforeRequest 和 BeforeTurn，并在终止或失败时回调
			// AfterTurn，从而覆盖 turn 级利润复核、定价冻结和并发槽位释放。
			passthroughErr := s.proxyResponsesWebSocketV2Passthrough(
				ctx,
				c,
				clientConn,
				account,
				token,
				firstClientMessage,
				hooks,
				wsDecision,
			)
			if !errors.As(passthroughErr, &passthroughBridge) {
				return passthroughErr
			}
			forceHTTPBridge = true
		case OpenAIWSIngressModeHTTPBridge:
			forceHTTPBridge = true
		case OpenAIWSIngressModeCtxPool, OpenAIWSIngressModeShared, OpenAIWSIngressModeDedicated:
			// continue
		default:
			return NewOpenAIWSClientCloseError(
				coderws.StatusPolicyViolation,
				"websocket mode only supports ctx_pool/passthrough/http_bridge",
				nil,
			)
		}
	}
	if !forceHTTPBridge && wsDecision.Transport != OpenAIUpstreamTransportResponsesWebsocketV2 {
		return fmt.Errorf("websocket ingress requires ws_v2 transport, got=%s", wsDecision.Transport)
	}
	dedicatedMode := modeRouterV2Enabled && ingressMode == OpenAIWSIngressModeDedicated

	wsURL := ""
	wsHost := "-"
	wsPath := "-"
	if forceHTTPBridge {
		wsHost = "xai-http-bridge"
		wsPath = "/v1/responses"
	} else {
		var err error
		wsURL, err = s.buildOpenAIResponsesWSURL(account)
		if err != nil {
			return fmt.Errorf("build ws url: %w", err)
		}
		if parsedURL, parseErr := url.Parse(wsURL); parseErr == nil && parsedURL != nil {
			wsHost = normalizeOpenAIWSLogValue(parsedURL.Host)
			wsPath = normalizeOpenAIWSLogValue(parsedURL.Path)
		}
	}
	debugEnabled := isOpenAIWSModeDebugEnabled()
	isCodexCLI := openai.IsCodexOfficialClientByHeaders(c.GetHeader("User-Agent"), c.GetHeader("originator")) || (s.cfg != nil && s.cfg.Gateway.ForceCodexCLI)

	type openAIWSClientPayload struct {
		payloadRaw               []byte
		accountIdentitySourceRaw []byte
		rawForHash               []byte
		promptCacheKey           string
		previousResponseID       string
		originalModel            string
		imageBillingModel        string
		imageSizeTier            string
		imageInputSize           string
		payloadBytes             int
		requestedReasoningEffort *string
	}
	ingressSessionOriginalModel := ""
	var webSearchHistory openAIWSWebSearchHistory
	applyPayloadMutation := func(current []byte, path string, value any) ([]byte, error) {
		next, err := sjson.SetBytes(current, path, value)
		if err == nil {
			return next, nil
		}

		// 仅在确实需要修改 payload 且 sjson 失败时，退回 map 路径确保兼容性。
		payload := make(map[string]any)
		if unmarshalErr := json.Unmarshal(current, &payload); unmarshalErr != nil {
			return nil, err
		}
		switch path {
		case "type", "model":
			payload[path] = value
		case "client_metadata." + openAIWSTurnMetadataHeader:
			setOpenAIWSTurnMetadata(payload, fmt.Sprintf("%v", value))
		case "client_metadata.x-codex-window-id":
			setOpenAIWSWindowIDMetadata(payload, fmt.Sprintf("%v", value))
		default:
			return nil, err
		}
		rebuilt, marshalErr := json.Marshal(payload)
		if marshalErr != nil {
			return nil, marshalErr
		}
		return rebuilt, nil
	}

	// Retain only the last accepted client window. Never feed a synthesized
	// or account-scoped upstream ID back through identity normalization.
	var acceptedWindowID string
	preserveSourceToolUUIDs := s.preserveCodexToolUUIDs(c, account, firstClientMessage)
	parseClientPayload := func(turn int, raw []byte) (openAIWSClientPayload, error) {
		trimmed := bytes.TrimSpace(raw)
		if len(trimmed) == 0 {
			return openAIWSClientPayload{}, NewOpenAIWSClientCloseError(coderws.StatusPolicyViolation, "empty websocket request payload", nil)
		}
		if !gjson.ValidBytes(trimmed) {
			return openAIWSClientPayload{}, NewOpenAIWSClientCloseError(coderws.StatusPolicyViolation, "invalid websocket request payload", errors.New("invalid json"))
		}
		if hooks != nil && hooks.CheckFrameModel != nil {
			if err := hooks.CheckFrameModel(turn, trimmed); err != nil {
				return openAIWSClientPayload{}, err
			}
		}
		// 帧内重复字段会让这里 gjson 读到的首个值与后续重编码/上游读到的值分叉
		// （GHSA-p3r4-jcm3-2hph），在解析或改写上游请求之前拒绝。
		if field, conflict := requestmodel.ConflictingField("application/json", trimmed); conflict {
			return openAIWSClientPayload{}, NewOpenAIWSClientCloseError(coderws.StatusPolicyViolation, fmt.Sprintf("websocket request payload declares field %.64q more than once", field), nil)
		}

		values := gjson.GetManyBytes(trimmed, "type", "model", "prompt_cache_key", "previous_response_id")
		eventType := strings.TrimSpace(values[0].String())
		normalized := trimmed
		switch eventType {
		case "":
			eventType = "response.create"
			next, setErr := applyPayloadMutation(normalized, "type", eventType)
			if setErr != nil {
				return openAIWSClientPayload{}, NewOpenAIWSClientCloseError(coderws.StatusPolicyViolation, "invalid websocket request payload", setErr)
			}
			normalized = next
		case "response.create":
		case "response.append":
			return openAIWSClientPayload{}, NewOpenAIWSClientCloseError(
				coderws.StatusPolicyViolation,
				"response.append is not supported in ws v2; use response.create with previous_response_id",
				nil,
			)
		default:
			return openAIWSClientPayload{}, NewOpenAIWSClientCloseError(
				coderws.StatusPolicyViolation,
				fmt.Sprintf("unsupported websocket request type: %s", eventType),
				nil,
			)
		}
		beginOpenAIResponsesValidation(c, normalized)
		requestedReasoningEffort := CanonicalRequestedReasoningEffort(normalized, strings.TrimSpace(values[1].String()))
		if next, policyErr := applyOpenAIWSReasoningEffortPolicy(normalized, hooks); policyErr != nil {
			return openAIWSClientPayload{}, NewOpenAIWSClientCloseError(coderws.StatusPolicyViolation, policyErr.Error(), policyErr)
		} else {
			normalized = next
		}
		normalized = s.rewriteOpenAIClientLocalTimeForRequest(c, account, normalized)
		if account.IsOpenAIOAuthLike() {
			aliasedBody, reverse, aliased, aliasErr := aliasOpenAIOAuthReservedToolNamesBody(normalized)
			if aliasErr != nil {
				return openAIWSClientPayload{}, NewOpenAIWSClientCloseError(coderws.StatusPolicyViolation, aliasErr.Error(), aliasErr)
			}
			updateCodexToolNameReverseForWSFrame(c, normalized, reverse)
			if aliased {
				normalized = aliasedBody
			}
		}

		originalModel := strings.TrimSpace(values[1].String())
		modelMissing := originalModel == ""
		if originalModel == "" {
			// 入站 WS 长会话里，部分客户端只在第一轮 response.create 上声明
			// model，后续 turn 复用同一 session-level model。为避免因省略
			// model 直接断开用户连接，这里回落到上一轮已通过校验的客户端模型，
			// 并在下方写回上游 payload，保证账号模型映射/fast policy/图片权限
			// 仍按同一模型执行。
			originalModel = ingressSessionOriginalModel
			if originalModel == "" {
				return openAIWSClientPayload{}, NewOpenAIWSClientCloseError(
					coderws.StatusPolicyViolation,
					"model is required in response.create payload",
					nil,
				)
			}
		}
		promptCacheKey := strings.TrimSpace(values[2].String())
		previousResponseID := strings.TrimSpace(values[3].String())
		if turn == 1 && account.Platform == PlatformOpenAI {
			if err := ValidateOpenAIContinuationInput(normalized); err != nil {
				return openAIWSClientPayload{}, NewOpenAIWSClientCloseError(coderws.StatusPolicyViolation, err.Error(), err)
			}
		}
		if err := s.validateOpenAIResponseAuthOwner(ctx, c, account, previousResponseID); err != nil {
			return openAIWSClientPayload{}, NewOpenAIWSClientCloseError(coderws.StatusPolicyViolation, err.Error(), err)
		}
		previousResponseIDKind := ClassifyOpenAIPreviousResponseIDKind(previousResponseID)
		if previousResponseID != "" && previousResponseIDKind == OpenAIPreviousResponseIDKindMessageID {
			return openAIWSClientPayload{}, NewOpenAIWSClientCloseError(
				coderws.StatusPolicyViolation,
				"previous_response_id must be a response.id (resp_*), not a message id",
				nil,
			)
		}
		frameTurnMetadata := gjson.GetBytes(normalized, "client_metadata."+gjsonEscapeKey(openAIWSTurnMetadataHeader))
		if turnMetadata := strings.TrimSpace(c.GetHeader(openAIWSTurnMetadataHeader)); !frameTurnMetadata.Exists() && (turnMetadata != "" || acceptedWindowID != "") {
			windowID := openAIWSPayloadCodexWindowID(normalized)
			if windowID == "" {
				windowID = acceptedWindowID
			}
			if windowID != "" {
				var windowErr error
				turnMetadata, windowErr = sjson.Set(turnMetadata, "window_id", windowID)
				if windowErr != nil {
					return openAIWSClientPayload{}, NewOpenAIWSClientCloseError(coderws.StatusPolicyViolation, "invalid websocket window metadata", windowErr)
				}
			}
			// The Upgrade may describe prewarm. A later frame owns its turn
			// metadata, including an explicitly empty value.
			if gjson.GetBytes(normalized, "generate").Type != gjson.False && gjson.Get(turnMetadata, "request_kind").String() == "prewarm" {
				// A normal frame must not inherit the connection setup kind.
				var stripErr error
				turnMetadata, stripErr = sjson.Delete(turnMetadata, "request_kind")
				if stripErr != nil {
					return openAIWSClientPayload{}, NewOpenAIWSClientCloseError(coderws.StatusPolicyViolation, "invalid websocket request payload", stripErr)
				}
			}
			next, setErr := applyPayloadMutation(normalized, "client_metadata."+openAIWSTurnMetadataHeader, turnMetadata)
			if setErr != nil {
				return openAIWSClientPayload{}, NewOpenAIWSClientCloseError(coderws.StatusPolicyViolation, "invalid websocket request payload", setErr)
			}
			normalized = next
		}
		accountIdentitySourceRaw := append([]byte(nil), normalized...)
		accountIdentityPayload, identityErr := s.applyCodexIdentityToWSPayload(c, account, normalized)
		if identityErr != nil {
			return openAIWSClientPayload{}, NewOpenAIWSClientCloseError(coderws.StatusPolicyViolation, "invalid websocket identity metadata", identityErr)
		}
		normalized = accountIdentityPayload
		apiKey := getAPIKeyFromContext(c)
		imageGenerationAllowed := GroupAllowsImageGeneration(apiKeyGroup(apiKey))
		codexImageGenerationExplicitToolPolicy := codexImageGenerationExplicitToolPolicyAllow
		if isCodexCLI {
			codexImageGenerationExplicitToolPolicy = account.CodexImageGenerationExplicitToolPolicy()
		}
		codexBridgeEnabled := isCodexCLI &&
			!isOpenAIResponsesLiteWebSocketPayload(normalized) &&
			imageGenerationAllowed &&
			codexImageGenerationExplicitToolPolicy != codexImageGenerationExplicitToolPolicyStrip &&
			s.isCodexImageGenerationBridgeEnabled(ctx, account, apiKey)
		if codexBridgeEnabled {
			payloadMap := make(map[string]any)
			if err := decodeOpenAIJSONUseNumber(normalized, &payloadMap); err != nil {
				return openAIWSClientPayload{}, NewOpenAIWSClientCloseError(coderws.StatusPolicyViolation, "invalid websocket request payload", err)
			}
			bridgeModified := false
			if ensureOpenAIResponsesImageGenerationTool(payloadMap) {
				bridgeModified = true
				logOpenAIWSModeInfo("ingress_ws_codex_image_tool_injected account_id=%d", account.ID)
			}
			if ensureOpenAIResponsesImageGenerationToolChoiceAuto(payloadMap) {
				bridgeModified = true
				logOpenAIWSModeInfo("ingress_ws_codex_image_tool_choice_auto account_id=%d", account.ID)
			}
			if normalizeOpenAIResponsesImageGenerationTools(payloadMap) {
				bridgeModified = true
			}
			if applyCodexImageGenerationBridgeInstructions(payloadMap) {
				bridgeModified = true
				logOpenAIWSModeInfo("ingress_ws_codex_image_bridge_instructions_added account_id=%d", account.ID)
			}
			if bridgeModified {
				rebuilt, marshalErr := json.Marshal(payloadMap)
				if marshalErr != nil {
					return openAIWSClientPayload{}, NewOpenAIWSClientCloseError(coderws.StatusPolicyViolation, "invalid websocket request payload", marshalErr)
				}
				normalized = rebuilt
			}
		}
		requestModel := originalModel
		if err := validateRetiredOpenAIRequestModel(account, originalModel, false, ""); err != nil {
			return openAIWSClientPayload{}, NewOpenAIWSClientCloseError(coderws.StatusPolicyViolation, err.Error(), err)
		}
		if hooks != nil && hooks.MapRequestModel != nil {
			mappedModel, mapErr := hooks.MapRequestModel(turn, originalModel)
			if mapErr != nil {
				return openAIWSClientPayload{}, mapErr
			}
			if mappedModel = strings.TrimSpace(mappedModel); mappedModel != "" {
				requestModel = mappedModel
			}
		}
		// Keep the original redirect through account resolution. Otherwise
		// an account mapping for the 6.3 target could override this turn.
		if account.IsOpenAI() {
			requestModel = openAITextBodyModel(originalModel, "", requestModel)
		}
		mappedModel := resolveOpenAIForwardModel(account, requestModel, "")
		if err := validateRetiredOpenAIRequestModel(account, requestModel, false, mappedModel); err != nil {
			return openAIWSClientPayload{}, NewOpenAIWSClientCloseError(coderws.StatusPolicyViolation, err.Error(), err)
		}
		if err := s.CheckOpenAIAstraModelPolicy(ctx, account, requestModel); err != nil {
			return openAIWSClientPayload{}, NewOpenAIWSClientCloseError(coderws.StatusPolicyViolation, "model is no longer available on this account; reconnect", err)
		}
		upstreamModel := normalizeOpenAIModelForUpstream(account, mappedModel)
		if cookieWS && !s.openAICookieWSEnabledForModel(account, upstreamModel) {
			return openAIWSClientPayload{}, NewOpenAIWSClientCloseError(coderws.StatusPolicyViolation, "this Cookie websocket session does not support switching models", nil)
		}
		if !cookieWS && forceHTTPBridge && s.openAICookieWSEnabledForModel(account, upstreamModel) {
			return openAIWSClientPayload{}, NewOpenAIWSClientCloseError(coderws.StatusPolicyViolation, "reconnect to use gpt-6-astra with its verified Cookie websocket", nil)
		}
		if modelMissing || upstreamModel != originalModel {
			next, setErr := applyPayloadMutation(normalized, "model", upstreamModel)
			if setErr != nil {
				return openAIWSClientPayload{}, NewOpenAIWSClientCloseError(coderws.StatusPolicyViolation, "invalid websocket request payload", setErr)
			}
			normalized = next
		}
		if next, policyErr := normalizeOpenAIWSEffort(account, normalized, upstreamModel, hooks); policyErr != nil {
			return openAIWSClientPayload{}, s.handleOpenAIWSEffortError(ctx, c, clientConn, hooks, policyErr)
		} else {
			normalized = next
		}
		prepared, preflightErr := prepareOpenAIFinalWSProtocol(c, account, upstreamModel, normalized, webSearchHistory.begin(account, normalized))
		if preflightErr != nil {
			return openAIWSClientPayload{}, s.writeOpenAIProtocolValidationWS(ctx, c, clientConn, hooks, preflightErr)
		}
		normalized = prepared
		responsesLite := openAIResponsesLiteForNormalization(account, upstreamModel, "", normalized)
		if compatibilityBody, compatibilityChanged, compatibilityErr := normalizeOpenAIResponsesWebSocketCompatibilityBodyWithConfig(s.cfg, normalized, account, responsesLite, preserveSourceToolUUIDs); compatibilityErr != nil {
			return openAIWSClientPayload{}, NewOpenAIWSClientCloseError(coderws.StatusPolicyViolation, "invalid websocket request payload", compatibilityErr)
		} else if compatibilityChanged {
			normalized = compatibilityBody
		}
		SetOpsUpstreamModel(c, upstreamModel)
		if isCodexCLI && codexImageGenerationExplicitToolPolicy == codexImageGenerationExplicitToolPolicyStrip {
			if stripped, changed, stripErr := stripOpenAIImageGenerationToolsFromRawPayload(normalized); stripErr != nil {
				return openAIWSClientPayload{}, NewOpenAIWSClientCloseError(coderws.StatusPolicyViolation, "invalid websocket request payload", stripErr)
			} else if changed {
				normalized = stripped
				logOpenAIWSModeInfo("ingress_ws_codex_image_tool_stripped_by_policy account_id=%d", account.ID)
			}
		}
		imageIntent := IsImageGenerationIntentForPlatformValidated(openAIResponsesEndpoint, originalModel, normalized, account.Platform)
		if imageIntent && !imageGenerationAllowed {
			return openAIWSClientPayload{}, NewOpenAIWSClientCloseError(coderws.StatusPolicyViolation, ImageGenerationPermissionMessage(), nil)
		}
		imageBillingModel := ""
		imageSizeTier := ""
		imageInputSize := ""
		if imageIntent {
			var imageCfgErr error
			imageCfg, imageCfgErr := resolveOpenAIResponsesImageBillingConfigDetailedFromBody(normalized, originalModel)
			if imageCfgErr != nil {
				return openAIWSClientPayload{}, NewOpenAIWSClientCloseError(coderws.StatusPolicyViolation, imageCfgErr.Error(), imageCfgErr)
			}
			imageBillingModel = imageCfg.Model
			imageSizeTier = imageCfg.SizeTier
			imageInputSize = imageCfg.InputSize
		}

		// Apply OpenAI Fast Policy on the response.create frame using the same
		// evaluator/normalize/scope rules as the HTTP entrypoints. This is the
		// single integration point for all WS ingress turns (first + follow-up
		// frames flow through here).
		//
		// Model fallback: first turn still requires model at the handler layer；
		// follow-up response.create frames may omit it and then reuse
		// ingressSessionOriginalModel. We always write a concrete upstream model
		// before evaluating policy, so whitelist / filter behavior remains stable.
		policyApplied, blocked, policyErr := s.applyOpenAIFastPolicyToWSResponseCreate(ctx, account, upstreamModel, normalized)
		if policyErr != nil {
			return openAIWSClientPayload{}, NewOpenAIWSClientCloseError(coderws.StatusPolicyViolation, "invalid websocket request payload", policyErr)
		}
		if blocked != nil {
			MarkOpsClientBusinessLimited(c, OpsClientBusinessLimitedReasonLocalPolicyDenied)
			// Send a Realtime-style error event to the client first, then
			// signal the handler to close the connection with PolicyViolation.
			// We intentionally do NOT forward this frame upstream.
			//
			// coder/websocket@v1.8.14 Conn.Write is synchronous and flushes
			// the underlying bufio writer before returning (write.go:42 →
			// 307-311), and the subsequent close handshake re-acquires the
			// same writeFrameMu, so the error event is guaranteed to reach
			// the kernel send buffer before any close frame is queued.
			eventBytes := buildOpenAIFastPolicyBlockedWSEvent(blocked)
			if eventBytes != nil {
				writeCtx, cancel := newOpenAIWSDownstreamWriteContext(ctx, hooks, s.openAIWSWriteTimeout())
				_ = clientConn.Write(writeCtx, coderws.MessageText, eventBytes)
				cancel()
			}
			return openAIWSClientPayload{}, NewOpenAIWSClientCloseError(
				coderws.StatusPolicyViolation,
				blocked.Message,
				blocked,
			)
		}
		normalized = policyApplied
		if validationErr := validateOpenAIOAuthFinalRequest(c, account, upstreamModel, "", normalized); validationErr != nil {
			return openAIWSClientPayload{}, s.writeOpenAIProtocolValidationWS(ctx, c, clientConn, hooks, validationErr)
		}
		ingressSessionOriginalModel = originalModel

		return openAIWSClientPayload{
			payloadRaw:               normalized,
			accountIdentitySourceRaw: accountIdentitySourceRaw,
			rawForHash:               trimmed,
			promptCacheKey:           promptCacheKey,
			previousResponseID:       previousResponseID,
			originalModel:            originalModel,
			imageBillingModel:        imageBillingModel,
			imageSizeTier:            imageSizeTier,
			imageInputSize:           imageInputSize,
			payloadBytes:             len(normalized),
			requestedReasoningEffort: requestedReasoningEffort,
		}, nil
	}

	writeClientMessage := func(message []byte) error {
		writeCtx, cancel := newOpenAIWSDownstreamWriteContext(ctx, hooks, s.openAIWSWriteTimeout())
		defer cancel()
		message = restoreCodexToolNamesFromContext(c, message)
		message = rewriteCodexResponseMetadataModelsETag(getOpenAIGroupIDFromContext(c), message)
		err := clientConn.Write(writeCtx, coderws.MessageText, message)
		if err == nil {
			s.noteOpenAICodexTurnStateEvent(c, account, message)
		}
		return err
	}

	readClientMessage := func() ([]byte, error) {
		idleTimeout := s.openAIWSIngressInterTurnIdleTimeout()
		// A previous ctx_pool account attempt may already own the socket reader.
		// Reuse it if routing falls back to the HTTP bridge on this same socket.
		if reader := openAIWSExistingInterruptClientReader(c, clientConn); reader != nil {
			return reader.next(ctx, idleTimeout)
		}
		msgType, payload, readErr := ReadOpenAIWSClientMessage(
			ctx,
			clientConn,
			idleTimeout,
			coderws.StatusNormalClosure,
			"websocket idle timeout",
		)
		if readErr != nil {
			var closeErr *OpenAIWSClientCloseError
			if errors.As(readErr, &closeErr) && closeErr.StatusCode() == coderws.StatusNormalClosure {
				logOpenAIWSModeInfo("ingress_ws_inter_turn_idle_timeout account_id=%d timeout_seconds=%d", account.ID, int(idleTimeout.Seconds()))
			}
			return nil, readErr
		}
		if msgType != coderws.MessageText && msgType != coderws.MessageBinary {
			return nil, NewOpenAIWSClientCloseError(
				coderws.StatusPolicyViolation,
				fmt.Sprintf("unsupported websocket client message type: %s", msgType.String()),
				nil,
			)
		}
		return payload, nil
	}

	var firstPayload openAIWSClientPayload
	var err error
	if passthroughBridge != nil {
		firstPayload = openAIWSClientPayload{
			payloadRaw:               passthroughBridge.payload,
			rawForHash:               firstClientMessage,
			accountIdentitySourceRaw: firstClientMessage,
			payloadBytes:             len(passthroughBridge.payload),
			originalModel:            passthroughBridge.originalModel,
			requestedReasoningEffort: passthroughBridge.requestedReasoningEffort,
		}
		ingressSessionOriginalModel = firstPayload.originalModel
	} else {
		firstPayload, err = parseClientPayload(1, firstClientMessage)
		if err != nil {
			return err
		}
	}
	firstRoutingFields := gjson.GetManyBytes(firstPayload.payloadRaw, "model", "service_tier")
	if failure := openAIModelCooldownFailure(account, firstRoutingFields[0].String()); failure != nil {
		return failure
	}

	useHTTPBridge := !cookieWS && (forceHTTPBridge || s.shouldBridgeOpenAIWSHTTP(account, firstPayload.payloadBytes, firstPayload.previousResponseID))
	if useHTTPBridge || cookieWS || ingressMode != OpenAIWSIngressModeCtxPool {
		pendingSourcePreconnection(c).Close()
	}
	turnState := strings.TrimSpace(c.GetHeader(openAIWSTurnStateHeader))
	stateStore := s.getOpenAIWSStateStore()
	groupID := getOpenAIGroupIDFromContext(c)
	apiKeyID := getAPIKeyIDFromContext(c)
	storeDisabledConnMode := s.openAIWSStoreDisabledConnMode()
	sessionHash := ""
	preferredConnID := ""
	storeDisabled := false
	refreshIngressRouteState := func(payload openAIWSClientPayload) {
		// 会话级状态按执行作用域隔离：codex 多智能体共用 session-id，只有线程标识能把
		// 父线程与子智能体区分开；匿名状态仅在当前连接内共享。账号粘性仍由 handler 决定。
		sessionHash, _ = resolveOpenAIWSExecutionScope(c, payload.rawForHash, apiKeyID)
		if sessionHash == "" {
			sessionHash = openAIWSLocalStateScope(c, apiKeyID)
		}
		preferredConnID = ""
		storeDisabled = s.isOpenAIWSStoreDisabledInRequestRaw(payload.payloadRaw, account)
		if useHTTPBridge {
			// Sticky account affinity may be shared, but an HTTP bridge must not
			// inherit another connection's native WS turn state or socket binding.
			return
		}
		if !account.IsOpenAIOAuthLike() && turnState == "" && stateStore != nil && sessionHash != "" {
			if savedTurnState, ok := stateStore.GetSessionTurnStateForAccount(groupID, sessionHash, account); ok {
				turnState = savedTurnState
			}
		}

		if stateStore != nil && payload.previousResponseID != "" {
			if connID, ok := stateStore.GetResponseConn(payload.previousResponseID); ok {
				preferredConnID = connID
			}
		}

		if stateStore != nil && payload.previousResponseID == "" && sessionHash != "" {
			if connID, ok := stateStore.GetSessionConn(groupID, sessionHash); ok {
				preferredConnID = connID
			}
		}
	}
	refreshIngressRouteState(firstPayload)

	runHTTPBridge := func(edgeFailure *UpstreamFailoverError) error {
		edgeRecovery := edgeFailure != nil
		bridgeThreshold, bridgeThresholdSource := s.openAIWSHTTPBridgeThreshold(account)
		logOpenAIWSModeInfo(
			"ingress_ws_http_bridge_start account_id=%d account_type=%s payload_bytes=%d threshold_bytes=%d threshold_source=%s has_session_hash=%v store_disabled=%v",
			account.ID,
			account.Type,
			firstPayload.payloadBytes,
			bridgeThreshold,
			bridgeThresholdSource,
			sessionHash != "",
			storeDisabled,
		)
		// A bridge reuses response state during this account attempt only.
		// The next account must see the original downstream request.
		if c != nil && c.Request != nil && c.Request.Header != nil {
			headers := c.Request.Header
			key := http.CanonicalHeaderKey(openAIWSTurnStateHeader)
			initial, present := headers[key]
			defer func() {
				if present {
					headers[key] = initial
				} else {
					delete(headers, key)
				}
			}()
		}
		currentBridgePayload := firstPayload
		// Keep the first turn as the stable conversation seed. The mapped model
		// is resolved again for each turn below so an in-connection model switch
		// cannot reuse another model's upstream cache identity.
		grokCacheSeedPayload := firstPayload.payloadRaw
		history := openAIWSLegacyBridgeHistory{budget: &ResponsesWSBridgeHistory{}}
		if hooks != nil && hooks.BridgeHistory != nil {
			history.budget = hooks.BridgeHistory
		}
		defer history.close()
		historyLost := false
		lastBridgeWindowID := ""
		var bridgeReplayInput []json.RawMessage
		bridgeReplayInputExists := false
		bridgeLastResponseID := ""
		var bridgeAccountFailoverInput []json.RawMessage
		bridgeAccountFailoverInputExists := false
		bridgeHistoryComplete := false
		bridgeObservedOutput := openAIWSObservedOutputProvenance{legacyPrefix: account.Platform != PlatformOpenAI}
		bridgeObservedFailoverOutput := openAIWSObservedOutputProvenance{legacyPrefix: account.Platform != PlatformOpenAI}
		for turn := 1; ; turn++ {
			// Explicit API-key HTTP bridge mode also supports prompt-only
			// generation with omitted input. An explicit prewarm, empty input
			// array or generate=false is never an inference request.
			allowOmitted := !edgeRecovery && ingressMode == OpenAIWSIngressModeHTTPBridge && account.IsOpenAIApiKey()
			if account.Platform == PlatformOpenAI && (openAIWSBridgePrewarm(currentBridgePayload.rawForHash, allowOmitted) || openAIWSBridgePrewarm(currentBridgePayload.payloadRaw, allowOmitted)) {
				return NewOpenAIWSClientCloseError(coderws.StatusTryAgainLater, "websocket prewarm unavailable over HTTP, please retry later", nil)
			}
			upstreamModel := openAIWSPayloadStringFromRaw(currentBridgePayload.payloadRaw, "model")
			if turn > 1 && hooks != nil && hooks.BeforeRequest != nil {
				if err := hooks.BeforeRequest(turn, currentBridgePayload.rawForHash, currentBridgePayload.originalModel); err != nil {
					return err
				}
			}
			if turn > 1 {
				if err := s.quotaFailureForWSTurn(ctx, account, currentBridgePayload.rawForHash, currentBridgePayload.originalModel, upstreamModel); err != nil {
					return err
				}
			}
			// ctx_pool admitted and observed its initial frame before acquiring
			// the lease. Passthrough observed it before the handshake.
			if (turn > 1 || !edgeRecovery || passthroughBridge != nil) && hooks != nil && hooks.BeforeTurn != nil {
				if err := hooks.BeforeTurn(turn); err != nil {
					return err
				}
			}
			if (turn > 1 || !edgeRecovery) && hooks != nil && hooks.ObserveClientTurn != nil {
				hooks.ObserveClientTurn(turn, currentBridgePayload.rawForHash, upstreamModel)
			}
			if turnState != "" && c != nil && c.Request != nil {
				c.Request.Header.Set(openAIWSTurnStateHeader, turnState)
			}
			if c != nil && sessionHash != "" {
				c.Set(openAIWSIngressSessionHashContextKey, sessionHash)
			}
			// Only client-supplied window IDs indicate compaction. Synthesized
			// upstream metadata can change when a client omits a window.
			_, contextWindowBoundary, boundaryErr := normalizeOpenAIWSContextWindowBoundary(
				currentBridgePayload.rawForHash,
				lastBridgeWindowID,
			)
			if boundaryErr != nil {
				return fmt.Errorf("normalize Codex websocket http bridge context-window boundary: %w", boundaryErr)
			}
			if contextWindowBoundary.Changed {
				historyLost = false
				bridgeHistoryComplete = false
				bridgeLastResponseID = ""
				bridgeObservedOutput.reset()
				bridgeObservedFailoverOutput.reset()
				bridgeReplayInput = nil
				bridgeReplayInputExists = false
				bridgeAccountFailoverInput = nil
				bridgeAccountFailoverInputExists = false
				history.resize(0)
				logOpenAIWSModeInfo(
					"ingress_ws_http_bridge_context_window_changed account_id=%d turn=%d action=reset_bridge_replay_state previous_window_id=%s current_window_id=%s previous_response_id_removed=%v",
					account.ID,
					turn,
					truncateOpenAIWSLogValue(lastBridgeWindowID, openAIWSIDValueMaxLen),
					truncateOpenAIWSLogValue(contextWindowBoundary.WindowID, openAIWSIDValueMaxLen),
					contextWindowBoundary.PreviousResponseIDRemoved,
				)
			}
			// 剥离本会话已知失效的加密项，阻断同一失效密文随历史反复触发上游拒绝。
			// 历史序列须同步剥离，否则与已剥离的当前 input 项错位，prefix 复用失配。
			turnHistoryFiltered := !openAIUnambiguousJSONObject(currentBridgePayload.rawForHash)
			if invalidDigests := s.sessionInvalidEncryptedContentDigests(groupID, sessionHash); len(invalidDigests) > 0 {
				strippedPayload, strippedCount := s.stripSessionInvalidEncryptedContentLogged(
					currentBridgePayload.payloadRaw, invalidDigests, "ingress_ws_http_bridge_invalid_encrypted_lineage_strip", account.ID, turn,
				)
				if strippedCount > 0 {
					turnHistoryFiltered = true
					currentBridgePayload.payloadRaw = strippedPayload
					currentBridgePayload.payloadBytes = len(strippedPayload)
				}
				if bridgeReplayInputExists {
					var stripped int
					bridgeReplayInput, stripped = stripOpenAIInvalidEncryptedContentFromReplayItems(bridgeReplayInput, invalidDigests)
					bridgeHistoryComplete = bridgeHistoryComplete && stripped == 0
				}
				if bridgeAccountFailoverInputExists {
					var stripped int
					bridgeAccountFailoverInput, stripped = stripOpenAIInvalidEncryptedContentFromReplayItems(bridgeAccountFailoverInput, invalidDigests)
					bridgeHistoryComplete = bridgeHistoryComplete && stripped == 0
				}
			}
			bridgePayloadRaw := currentBridgePayload.payloadRaw
			bridgePayloadBytes := currentBridgePayload.payloadBytes
			toolProof := AnalyzeOpenAIContinuationReplayProof(bridgePayloadRaw)
			if turn > 1 && account.Platform == PlatformOpenAI && currentBridgePayload.previousResponseID == "" {
				if err := validateOpenAIContinuationInputProof(toolProof); err != nil && openAIWSHasCodexExecNotification(bridgePayloadRaw) {
					return NewOpenAIWSClientCloseError(coderws.StatusPolicyViolation, err.Error(), err)
				}
			}
			needsBridgeReplay := currentBridgePayload.previousResponseID != "" ||
				(toolProof.HasToolOutput && !openAIInputCoversToolOutputs(toolProof))
			if needsBridgeReplay && historyLost {
				return NewResponsesWSBridgeHistoryCloseError()
			}
			// Native API-key HTTP can retain an opaque parent only within the
			// observed response chain or on a sticky first turn with storage.
			// The credential and downstream owner were checked during parsing.
			if parent := currentBridgePayload.previousResponseID; parent != "" && account.IsOpenAIApiKey() {
				resolved := parent == bridgeLastResponseID && bridgeReplayInputExists && len(bridgeReplayInput) > 0
				if turn == 1 && !storeDisabled && stateStore != nil {
					bound, lookupErr := stateStore.GetResponseAccount(ctx, groupID, parent)
					resolved = lookupErr == nil && bound == account.ID
				}
				if !resolved {
					return NewOpenAIWSClientCloseError(coderws.StatusPolicyViolation,
						"previous_response_id cannot be resolved on this connection. Resend full input without previous_response_id",
						&OpenAIContinuationContextError{Param: "previous_response_id"})
				}
			}
			if !needsBridgeReplay {
				bridgeReplayInput, bridgeAccountFailoverInput = nil, nil
				bridgeReplayInputExists, bridgeAccountFailoverInputExists = false, false
				history.resize(0)
			}
			cacheTurn := ResponsesWSBridgeReplayInputFits(currentBridgePayload.payloadRaw, ResponsesWSBridgeHistoryLimit)
			if !cacheTurn {
				history.budget.LogLimit(openAIWSLegacyBridgeHistoryPath, "connection")
				if needsBridgeReplay {
					return NewResponsesWSBridgeHistoryCloseError()
				}
			}
			bridgeChainMatches := bridgeLastResponseID != "" && (openAIContinuationMatchesObservedResponse(currentBridgePayload.payloadRaw, bridgeLastResponseID) || (currentBridgePayload.previousResponseID == "" && needsBridgeReplay))
			turnHistoryComplete := !turnHistoryFiltered && (openAIContinuationStartsCompleteHistory(currentBridgePayload.payloadRaw) || (bridgeChainMatches && bridgeHistoryComplete))
			if !bridgeChainMatches || !turnHistoryComplete {
				bridgeObservedOutput.reset()
				bridgeObservedFailoverOutput.reset()
			}
			// 一次解析当前 input，正常 replay 与 account-failover 两份序列共享同一批正文。
			bridgeCurrentItems, bridgeCurrentItemsExist, extractErr := openAIWSExtractNormalizedInputSequence(
				currentBridgePayload.payloadRaw,
			)
			if extractErr != nil {
				return fmt.Errorf("build websocket http bridge replay input: %w", extractErr)
			}
			cacheTurn = cacheTurn && history.reserve(ResponsesWSBridgeReplayItemsBytes(bridgeCurrentItems))
			if cacheTurn {
				bridgeCurrentItems = CloneResponsesWSBridgeReplayItems(bridgeCurrentItems)
			}
			turnReplayInput, turnReplayInputExists := buildOpenAIWSReplayInputSequenceFromItems(
				bridgeReplayInput,
				bridgeReplayInputExists && (account.Platform != PlatformOpenAI || bridgeChainMatches),
				bridgeCurrentItems,
				bridgeCurrentItemsExist,
				needsBridgeReplay,
				&bridgeObservedOutput,
			)
			turnAccountFailoverInput, turnAccountFailoverInputExists := buildOpenAIWSReplayInputSequenceFromItems(
				bridgeAccountFailoverInput,
				bridgeAccountFailoverInputExists && (account.Platform != PlatformOpenAI || bridgeChainMatches),
				bridgeCurrentItems,
				bridgeCurrentItemsExist,
				needsBridgeReplay,
				&bridgeObservedFailoverOutput,
			)
			cacheTurn = cacheTurn && history.resize(ResponsesWSBridgeReplayUnionBytes(turnReplayInput, turnAccountFailoverInput))
			if !cacheTurn {
				if needsBridgeReplay {
					return NewResponsesWSBridgeHistoryCloseError()
				}
				history.resize(0)
			}
			bridgeReplayProven := account.Platform != PlatformOpenAI || openAIContinuationReplayInputProof(currentBridgePayload.payloadRaw, turnReplayInput, turnHistoryComplete, true)
			if needsBridgeReplay && !bridgeReplayProven && account.Platform == PlatformOpenAI && !account.IsOpenAIApiKey() {
				contextErr := &OpenAIContinuationContextError{Param: "previous_response_id"}
				return NewOpenAIWSClientCloseError(coderws.StatusPolicyViolation, contextErr.Error(), contextErr)
			}
			if needsBridgeReplay && turnReplayInputExists && bridgeReplayProven {
				updatedPayload, setInputErr := setOpenAIWSPayloadInputSequence(
					currentBridgePayload.payloadRaw,
					turnReplayInput,
					true,
				)
				if setInputErr != nil {
					return fmt.Errorf("set websocket http bridge replay input: %w", setInputErr)
				}
				// The exact anchor is covered by this connection's complete root
				// and responses; the HTTP body now contains that entire history.
				if account.Platform == PlatformOpenAI {
					updatedPayload = RemovePreviousResponseIDFromBody(updatedPayload)
				}
				bridgePayloadRaw = updatedPayload
				bridgePayloadBytes = len(updatedPayload)
				logOpenAIWSModeInfo(
					"ingress_ws_http_bridge_replay_input account_id=%d turn=%d input_items=%d previous_response_id_present=%v has_tool_output=%v",
					account.ID,
					turn,
					len(turnReplayInput),
					currentBridgePayload.previousResponseID != "",
					openAIWSRawPayloadHasToolCallOutput(currentBridgePayload.payloadRaw),
				)
			}
			grokCacheIdentity := ""
			if account.Platform == PlatformGrok {
				grokCacheIdentity, err = resolveGrokWSCacheIdentity(
					c,
					account,
					grokCacheSeedPayload,
					currentBridgePayload.payloadRaw,
					currentBridgePayload.originalModel,
				)
				if err != nil {
					return fmt.Errorf("resolve Grok websocket cache identity: %w", err)
				}
			}
			collector := &openAIWSToolCallReplayCollector{

				reserve:  history.reserve,
				disabled: !cacheTurn,
			}
			if edgeRecovery && turn == 1 {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				if !cacheTurn || !turnHistoryComplete || !bridgeReplayProven {
					edgeFailure.WSRecovery.BridgeDenied = "unproven_history"
					return edgeFailure
				}
				if s.nativeOpenAIWSBridgeBudgetExpired(hooks, bridgePayloadRaw) {
					edgeFailure.WSRecovery.BridgeDenied = "budget_exhausted"
					return edgeFailure
				}
				recordOpenAIWSEdgeAction("native_allowed")
				recordOpenAIWSRecoveryEvent("bridge_attempt")
			}
			result, bridgeErr := s.proxyOpenAIWSHTTPBridgeTurn(
				context.WithValue(ctx, openAIWSIngressStartKey{}, receivedAt),
				c,
				account,
				token,
				bridgePayloadRaw,
				bridgePayloadBytes,
				currentBridgePayload.originalModel,
				currentBridgePayload.imageBillingModel,
				currentBridgePayload.imageSizeTier,
				currentBridgePayload.imageInputSize,
				grokCacheIdentity,
				turn,
				collector,
				writeClientMessage,
			)
			if edgeRecovery && turn == 1 {
				if bridgeErr != nil || result == nil || !successfulOpenAIResponseAuthOwnerTerminal(result.UpstreamTerminalEvent) {
					recordOpenAIWSRecoveryEvent("bridge_failure")
				} else {
					recordOpenAIWSRecoveryEvent("bridge_success")
				}
			}
			if result != nil {
				// The HTTP payload can contain a policy rewrite or replayed configuration from an earlier turn.
				result.RequestedReasoningEffort = currentBridgePayload.requestedReasoningEffort
			}
			if bridgeErr != nil && isOpenAIWSSessionPreempted(ctx) {
				settleOpenAIWSPreemptedUsage(hooks, turn, result)
				return errOpenAIWSSessionPreempted
			}
			if hooks != nil && hooks.AfterTurn != nil {
				hooks.AfterTurn(turn, result, bridgeErr)
			}
			if bridgeErr != nil {
				var failoverErr *UpstreamFailoverError
				if turn > 1 && errors.As(bridgeErr, &failoverErr) && failoverErr != nil {
					retryPayload, retrySafe, retryPayloadErr := buildOpenAIWSCurrentTurnRetryPayload(
						currentBridgePayload.rawForHash,
						turnAccountFailoverInput,
						result == nil && turnAccountFailoverInputExists && turnHistoryComplete,
						currentBridgePayload.originalModel,
					)
					if retryPayloadErr != nil {
						return fmt.Errorf("build websocket current-turn failover payload: %w", retryPayloadErr)
					}
					if !retrySafe {
						retryPayload = nil
					}
					return newOpenAIWSCurrentTurnFailoverError(bridgeErr, retryPayload)
				}
				return bridgeErr
			}
			if result == nil {
				return errors.New("websocket http bridge turn result is nil")
			}
			if isCodexOAuthAccount(account) {
				beforeAnnotation := result.wsReplayInput
				result.wsReplayInput, err = codexBridgeOutputTurnReferences(result.wsReplayInput, currentBridgePayload.payloadRaw)
				if err != nil {
					return fmt.Errorf("annotate bridge replay turn: %w", err)
				}
				result.wsReplayInputComplete = result.wsReplayInputComplete && openAIContinuationReplayAnnotationPreservesContent(beforeAnnotation, result.wsReplayInput)
				result.wsAccountFailoverReplayInput, err = codexBridgeOutputTurnReferences(result.wsAccountFailoverReplayInput, currentBridgePayload.accountIdentitySourceRaw)
				if err != nil {
					return fmt.Errorf("annotate bridge failover turn: %w", err)
				}
			}
			// turnReplayInput/turnAccountFailoverInput 可能共享同一头数组（转移自
			// bridgeCurrentItems），保存历史必须经 combine 新建头，禁止就地 append。
			bridgeReplayInput = turnReplayInput
			bridgeReplayInputExists = turnReplayInputExists
			if result.wsReplayInputExists {
				bridgeReplayInput = combineOpenAIWSReplayItems(bridgeReplayInput, result.wsReplayInput)
				bridgeReplayInputExists = true
			}
			bridgeAccountFailoverInput = turnAccountFailoverInput
			bridgeAccountFailoverInputExists = turnAccountFailoverInputExists
			if len(result.wsAccountFailoverReplayInput) > 0 {
				bridgeAccountFailoverInput = combineOpenAIWSReplayItems(
					bridgeAccountFailoverInput,
					result.wsAccountFailoverReplayInput,
				)
				bridgeAccountFailoverInputExists = true
			}
			historyLost = !cacheTurn || collector.overflow || !history.resize(ResponsesWSBridgeReplayUnionBytes(bridgeReplayInput, bridgeAccountFailoverInput))
			if historyLost {
				bridgeReplayInput, bridgeAccountFailoverInput = nil, nil
				bridgeReplayInputExists, bridgeAccountFailoverInputExists = false, false
				history.resize(0)
			}
			history.budget.LogSize(openAIWSLegacyBridgeHistoryPath)
			if bridgeTurnState := strings.TrimSpace(result.ResponseHeaders.Get(openAIWSTurnStateHeader)); bridgeTurnState != "" {
				// Follow-up turns on this bridge retain their own upstream state;
				// publishing it by session hash would leak it to independent bridges.
				turnState = bridgeTurnState
			}
			if contextWindowBoundary.WindowID != "" {
				lastBridgeWindowID = contextWindowBoundary.WindowID
				acceptedWindowID = lastBridgeWindowID
			}
			responseID := strings.TrimSpace(result.RequestID)
			bridgeHistoryComplete = !historyLost && turnHistoryComplete && result.wsReplayInputComplete && successfulOpenAIResponseAuthOwnerTerminal(result.UpstreamTerminalEvent)
			if !bridgeChainMatches || !bridgeHistoryComplete {
				bridgeObservedOutput.reset()
				bridgeObservedFailoverOutput.reset()
			}
			if bridgeHistoryComplete {
				bridgeObservedOutput.observeCompleteOutput(result.wsReplayInput)
				bridgeObservedFailoverOutput.observeCompleteOutput(result.wsAccountFailoverReplayInput)
			}
			bridgeLastResponseID = ""
			if successfulOpenAIResponseAuthOwnerTerminal(result.UpstreamTerminalEvent) {
				bridgeLastResponseID = responseID
			}
			if bridgeLastResponseID != "" && responseID != result.wsHTTPResponseOwnerID && stateStore != nil {
				ttl := s.openAIWSResponseStickyTTL()
				s.bindOpenAIResponseAuthOwner(ctx, c, account, responseID)
				logOpenAIWSBindResponseAccountWarn(groupID, account.ID, responseID, stateStore.BindResponseAccount(ctx, groupID, responseID, account.ID, ttl))
			}
			nextClientMessage, readErr := readClientMessage()
			receivedAt = time.Now()
			if readErr != nil {
				if isOpenAIWSSessionPreempted(ctx) {
					return errOpenAIWSSessionPreempted
				}
				if isOpenAIWSClientDisconnectError(readErr) {
					closeStatus, closeReason := summarizeOpenAIWSReadCloseError(readErr)
					logOpenAIWSModeInfo(
						"ingress_ws_http_bridge_client_closed account_id=%d close_status=%s close_reason=%s",
						account.ID,
						closeStatus,
						truncateOpenAIWSLogValue(closeReason, openAIWSHeaderValueMaxLen),
					)
					return nil
				}
				return fmt.Errorf("read client websocket request: %w", readErr)
			}
			nextPayload, parseErr := parseClientPayload(turn+1, nextClientMessage)
			if parseErr != nil {
				return parseErr
			}
			currentBridgePayload = nextPayload
			c.Set(openAIResponsesRejectedFieldRetryBudgetContextKey, &openAIResponsesRejectedFieldRetryBudget{})
		}
	}

	if useHTTPBridge && passthroughBridge == nil {
		return runHTTPBridge(nil)
	}

	// The downstream reader is connection-owned and survives account failover.
	// Starting it before the first upstream response also makes an early client
	// close cancel acquisition/reads promptly without issuing another generation.
	clientLifecycle := ctx
	if c.Request != nil {
		clientLifecycle = c.Request.Context()
	}
	if hooks != nil && hooks.ClientLifecycleContext != nil {
		clientLifecycle = hooks.ClientLifecycleContext
	}
	interruptClient := openAIWSGetInterruptClientReader(c, clientConn, clientLifecycle)
	ingressControl := ctx
	attemptCtx, cancelAttempt := context.WithCancelCause(ctx)
	stopClientClosed := context.AfterFunc(interruptClient.closed, func() { cancelAttempt(context.Cause(interruptClient.closed)) })
	defer stopClientClosed()
	defer cancelAttempt(context.Canceled)
	if interruptClient.closed.Err() != nil {
		cancelAttempt(context.Cause(interruptClient.closed))
	}
	ctx = attemptCtx

	readClientMessage = func() ([]byte, error) { return interruptClient.next(ctx, s.openAIWSIngressInterTurnIdleTimeout()) }

	// The passthrough handshake was denied before its relay owned a reader.
	// Watch for a disconnected peer before attempting the alternate transport.
	if passthroughBridge != nil {
		return runHTTPBridge(passthroughBridge.failure)
	}

	if cookieWS {
		reservationPreference := ""
		if firstPayload.previousResponseID != "" {
			reservationPreference = preferredConnID
		}
		slot, release, reserveErr := s.reserveOpenAICookieWSSlotWithin(ctx, account, firstRoutingFields[0].String(), reservationPreference, s.openAIWSAcquireTimeout())
		if reserveErr != nil {
			// Busy slots are unavailable, not an internal failure: let the
			// handler move the session to another account.
			return openAICookieWSUnavailableFailover(reserveErr)
		}
		defer release()
		ctx = context.WithValue(ctx, openAICookieWSSlotContextKey{}, slot)
	}
	wsHeaders, _, buildHdrErr := s.buildOpenAIWSHeaders(
		ctx,
		c,
		account,
		token,
		wsDecision,
		isCodexCLI,
		turnState,
		strings.TrimSpace(c.GetHeader(openAIWSTurnMetadataHeader)),
		firstPayload.promptCacheKey,
		firstRoutingFields[0].String(),
		firstRoutingFields[1].String(),
	)
	if buildHdrErr != nil {
		return fmt.Errorf("build ws headers: %w", buildHdrErr)
	}
	if nativeTurnState && !cookieWS {
		wsHeaders.Del(openAIWSTurnStateHeader)
	}
	if cookieWS {
		setOpenAICookieWSExecutionScope(wsHeaders, c, sessionHash)
	}
	baseAcquireReq := openAIWSAcquireRequest{
		sessionGeneration: openAIWSSessionGeneration(ctx),
		Account:           account,
		WSURL:             wsURL,
		Headers:           wsHeaders,
		HeadersFactory: func(factoryCtx context.Context, headers http.Header) (http.Header, *Account, error) {
			return s.refreshOpenAIWSAuthHeaders(factoryCtx, account, headers)
		},
		ProxyURL:     resolveAccountProxyURL(account),
		ForceNewConn: false,
	}
	pool := s.getOpenAIWSConnPool()
	if pool == nil {
		return errors.New("openai ws conn pool is nil")
	}

	logOpenAIWSModeInfo(
		"ingress_ws_protocol_confirm account_id=%d account_type=%s transport=%s ws_host=%s ws_path=%s ws_mode=%s store_disabled=%v has_session_hash=%v has_previous_response_id=%v",
		account.ID,
		account.Type,
		normalizeOpenAIWSLogValue(string(wsDecision.Transport)),
		wsHost,
		wsPath,
		normalizeOpenAIWSLogValue(ingressMode),
		storeDisabled,
		sessionHash != "",
		firstPayload.previousResponseID != "",
	)

	if debugEnabled {
		logOpenAIWSModeDebug(
			"ingress_ws_start account_id=%d account_type=%s transport=%s ws_host=%s preferred_conn_id=%s has_session_hash=%v has_previous_response_id=%v store_disabled=%v",
			account.ID,
			account.Type,
			normalizeOpenAIWSLogValue(string(wsDecision.Transport)),
			wsHost,
			truncateOpenAIWSLogValue(preferredConnID, openAIWSIDValueMaxLen),
			sessionHash != "",
			firstPayload.previousResponseID != "",
			storeDisabled,
		)
	}
	if firstPayload.previousResponseID != "" {
		firstPreviousResponseIDKind := ClassifyOpenAIPreviousResponseIDKind(firstPayload.previousResponseID)
		logOpenAIWSModeInfo(
			"ingress_ws_continuation_probe account_id=%d turn=%d previous_response_id=%s previous_response_id_kind=%s preferred_conn_id=%s session_hash=%s header_session_id=%s header_conversation_id=%s has_turn_state=%v turn_state_len=%d has_prompt_cache_key=%v store_disabled=%v",
			account.ID,
			1,
			truncateOpenAIWSLogValue(firstPayload.previousResponseID, openAIWSIDValueMaxLen),
			normalizeOpenAIWSLogValue(firstPreviousResponseIDKind),
			truncateOpenAIWSLogValue(preferredConnID, openAIWSIDValueMaxLen),
			truncateOpenAIWSLogValue(sessionHash, 12),
			openAIWSHeaderValueForLog(baseAcquireReq.Headers, "session_id"),
			openAIWSHeaderValueForLog(baseAcquireReq.Headers, "conversation_id"),
			turnState != "",
			len(turnState),
			firstPayload.promptCacheKey != "",
			storeDisabled,
		)
	}

	acquireTimeout := s.openAIWSAcquireTimeout()
	if acquireTimeout <= 0 {
		acquireTimeout = 30 * time.Second
	}

	agentTaskRecoveryTried := false
	currentUpstreamModel := firstRoutingFields[0].String()
	initialAcquire := true
	initialEdgeTripped := false
	var acquireTurnLease func(int, string, bool, bool) (*openAIWSConnLease, error)
	acquireTurnLease = func(turn int, preferred string, forcePreferredConn bool, forceNewConn bool) (*openAIWSConnLease, error) {
		req := cloneOpenAIWSAcquireRequest(baseAcquireReq)
		req.reconnecting = !initialAcquire || turn > 1 || forceNewConn
		if !cookieWS {
			if c != nil {
				req.fillEligibility = newOpenAIWSFillEligibility(getAPIKeyFromContext(c), currentUpstreamModel)
			}
			req.oauthReuseScope = openAIWSOAuthReuseScope(c, account, wsURL, req.ProxyURL, currentUpstreamModel, ingressMode)
			req.reuseModelProtocol = hashOpenAIWSEdgeDialParts(currentUpstreamModel, ingressMode)
		}
		if initialAcquire && turn == 1 && !forceNewConn && !forcePreferredConn && !cookieWS && ingressMode == OpenAIWSIngressModeCtxPool && account.IsOpenAIOAuth() {
			req.BeforeFreshDial = s.nativeOpenAIWSEdgeDialHook(c, currentUpstreamModel, ingressMode, req.Headers)
		}
		initialAcquire = false
		if cookieWS {
			// A session may outlive a Cookie generation. Refresh only before
			// acquisition; an in-flight turn always keeps its existing lease.
			if err := s.applySelectedOpenAICookieWSHeaders(ctx, account, openAIWSPayloadStringFromRaw(firstPayload.payloadRaw, "model"), req.Headers); err != nil {
				return nil, openAICookieWSUnavailableFailover(err)
			}
			baseAcquireReq.Headers = cloneHeader(req.Headers)
		}
		req.PreferredConnID = strings.TrimSpace(preferred)
		req.ForcePreferredConn = forcePreferredConn
		// dedicated 模式下每次获取均新建连接，避免跨会话复用残留上下文；
		// 上游读写失败后的重试同样新建，避免再拿到同批陈旧的空闲连接。
		req.ForceNewConn = dedicatedMode || forceNewConn
		acquireCtx, acquireCancel := context.WithTimeout(ctx, acquireTimeout)
		if req.BeforeFreshDial != nil {
			acquireCtx = withOpenAIWSEdgeWait(acquireCtx, s, hooks, firstPayload.payloadRaw)
		}
		if !cookieWS {
			req.captureUnauthorizedAttempt = &openAIWSUnauthorizedAttemptCapture{resolve: s.openAIInferenceAuthAttemptAccount}
		}
		var lease *openAIWSConnLease
		var acquireErr error
		if turn == 1 && !cookieWS && ingressMode == OpenAIWSIngressModeCtxPool {
			lease = s.takeSourcePoolPreconnection(acquireCtx, c, req, currentUpstreamModel, firstClientMessage)
		}
		if lease == nil {
			lease, acquireErr = s.acquireOpenAIWSWithAuthRecovery(acquireCtx, pool, &req)
		}
		baseAcquireReq.Headers = req.Headers
		if acquireErr != nil && req.BeforeFreshDial != nil && acquireCtx.Err() != nil {
			acquireErr = acquireCtx.Err()
		}
		acquireCancel()
		if errors.Is(acquireErr, errOpenAIWSEdgeBackoff) {
			return nil, acquireErr
		}
		var localFailure *UpstreamFailoverError
		if errors.As(acquireErr, &localFailure) && localFailure.Reason == OpenAIWSEdgeForbiddenReason {
			recordOpenAIWSLocalRecovery(c, account, localFailure.WSRecovery)
			return nil, localFailure
		}
		var dialErr *openAIWSDialError
		if acquireErr != nil && s.isAgentIdentityAccount(ctx, account) && errors.As(acquireErr, &dialErr) && isAgentIdentityTaskInvalidWSDialError(dialErr) && !agentTaskRecoveryTried {
			agentTaskRecoveryTried = true
			if recoveryErr := s.recoverAgentIdentityTask(ctx, account, account.GetCredential("task_id")); recoveryErr != nil {
				return nil, fmt.Errorf("agent identity task recovery failed: %w", recoveryErr)
			}
			return acquireTurnLease(turn, preferred, forcePreferredConn, forceNewConn)
		}
		if acquireErr != nil {
			var modelDialErr *openAIWSDialError
			if errors.As(acquireErr, &modelDialErr) && modelDialErr != nil && isOpenAIRequestScopedModelError(modelDialErr.StatusCode, modelDialErr.ResponseBody) {
				s.cooldownOpenAIWSModelUnavailable(ctx, account, modelDialErr.modelAttempt, currentUpstreamModel)
				recordOpenAIWSDialRejected(c, account, acquireErr)
				return nil, newOpenAIUpstreamFailoverError(modelDialErr.StatusCode, modelDialErr.ResponseHeaders, modelDialErr.ResponseBody, acquireErr.Error(), false)
			}
			if cookieWS {
				acquireErr = openAICookieWSUnavailableFailover(acquireErr)
			}
			if isOpenAIWSSessionPreempted(ctx) {
				return nil, errOpenAIWSSessionPreempted
			}
			canonicalModel := canonicalOpenAIAccountSchedulingModel(account, ingressSessionOriginalModel)
			s.handleOpenAIWSDialTransientFailure(ctx, account, canonicalModel, acquireErr)
			acquireReason := classifyOpenAIWSAcquireError(acquireErr)
			if !cookieWS {
				// Capability failures need no retry budget; ordinary transport
				// failures are marked only after the turn retries are exhausted.
				if action := openAIWSSessionFallbackActionFor(acquireReason); action.capability {
					s.markOpenAIWSSessionDisabled(wsSessionScope, action.reason)
				}
			}
			dialStatus, dialClass, dialCloseStatus, dialCloseReason, dialRespServer, dialRespVia, dialRespCFRay, dialRespReqID := summarizeOpenAIWSDialError(acquireErr)
			logOpenAIWSModeInfo(
				"ingress_ws_upstream_acquire_fail account_id=%d turn=%d reason=%s dial_status=%d dial_class=%s dial_close_status=%s dial_close_reason=%s dial_resp_server=%s dial_resp_via=%s dial_resp_cf_ray=%s dial_resp_x_request_id=%s cause=%s preferred_conn_id=%s force_preferred_conn=%v ws_host=%s ws_path=%s proxy_enabled=%v",
				account.ID,
				turn,
				normalizeOpenAIWSLogValue(acquireReason),
				dialStatus,
				dialClass,
				dialCloseStatus,
				truncateOpenAIWSLogValue(dialCloseReason, openAIWSHeaderValueMaxLen),
				dialRespServer,
				dialRespVia,
				dialRespCFRay,
				dialRespReqID,
				truncateOpenAIWSLogValue(acquireErr.Error(), openAIWSLogValueMaxLen),
				truncateOpenAIWSLogValue(preferred, openAIWSIDValueMaxLen),
				forcePreferredConn,
				wsHost,
				wsPath,
				baseAcquireReq.ProxyURL != "",
			)
			recordOpenAIWSDialRejected(c, account, acquireErr)
			if errors.As(acquireErr, &dialErr) && dialErr != nil {
				switch dialErr.StatusCode {
				case http.StatusUnauthorized:
					if capture := req.captureUnauthorizedAttempt; capture != nil && capture.rejected != nil {
						s.recordOpenAIInferenceUnauthorized(ctx, capture.rejected, dialErr.ResponseBody)
					}
				case http.StatusTooManyRequests:
					s.handleOpenAIAccountUpstreamError(ctx, account, http.StatusTooManyRequests, dialErr.ResponseHeaders, dialErr.ResponseBody, canonicalModel)
					return nil, s.newOpenAIAccountFailoverError(account, dialErr.StatusCode, dialErr.ResponseHeaders, dialErr.ResponseBody, acquireErr.Error(), false, false)
				}
			}
			// Handshake 403 before the first turn reaches upstream: nothing has
			// been relayed, so the handler can replay the first frame on another
			// account. Later turns keep the close path because the handler only
			// holds the first client frame for replay.
			if forbiddenErr, forbidden := openAIWSDialForbidden(acquireErr); forbidden && turn == 1 && !cookieWS {
				initialEdgeTripped = forbiddenErr.edgeBackoffActivated
				return nil, s.newOpenAIWSDialForbiddenFailoverError(ctx, account, canonicalModel, forbiddenErr)
			}
			if errors.Is(acquireErr, errOpenAIWSPreferredConnUnavailable) {
				return nil, NewOpenAIWSClientCloseError(
					coderws.StatusPolicyViolation,
					"upstream continuation connection is unavailable; please restart the conversation",
					acquireErr,
				)
			}
			if errors.Is(acquireErr, context.DeadlineExceeded) || errors.Is(acquireErr, errOpenAIWSConnQueueFull) {
				return nil, NewOpenAIWSClientCloseError(
					coderws.StatusTryAgainLater,
					"upstream websocket is busy, please retry later",
					acquireErr,
				)
			}
			return nil, acquireErr
		}
		connID := strings.TrimSpace(lease.ConnID())
		if handshakeTurnState := strings.TrimSpace(lease.HandshakeHeader(openAIWSTurnStateHeader)); !cookieWS && !isCodexOAuthAccount(account) && handshakeTurnState != "" {
			turnState = handshakeTurnState
			if stateStore != nil && sessionHash != "" {
				stateStore.BindSessionTurnStateForAccount(groupID, sessionHash, account, handshakeTurnState, s.openAIWSSessionStickyTTL())
			}
			updatedHeaders := cloneHeader(baseAcquireReq.Headers)
			if updatedHeaders == nil {
				updatedHeaders = make(http.Header)
			}
			if nativeTurnState {
				updatedHeaders.Del(openAIWSTurnStateHeader)
			} else {
				updatedHeaders.Set(openAIWSTurnStateHeader, handshakeTurnState)
			}
			baseAcquireReq.Headers = updatedHeaders
		}
		logOpenAIWSModeInfo(
			"ingress_ws_upstream_connected account_id=%d turn=%d conn_id=%s conn_reused=%v conn_idle_ms=%d conn_age_ms=%d upstream_pings=%d conn_pick_ms=%d queue_wait_ms=%d preferred_conn_id=%s",
			account.ID,
			turn,
			truncateOpenAIWSLogValue(connID, openAIWSIDValueMaxLen),
			lease.Reused(),
			lease.IdleBefore().Milliseconds(),
			lease.AgeBefore().Milliseconds(),
			lease.UpstreamPingCount(),
			lease.ConnPickDuration().Milliseconds(),
			lease.QueueWaitDuration().Milliseconds(),
			truncateOpenAIWSLogValue(preferred, openAIWSIDValueMaxLen),
		)
		return lease, nil
	}

	var turnInterrupt *openAIWSInterruptState
	var turnInterruptFailure error
	var rejectedFieldRetryState *openAIResponsesRejectedFieldRetryState
	sendAndRelay := func(turn int, lease *openAIWSConnLease, payload []byte, payloadBytes int, originalModel string, imageBillingModel string, imageSizeTier string, imageInputSize string, requestedReasoningEffort *string, allowPrevResponseRecovery bool) (*OpenAIForwardResult, error) {
		setOpenAIImageOutputRequest(c, payload)
		responseModelObserver := &upstreamResponseModelObserver{}
		responseModelObserver.adoptOpenAICodexTicketWatch(c)
		turnInterrupt = &openAIWSInterruptState{}
		turnInterruptFailure = nil
		interruptReader := &openAIWSInterruptReader{lease: lease}
		defer interruptReader.close()
		var interruptStarted time.Time
		var terminalResult *OpenAIForwardResult
		modelRejectionHandled := false
		sendInterrupt := func(raw []byte) error {
			interruptStarted = time.Now()
			interruptReader.deadline = time.Time{}
			return lease.WriteJSONWithContextTimeout(context.WithoutCancel(ctx), json.RawMessage(raw), s.openAIWSWriteTimeout())
		}

		if lease == nil {
			return nil, errors.New("upstream websocket lease is nil")
		}
		if cookieWS {
			var metadataErr error
			payload, metadataErr = applyOpenAICookieWSMetadataRaw(baseAcquireReq.Headers, payload)
			if metadataErr != nil {
				return nil, metadataErr
			}
			payloadBytes = len(payload)
		} else if nativeTurnState {
			var stateErr error
			payload, stateErr = s.applyOpenAIWSNativeTurnStateForAccount(c, account, payload, turnState)
			if stateErr != nil {
				return nil, stateErr
			}
			payloadBytes = len(payload)
		}
		turnStart := time.Now()
		cookieProbeObserver := openAICookieWSProbeObserver{enabled: cookieWS && openAICookieWSIsProbePayloadRaw(payload)}
		wroteDownstream := false
		upstreamPayload := payload
		if account.UsesOpenAICodexProtocol() {
			// 与 HTTP 路径 applyCodexOAuthTransform 对齐：codex 后端只收列表形式的 input，
			// 字符串会被以 "Input must be a list" 拒绝。只改发往原生上游 WS 的副本，
			// 会话内保存的客户端载荷（跨轮前缀比对、http_bridge 路径）保持原样。
			listPayload, converted, inputErr := normalizeOpenAIWSCodexStringInput(payload)
			if inputErr != nil {
				return nil, wrapOpenAIWSIngressTurnError("normalize_input", inputErr, false)
			}
			if converted {
				upstreamPayload = listPayload
			}
		}
		businessWrite := !openAIWSNonGeneratingPrewarm(upstreamPayload)
		if businessWrite {
			if blocked := beginOpenAIRecoverySend(ctx); blocked != nil {
				return nil, blocked
			}
		}
		if err := lease.writeRequest(ctx, json.RawMessage(upstreamPayload), s.openAIWSWriteTimeout(), businessWrite, "ctx_pool"); err != nil {
			if businessWrite {
				err = lease.businessTransportError(err)
			}
			return nil, wrapOpenAIWSIngressTurnError(
				"write_upstream",
				fmt.Errorf("write upstream websocket request: %w", err),
				false,
			)
		}
		if debugEnabled {
			logOpenAIWSModeDebug(
				"ingress_ws_turn_request_sent account_id=%d turn=%d conn_id=%s payload_bytes=%d",
				account.ID,
				turn,
				truncateOpenAIWSLogValue(lease.ConnID(), openAIWSIDValueMaxLen),
				payloadBytes,
			)
		}

		responseID := ""
		usage := OpenAIUsage{}
		var replayGuard openAIResponseReplayGuard
		imageCounter := newOpenAIImageOutputCounter()
		var firstTokenMs *int
		var observedFirstOutput bool
		turnBilling := newOpenAIOverloadBilling(account)
		// Hold the snapshot, not the client frame: a response.failed after a
		// bare capacity error can contain the only counters for this turn.
		bareOverloadWritten := false
		defer func() {
			if bareOverloadWritten && turnBilling.overloaded {
				turnBilling.recordWS(c, account, lease.HandshakeHeader("x-request-id"), responseID, &usage)
				markOpenAIBareOverload(c)
			}
		}()
		reqStream := openAIWSPayloadBoolFromRaw(payload, "stream", true)
		turnPreviousResponseID := openAIWSPayloadStringFromRaw(payload, "previous_response_id")
		turnPreviousResponseIDKind := ClassifyOpenAIPreviousResponseIDKind(turnPreviousResponseID)
		turnPromptCacheKey := openAIWSPayloadStringFromRaw(payload, "prompt_cache_key")
		turnStoreDisabled := s.isOpenAIWSStoreDisabledInRequestRaw(payload, account)
		eventCount := 0
		tokenEventCount := 0
		terminalEventCount := 0
		replayCollector := &openAIWSToolCallReplayCollector{}
		firstEventType := ""
		lastEventType := ""
		needModelReplace := false
		clientDisconnected := false
		settledTerminal := func() *OpenAIForwardResult {
			if terminalResult != nil {
				terminalResult.ClientDisconnect = clientDisconnected
				terminalResult.ClientInterrupted = turnInterrupt.requested && turnInterrupt.reusable() && turnInterruptFailure == nil
				terminalResult.Duration = time.Since(turnStart)
			}
			return terminalResult
		}
		mappedModel := ""
		var mappedModelBytes []byte
		if originalModel != "" {
			mappedModel = strings.TrimSpace(gjson.GetBytes(payload, "model").String())
			if mappedModel == "" {
				mappedModel = normalizeOpenAIModelForUpstream(account, resolveOpenAIForwardModel(account, originalModel, ""))
			}
			needModelReplace = mappedModel != "" && mappedModel != originalModel
			if needModelReplace {
				mappedModelBytes = []byte(mappedModel)
			}
		}
		var missingContext openAINativeWSMissingContext
		canReplayTurn := func() bool {
			return !missingContext.seen && !wroteDownstream && !clientDisconnected && !turnInterrupt.requested &&
				ctx.Err() == nil && replayGuard.CanReplay(c)
		}
		partialResultWithUsage := func() *OpenAIForwardResult {
			// Preserve only metered work on an unsuccessful turn. This result
			// goes to AfterTurn with an error, never through successful response
			// affinity/cache publication, and does not invent token estimates.
			imageCount := imageCounter.Count()
			if GetOpsCyberPolicy(c) != nil || (!openAIUsageHasTokens(&usage) && imageCount == 0) {
				return nil
			}
			result := &OpenAIForwardResult{
				RequestID:                     responseID,
				ResponseID:                    responseID,
				Usage:                         usage,
				ProviderOverloaded:            turnBilling.overloaded,
				Model:                         originalModel,
				UpstreamModel:                 mappedModel,
				UpstreamResponseModel:         responseModelObserver.Model(),
				UpstreamResponseModelConflict: responseModelObserver.Conflict(),
				UpstreamResponseServiceTier:   responseModelObserver.ServiceTier(),
				ServiceTier:                   resolvedOpenAIUpstreamServiceTierFromObserver(responseModelObserver, extractOpenAIServiceTierFromBody(payload)),
				ReasoningEffort:               ApplyThinkingEnabledFallback(extractOpenAIReasoningEffortFromBody(payload, mappedModel, originalModel), payload, mappedModel),
				RequestedReasoningEffort:      requestedReasoningEffort,
				Stream:                        reqStream,
				OpenAIWSMode:                  true,
				ClientDisconnect:              clientDisconnected,
				ResponseHeaders:               lease.HandshakeHeaders(),
				Duration:                      time.Since(turnStart),
				FirstTokenMs:                  firstTokenMs,
			}
			if imageCount > 0 {
				result.ImageCount = imageCount
				result.ImageSize = imageSizeTier
				result.ImageInputSize = imageInputSize
				result.ImageOutputSizes = imageCounter.Sizes()
				result.BillingModel = imageBillingModel
			}
			return result
		}
		finishMissingContext := func() (*OpenAIForwardResult, error) {
			lease.MarkBroken()
			clientDisconnected = clientDisconnected || interruptClient.closed.Err() != nil
			result := partialResultWithUsage()
			if canceled := openAINativeWSCanceled(ingressControl); canceled != nil {
				return result, wrapOpenAIWSIngressTurnError("canceled", canceled, true)
			}
			recordOpenAIMissingReasoning(c, account, false, lease.HandshakeHeader("x-request-id"), "ws_error", 0, missingContext.diagnosis)
			if result != nil {
				result.UpstreamTerminalEvent = "response.failed"
			}
			closeErr := missingContext.finish(c, responseID, originalModel, wroteDownstream, clientDisconnected, writeClientMessage)
			return result, wrapOpenAIWSIngressTurnError("missing_reasoning_context", closeErr, true)
		}
		for {
			if missingContext.raw == nil && clientDisconnected && !turnInterrupt.requested && turnInterrupt.responseID != "" {
				if raw := turnInterrupt.automaticRequest(); len(raw) > 0 {
					if err := sendInterrupt(raw); err != nil {
						lease.MarkBroken()
						return partialResultWithUsage(), wrapOpenAIWSIngressTurnError("interrupt_write", err, true)
					}
				}
			}
			readCtx := ctx
			if clientDisconnected {
				readCtx = context.WithoutCancel(ctx)
			}
			timeout := s.openAIWSReadTimeout()
			if missingContext.raw != nil {
				// A peer close also cancels the per-attempt context. Keep the
				// bounded drain alive, but always honor control/lease cancellation.
				readCtx = ingressControl
				timeout = min(timeout, time.Until(missingContext.deadline))
				if timeout <= 0 {
					return finishMissingContext()
				}
			}
			if !interruptStarted.IsZero() {
				timeout = min(timeout, time.Until(interruptStarted.Add(s.openAIWSReadTimeout())))
			}
			if timeout <= 0 {
				turnInterruptFailure = NewOpenAIWSClientCloseError(coderws.StatusProtocolError, "websocket interruption did not complete", context.DeadlineExceeded)
				lease.MarkBroken()
				if terminalResult != nil {
					return settledTerminal(), nil
				}
				return partialResultWithUsage(), turnInterruptFailure
			}
			controls := interruptClient.controls()
			if clientDisconnected {
				controls = nil
			}
			upstreamMessage, control, readErr := interruptReader.read(readCtx, timeout, controls)
			if control != nil {
				if control.err != nil {
					clientDisconnected = true
					if missingContext.raw != nil {
						// A new interrupt write could consume the entire settlement
						// window. Drain the existing read for its remaining budget.
						continue
					}
					if turnInterrupt.responseID == "" {
						interruptStarted = time.Now()
						continue
					}
					if raw := turnInterrupt.automaticRequest(); len(raw) > 0 {
						if err := sendInterrupt(raw); err != nil {
							lease.MarkBroken()
							return partialResultWithUsage(), wrapOpenAIWSIngressTurnError("interrupt_write", err, true)
						}
					}
					continue
				}
				if gjson.GetBytes(control.payload, "type").String() != "response.interrupt" {
					interruptClient.queued = control
					continue
				}
				if err := turnInterrupt.request(control.payload); err != nil {
					lease.MarkBroken()
					rejected := NewOpenAIWSClientCloseError(coderws.StatusPolicyViolation, "interrupt must target the current response with discard_partial_items", err)
					return partialResultWithUsage(), wrapOpenAIWSIngressTurnError("invalid_interrupt", rejected, wroteDownstream)
				}
				if err := sendInterrupt(control.payload); err != nil {
					lease.MarkBroken()
					return partialResultWithUsage(), wrapOpenAIWSIngressTurnError("interrupt_write", err, true)
				}
				continue
			}
			if readErr != nil {
				if missingContext.raw != nil {
					return finishMissingContext()
				}
				if !clientDisconnected && interruptClient.closed.Err() != nil {
					clientDisconnected = true
					if turnInterrupt.responseID == "" {
						interruptStarted = time.Now()
						continue
					}
					if raw := turnInterrupt.automaticRequest(); len(raw) > 0 {
						if err := sendInterrupt(raw); err != nil {
							lease.MarkBroken()
							return partialResultWithUsage(), wrapOpenAIWSIngressTurnError("interrupt_write", err, true)
						}
					}
					continue
				}
				lease.MarkBroken()
				if turnInterrupt.requested && terminalResult != nil {
					turnInterruptFailure = NewOpenAIWSClientCloseError(coderws.StatusProtocolError, "websocket interruption acknowledgement missing", readErr)
					return settledTerminal(), nil
				}
				if !bareOverloadWritten {
					turnBilling.classifyReadFailure(c, readErr, clientDisconnected || ctx.Err() != nil)
					auditOpenAIReadFailure(c, account, OpenAIAttemptEvents(c), "", turnBilling.wsDiagnostic(responseID, &usage))
				}
				if businessWrite {
					readErr = lease.businessTransportError(readErr)
				}
				return partialResultWithUsage(), wrapOpenAIWSIngressTurnError("read_upstream", fmt.Errorf("read upstream websocket event: %w", readErr), !canReplayTurn())
			}
			if normalized, changed := normalizeCompletedImageGenerationStatus(upstreamMessage); changed {
				upstreamMessage = normalized
			}

			eventType, eventResponseID, eventResponse := parseOpenAIWSEventEnvelope(upstreamMessage)
			ack, interruptErr := turnInterrupt.observe(upstreamMessage, eventType, eventResponseID)
			if interruptErr != nil {
				turnInterruptFailure = NewOpenAIWSClientCloseError(coderws.StatusProtocolError, "invalid websocket interruption acknowledgement", interruptErr)
				if terminalResult != nil {
					lease.MarkBroken()
					return settledTerminal(), nil
				}
				if !ack {
					lease.MarkBroken()
					return partialResultWithUsage(), turnInterruptFailure
				}
			}
			if ack {
				if turnInterrupt.ackValid && !clientDisconnected {
					if err := writeClientMessage(upstreamMessage); err != nil {
						clientDisconnected = true
					}
				}
				if terminalResult != nil && turnInterrupt.ready() {
					if !turnInterrupt.reusable() {
						lease.MarkBroken()
					}
					return settledTerminal(), nil
				}
				continue
			}
			if terminalResult != nil {
				lease.MarkBroken()
				turnInterruptFailure = NewOpenAIWSClientCloseError(coderws.StatusProtocolError, "response output after interruption terminal", nil)
				return settledTerminal(), nil
			}
			responseModelObserver.ObserveOpenAI(upstreamMessage, eventType)
			cookieProbeObserver.observe(lease, upstreamMessage, eventType)
			if cookieWS && !cookieProbeObserver.enabled && isOpenAIWSTerminalEvent(eventType) &&
				s.openAICookieWSTurnModelMismatch(account, mappedModel, upstreamMessage, eventType) {
				// Served by another model: retire the socket after this turn;
				// the next turn reconnects to a freshly verified one.
				lease.MarkBroken()
			}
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
			if openAIWSMessageShouldParseUsage(eventType, upstreamMessage) {
				parseOpenAIWSResponseUsageFromCompletedEvent(upstreamMessage, &usage)
			}
			turnBilling.observe(upstreamMessage, eventType)
			if eventType == "response.failed" {
				turnBilling.recordWS(c, account, lease.HandshakeHeader("x-request-id"), responseID, &usage)
				if bareOverloadWritten && turnBilling.overloaded {
					markOpenAIBareOverload(c)
				}
				bareOverloadWritten = false
			}
			replayGuard.Observe(upstreamMessage, eventType)
			if turnBilling.effectiveOutput {
				replayGuard.progressed = true
			}
			if account.Platform == PlatformOpenAI && missingContext.observe(eventType, upstreamMessage) {
				imageCounter.AddSSEData(upstreamMessage)
				if eventType == "error" {
					continue
				}
				return finishMissingContext()
			}
			if eventType == "error" || eventType == "response.failed" {
				if !modelRejectionHandled && openAIWSModelUnavailableFrame(eventType, upstreamMessage) {
					s.cooldownOpenAIWSModelUnavailable(ctx, account, lease.conn.modelAttempt, mappedModel)
					modelRejectionHandled = true
				}
				markOpenAICyberPolicyEvent(c, upstreamMessage, http.StatusOK, &usage)
			}
			if eventType == "response.failed" && GetOpsCyberPolicy(c) == nil {
				if _, hard := openAIQuotaSignal(account, http.StatusTooManyRequests, upstreamMessage); hard {
					s.handleOpenAIAccountUpstreamError(ctx, account, http.StatusTooManyRequests, nil, upstreamMessage, mappedModel)
					if canReplayTurn() {
						lease.MarkBroken()
						return nil, s.newOpenAIWSRateLimitFailoverError(account, nil, upstreamMessage, extractOpenAISSEErrorMessage(upstreamMessage))
					}
				}
			}
			if eventType == "response.failed" && canReplayTurn() && rejectedFieldRetryState != nil {
				statusCode := openAIStreamFailureStatus(upstreamMessage, extractOpenAISSEErrorMessage(upstreamMessage))
				retryBody, retryReason, changed, retryErr := normalizeOpenAIResponsesRejectedFieldRetryBody(statusCode, payload, upstreamMessage)
				if retryErr != nil {
					return nil, retryErr
				}
				if changed && canReplayTurn() && rejectedFieldRetryState.Allow(retryBody) {
					return nil, &openAIWSRejectedFieldRetryError{body: retryBody, reason: retryReason}
				}
			}
			terminateOnRelayedError := false
			var rejectedParentErr error
			if eventType == "error" {
				s.handleOpenAIWSErrorEventTransientFailure(ctx, account, mappedModel, lease.HandshakeHeaders(), upstreamMessage)
				errCodeRaw, errTypeRaw, errMsgRaw := parseOpenAIWSErrorEventFields(upstreamMessage)
				s.persistOpenAIWSRateLimitSignal(ctx, account, lease.HandshakeHeaders(), upstreamMessage, errCodeRaw, errTypeRaw, errMsgRaw, mappedModel)
				fallbackReason, _ := classifyOpenAIWSErrorEventFromRaw(errCodeRaw, errTypeRaw, errMsgRaw)
				if fallbackReason == openAIWSFallbackReasonInvalidEncryptedContent {
					// 记录被上游拒绝的密文摘要；错误照旧透传，下一轮进场时按摘要预剥离。
					if digests := collectOpenAIEncryptedContentDigestsRaw(payload); len(digests) > 0 {
						s.markOpenAIWSInvalidEncryptedContentLineage(groupID, sessionHash, digests)
						logOpenAIWSModeInfo(
							"ingress_ws_invalid_encrypted_lineage_mark account_id=%d turn=%d digests=%d",
							account.ID,
							turn,
							len(digests),
						)
					}
				}
				errCode, errType, errMessage := summarizeOpenAIWSErrorEventFieldsFromRaw(errCodeRaw, errTypeRaw, errMsgRaw)
				recoverablePrevNotFound := fallbackReason == openAIWSIngressStagePreviousResponseNotFound &&
					allowPrevResponseRecovery &&
					turnPreviousResponseID != "" &&
					s.openAIWSIngressPreviousResponseRecoveryEnabled() &&
					canReplayTurn()
				if recoverablePrevNotFound {
					// 可恢复场景使用非 error 关键字日志，避免被 LegacyPrintf 误判为 ERROR 级别。
					logOpenAIWSModeInfo(
						"ingress_ws_prev_response_recoverable account_id=%d turn=%d conn_id=%s idx=%d reason=%s code=%s type=%s message=%s previous_response_id=%s previous_response_id_kind=%s response_id=%s store_disabled=%v has_prompt_cache_key=%v",
						account.ID,
						turn,
						truncateOpenAIWSLogValue(lease.ConnID(), openAIWSIDValueMaxLen),
						eventCount,
						truncateOpenAIWSLogValue(fallbackReason, openAIWSLogValueMaxLen),
						errCode,
						errType,
						errMessage,
						truncateOpenAIWSLogValue(turnPreviousResponseID, openAIWSIDValueMaxLen),
						normalizeOpenAIWSLogValue(turnPreviousResponseIDKind),
						truncateOpenAIWSLogValue(responseID, openAIWSIDValueMaxLen),
						turnStoreDisabled,
						turnPromptCacheKey != "",
					)
				} else {
					logOpenAIWSModeInfo(
						"ingress_ws_error_event account_id=%d turn=%d conn_id=%s idx=%d fallback_reason=%s err_code=%s err_type=%s err_message=%s previous_response_id=%s previous_response_id_kind=%s response_id=%s store_disabled=%v has_prompt_cache_key=%v",
						account.ID,
						turn,
						truncateOpenAIWSLogValue(lease.ConnID(), openAIWSIDValueMaxLen),
						eventCount,
						truncateOpenAIWSLogValue(fallbackReason, openAIWSLogValueMaxLen),
						errCode,
						errType,
						errMessage,
						truncateOpenAIWSLogValue(turnPreviousResponseID, openAIWSIDValueMaxLen),
						normalizeOpenAIWSLogValue(turnPreviousResponseIDKind),
						truncateOpenAIWSLogValue(responseID, openAIWSIDValueMaxLen),
						turnStoreDisabled,
						turnPromptCacheKey != "",
					)
				}
				// previous_response_not_found 在 ingress 模式支持单次恢复重试：
				// 不把该 error 直接下发客户端，而是由上层去掉 previous_response_id 后重放当前 turn。
				if recoverablePrevNotFound {
					lease.MarkBroken()
					errMsg := strings.TrimSpace(errMsgRaw)
					if errMsg == "" {
						errMsg = "previous response not found"
					}
					return nil, wrapOpenAIWSIngressTurnError(
						openAIWSIngressStagePreviousResponseNotFound,
						errors.New(errMsg),
						false,
					)
				}
				if canReplayTurn() && isOpenAIWSRateLimitError(errCodeRaw, errTypeRaw, errMsgRaw) {
					lease.MarkBroken()
					return nil, s.newOpenAIWSRateLimitFailoverError(account, lease.HandshakeHeaders(), upstreamMessage, errMsgRaw)
				}
				// Upstreams often return a bare previous_response_not_found error event
				// and keep the socket open without a subsequent response.failed. End the
				// turn right after relaying the error so slots release and the client can
				// immediately retry with full input on the same socket.
				if fallbackReason == openAIWSIngressStagePreviousResponseNotFound {
					terminateOnRelayedError = true
					// Check before relaying. An unused parent can still be replaced
					// by explicit full history on this socket. Already started or
					// canceled work must settle as a failure without a replay root.
					if !turnInterrupt.requested && !canReplayTurn() {
						rejectedParentErr = &OpenAIContinuationContextError{Param: "previous_response_id"}
						if c.Request != nil && c.Request.Context().Err() != nil {
							rejectedParentErr = c.Request.Context().Err()
						} else if canceled := openAINativeWSCanceled(ctx); canceled != nil {
							rejectedParentErr = canceled
						}
					}
				}
			}
			if !observedFirstOutput {
				observedFirstOutput = observeOpenAIWSFirstOutput(eventType, upstreamMessage, time.Since(receivedAt))
			}
			isTokenEvent := isOpenAIWSTokenEvent(eventType)
			if isTokenEvent {
				tokenEventCount++
			}
			isTerminalEvent := isOpenAIWSTerminalEvent(eventType)
			if isTerminalEvent {
				terminalEventCount++
			}
			if firstTokenMs == nil && isTokenEvent {
				ms := int(time.Since(turnStart).Milliseconds())
				firstTokenMs = &ms
			}
			imageCounter.AddSSEData(upstreamMessage)

			if eventType == "response.failed" {
				markOpenAICyberPolicyEvent(c, upstreamMessage, http.StatusOK, &usage)
			}
			boundHTTPResponseID := ""
			if !clientDisconnected {
				if needModelReplace && len(mappedModelBytes) > 0 && openAIWSEventMayContainModel(eventType) && bytes.Contains(upstreamMessage, mappedModelBytes) {
					upstreamMessage = replaceOpenAIWSMessageModel(upstreamMessage, mappedModel, originalModel)
				}
				if openAIWSEventMayContainToolCalls(eventType) && openAIWSMessageLikelyContainsToolCalls(upstreamMessage) {
					if corrected, changed := s.toolCorrector.CorrectToolCallsInSSEBytes(upstreamMessage); changed {
						upstreamMessage = corrected
					}
				}
				replayCollector.AddEvent(eventType, upstreamMessage)
				// 客户端写出副本改写容量降载码：Codex 对 error/response.failed 中的
				// server_is_overloaded / slow_down 判致命并终止会话，改写后走客户端
				// 内置退避重试。HTTP/SSE（openai_gateway_response_handling.go）与
				// http_bridge（openai_ws_http_bridge.go）两条路径早已这么做，
				// ctx_pool 的 ingress 直写路径是唯一漏掉的一条 —— 同一个上游降载
				// 事件在这里会让会话就地终止，切到 http_bridge 却能正常退避重试。
				//
				// 必须写进独立变量而不是原地改 upstreamMessage：下面的
				// markOpenAIWSClientVisibleFailure 与 handleOpenAIWSTerminalTransientFailure
				// 仍要按未改写的原始 payload 判定账号状态，这正是
				// sanitizeOpenAICapacityShedErrorCodeForClient 注释里写明的前提。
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
				if isTerminalEvent && !turnInterrupt.requested {
					boundHTTPResponseID = s.bindOpenAIWSHTTPResponse(ctx, c, account, lease.ConnID(), eventType, upstreamMessage)
				}
				if err := writeClientMessage(clientMessage); err != nil {
					if isOpenAIWSClientDisconnectError(err) {
						clientDisconnected = true
						closeStatus, closeReason := summarizeOpenAIWSReadCloseError(err)
						logOpenAIWSModeInfo(
							"ingress_ws_client_disconnected_drain account_id=%d turn=%d conn_id=%s close_status=%s close_reason=%s",
							account.ID,
							turn,
							truncateOpenAIWSLogValue(lease.ConnID(), openAIWSIDValueMaxLen),
							closeStatus,
							truncateOpenAIWSLogValue(closeReason, openAIWSHeaderValueMaxLen),
						)
					} else {
						return partialResultWithUsage(), wrapOpenAIWSIngressTurnError(
							"write_client",
							fmt.Errorf("write client websocket event: %w", err),
							wroteDownstream,
						)
					}
				} else {
					wroteDownstream = true
					if eventType == "error" && turnBilling.overloaded {
						bareOverloadWritten = true
					} else {
						markOpenAIWSClientVisibleFailure(c, eventType, upstreamMessage)
					}
				}
			}
			if rejectedParentErr != nil {
				lease.MarkBroken()
				return partialResultWithUsage(), wrapOpenAIWSIngressTurnError(
					"previous_response_rejected", rejectedParentErr, wroteDownstream)
			}
			if isTerminalEvent || terminateOnRelayedError {
				if clientDisconnected && !turnInterrupt.requested {
					if raw := turnInterrupt.automaticRequest(); len(raw) > 0 {
						if err := sendInterrupt(raw); err != nil {
							turnInterrupt.failure = err
							turnInterruptFailure = NewOpenAIWSClientCloseError(coderws.StatusProtocolError, "websocket interruption write failed", err)
						}
					}
				}
				terminalEvent := "error"
				if isTerminalEvent {
					terminalEvent = s.handleOpenAIWSTerminalTransientFailure(ctx, account, mappedModel, lease.HandshakeHeaders(), upstreamMessage)
				}
				status := eventResponse.Get("status").String()
				delivered := !clientDisconnected && !turnInterrupt.requested
				webSearchHistory.complete(eventResponse.Get("id").String(), delivered && successfulOpenAIResponseAuthOwnerTerminal(terminalEvent) && (status == "" || status == "completed"))
				if delivered && wroteDownstream && businessWrite && observedFirstOutput && terminalEventCount == 1 &&
					terminalEvent == "response.completed" && status == "completed" && !turnBilling.overloaded &&
					turnInterrupt.ready() && turnInterrupt.reusable() && ctx.Err() == nil && lease.rustConfirmedTransport() &&
					confirmedCodexText(upstreamMessage, true, responseID) {
					confirmedCodex.pool.Add(1)
				}
				// 客户端已断连时，上游连接的 session 状态不可信，标记 broken 避免回池复用。
				if clientDisconnected && !turnInterrupt.requested {
					lease.MarkBroken()
				}
				firstTokenMsValue := -1
				if firstTokenMs != nil {
					firstTokenMsValue = *firstTokenMs
				}
				if debugEnabled {
					logOpenAIWSModeDebug(
						"ingress_ws_turn_completed account_id=%d turn=%d conn_id=%s response_id=%s duration_ms=%d events=%d token_events=%d terminal_events=%d first_event=%s last_event=%s first_token_ms=%d client_disconnected=%v",
						account.ID,
						turn,
						truncateOpenAIWSLogValue(lease.ConnID(), openAIWSIDValueMaxLen),
						truncateOpenAIWSLogValue(responseID, openAIWSIDValueMaxLen),
						time.Since(turnStart).Milliseconds(),
						eventCount,
						tokenEventCount,
						terminalEventCount,
						truncateOpenAIWSLogValue(firstEventType, openAIWSLogValueMaxLen),
						truncateOpenAIWSLogValue(lastEventType, openAIWSLogValueMaxLen),
						firstTokenMsValue,
						clientDisconnected,
					)
				}
				imageCount := imageCounter.Count()
				result := &OpenAIForwardResult{
					RequestID:                     responseID,
					Usage:                         usage,
					Model:                         originalModel,
					UpstreamModel:                 mappedModel,
					UpstreamResponseModel:         responseModelObserver.Model(),
					UpstreamResponseModelConflict: responseModelObserver.Conflict(),
					UpstreamResponseServiceTier:   responseModelObserver.ServiceTier(),
					ServiceTier:                   resolvedOpenAIUpstreamServiceTierFromObserver(responseModelObserver, extractOpenAIServiceTierFromBody(payload)),
					ReasoningEffort:               ApplyThinkingEnabledFallback(extractOpenAIReasoningEffortFromBody(payload, mappedModel, originalModel), payload, mappedModel),
					RequestedReasoningEffort:      requestedReasoningEffort,
					Stream:                        reqStream,
					OpenAIWSMode:                  true,
					ClientDisconnect:              clientDisconnected,
					UpstreamTerminalEvent:         terminalEvent,
					SkipFailureBilling:            turnBilling.skipEstimate() && !openAIUsageHasTokens(&usage) && imageCount == 0,
					ProviderOverloaded:            turnBilling.overloaded,
					ResponseHeaders:               lease.HandshakeHeaders(),
					Duration:                      time.Since(turnStart),
					FirstTokenMs:                  firstTokenMs,
					wsHTTPResponseOwnerID:         boundHTTPResponseID,
				}
				if replayInput := replayCollector.AllItems(); len(replayInput) > 0 {
					result.wsReplayInput = replayInput
					result.wsReplayInputExists = true
				}
				result.wsReplayInputComplete = replayCollector.Complete()
				if imageCount > 0 {
					result.ImageCount = imageCount
					result.ImageSize = imageSizeTier
					result.ImageInputSize = imageInputSize
					result.ImageOutputSizes = imageCounter.Sizes()
					result.BillingModel = imageBillingModel
				}
				terminalResult = result
				if turnInterrupt.requested {
					result.wsReplayInput = nil
					result.wsReplayInputExists = false
				}
				// A bare parent error ends this turn without a response terminal.
				// Do not consume the client's full-history retry as an interrupt
				// acknowledgement.
				if terminateOnRelayedError && !turnInterrupt.requested {
					return settledTerminal(), nil
				}
				if turnInterrupt.ready() {
					if isOpenAIModelUnavailableTerminalEvent(upstreamMessage) {
						MarkOpenAIRequestModelRejection(c)
						lease.MarkBroken()
						setOpsUpstreamError(c, http.StatusSwitchingProtocols, OpenAIModelUnavailableClientMessage, "")
						return settledTerminal(), NewOpenAIWSClientCloseError(coderws.StatusPolicyViolation, OpenAIModelUnavailableClientMessage, nil)
					}
					if !turnInterrupt.reusable() {
						lease.MarkBroken()
						if turnInterruptFailure == nil {
							turnInterruptFailure = NewOpenAIWSClientCloseError(coderws.StatusProtocolError, "interrupted response is not reusable", errOpenAIWSInterruptProtocol)
						}
					}
					return settledTerminal(), nil
				}
			}
		}
	}

	currentPayload := firstPayload.payloadRaw
	currentIdentitySourceRaw := firstPayload.accountIdentitySourceRaw
	// Admission hooks must see client model candidates before upstream mapping.
	currentClientPayload := firstPayload.rawForHash
	currentOriginalModel := firstPayload.originalModel
	currentImageBillingModel := firstPayload.imageBillingModel
	currentImageSizeTier := firstPayload.imageSizeTier
	currentImageInputSize := firstPayload.imageInputSize
	currentPayloadBytes := firstPayload.payloadBytes
	currentRequestedReasoningEffort := firstPayload.requestedReasoningEffort
	isStrictAffinityTurn := func(payload []byte) bool {
		if !storeDisabled {
			return false
		}
		return strings.TrimSpace(openAIWSPayloadStringFromRaw(payload, "previous_response_id")) != ""
	}
	var sessionLease *openAIWSConnLease
	sessionConnID := ""
	pinnedSessionConnID := ""
	unpinSessionConn := func(connID string) {
		connID = strings.TrimSpace(connID)
		if connID == "" || pinnedSessionConnID != connID {
			return
		}
		pool.UnpinConn(account.ID, connID)
		pinnedSessionConnID = ""
	}
	pinSessionConn := func(connID string) {
		if !storeDisabled {
			return
		}
		connID = strings.TrimSpace(connID)
		if connID == "" || pinnedSessionConnID == connID {
			return
		}
		if pinnedSessionConnID != "" {
			pool.UnpinConn(account.ID, pinnedSessionConnID)
			pinnedSessionConnID = ""
		}
		if pool.PinConn(account.ID, connID) {
			pinnedSessionConnID = connID
		}
	}
	// lastTurnClean 标记最后一轮 sendAndRelay 是否正常完成（收到终端事件且客户端未断连）。
	// 所有异常路径（读写错误、error 事件、客户端断连）已在各自分支或上层（L3403）中 MarkBroken，
	// 因此 releaseSessionLease 中只需在非正常结束时 MarkBroken。
	lastTurnClean := false
	releaseSessionLease := func() {
		if sessionLease == nil {
			return
		}
		if !lastTurnClean {
			sessionLease.MarkBroken()
		}
		unpinSessionConn(sessionConnID)
		sessionLease.Release()
		if debugEnabled {
			logOpenAIWSModeDebug(
				"ingress_ws_upstream_released account_id=%d conn_id=%s",
				account.ID,
				truncateOpenAIWSLogValue(sessionConnID, openAIWSIDValueMaxLen),
			)
		}
	}
	defer releaseSessionLease()

	turn := 1
	defer func() {
		var failoverErr *UpstreamFailoverError
		var currentTurnErr *openAIWSCurrentTurnFailoverError
		if turn > 1 && errors.As(returnErr, &failoverErr) && !errors.As(returnErr, &currentTurnErr) {
			// A later error with no proven replay payload closes the client
			// connection instead of forwarding the initial turn again.
			returnErr = newOpenAIWSCurrentTurnFailoverError(returnErr, nil)
		}
	}()
	rejectedFieldRetryState = openAIResponsesRejectedFieldRetryStateForRequest(c, currentPayload)
	turnRetry := 0
	turnPrevRecoveryTried := false
	lastTurnFinishedAt := time.Time{}
	lastTurnResponseID := ""
	lastTurnWindowID := ""
	lastTurnPayload := []byte(nil)
	var lastTurnStrictState *openAIWSIngressPreviousTurnStrictState
	lastTurnReplayInput := []json.RawMessage(nil)
	lastTurnReplayInputExists := false
	lastTurnHistoryComplete := false
	observedTurnOutput := openAIWSObservedOutputProvenance{legacyPrefix: account.Platform != PlatformOpenAI}
	currentTurnHistoryComplete := false
	currentTurnHistoryFiltered := false
	currentTurnReplayInput := []json.RawMessage(nil)
	currentTurnReplayInputExists := false
	skipBeforeTurn := false
	hasCurrentOrReplayFunctionCallOutput := func(payload []byte) bool {
		if openAIWSRawPayloadHasToolCallOutput(payload) {
			return true
		}
		return currentTurnReplayInputExists && openAIWSRawItemsHasFunctionCallOutput(currentTurnReplayInput)
	}
	resetSessionLease := func(markBroken bool) {
		if sessionLease == nil {
			return
		}
		if markBroken {
			sessionLease.MarkBroken()
		}
		releaseSessionLease()
		sessionLease = nil
		sessionConnID = ""
		preferredConnID = ""
	}
	recoverIngressPrevResponseNotFound := func(relayErr error, turn int, connID string, replayInputComplete bool) bool {
		if ctx.Err() != nil || !isOpenAIWSIngressPreviousResponseNotFound(relayErr) {
			return false
		}
		if turnPrevRecoveryTried || !s.openAIWSIngressPreviousResponseRecoveryEnabled() || !replayInputComplete {
			return false
		}
		if !openAIContinuationReplayInputProof(currentPayload, currentTurnReplayInput, currentTurnHistoryComplete, true) {
			return false
		}
		// 携带 function_call_output 的请求不能丢弃 previous_response_id：
		// 上游 API 需要 response chain 来匹配 tool_result 与之前的 tool_use，
		// 丢弃后会导致 "No tool call found for function call output" 400 错误。
		if hasCurrentOrReplayFunctionCallOutput(currentPayload) {
			return false
		}
		if isStrictAffinityTurn(currentPayload) {
			// Layer 2：严格亲和链路命中 previous_response_not_found 时，降级为“去掉 previous_response_id 后重放一次”。
			// 该错误说明续链锚点已失效，继续 strict fail-close 只会直接中断本轮请求。
			logOpenAIWSModeInfo(
				"ingress_ws_prev_response_recovery_layer2 account_id=%d turn=%d conn_id=%s store_disabled_conn_mode=%s action=drop_previous_response_id_retry",
				account.ID,
				turn,
				truncateOpenAIWSLogValue(connID, openAIWSIDValueMaxLen),
				normalizeOpenAIWSLogValue(storeDisabledConnMode),
			)
		}
		turnPrevRecoveryTried = true
		updatedPayload, removed, dropErr := dropPreviousResponseIDFromRawPayload(currentPayload)
		if dropErr != nil || !removed {
			reason := "not_removed"
			if dropErr != nil {
				reason = "drop_error"
			}
			logOpenAIWSModeInfo(
				"ingress_ws_prev_response_recovery_skip account_id=%d turn=%d conn_id=%s reason=%s",
				account.ID,
				turn,
				truncateOpenAIWSLogValue(connID, openAIWSIDValueMaxLen),
				normalizeOpenAIWSLogValue(reason),
			)
			return false
		}
		updatedWithInput, setInputErr := setOpenAIWSPayloadInputSequence(
			updatedPayload,
			currentTurnReplayInput,
			currentTurnReplayInputExists,
		)
		if setInputErr != nil {
			logOpenAIWSModeInfo(
				"ingress_ws_prev_response_recovery_skip account_id=%d turn=%d conn_id=%s reason=set_full_input_error cause=%s",
				account.ID,
				turn,
				truncateOpenAIWSLogValue(connID, openAIWSIDValueMaxLen),
				truncateOpenAIWSLogValue(setInputErr.Error(), openAIWSLogValueMaxLen),
			)
			return false
		}
		logOpenAIWSModeInfo(
			"ingress_ws_prev_response_recovery account_id=%d turn=%d conn_id=%s action=drop_previous_response_id retry=1",
			account.ID,
			turn,
			truncateOpenAIWSLogValue(connID, openAIWSIDValueMaxLen),
		)
		currentPayload = updatedWithInput
		currentPayloadBytes = len(updatedWithInput)
		resetSessionLease(true)
		skipBeforeTurn = true
		return true
	}
	retryIngressTurn := func(relayErr error, turn int, connID string) bool {
		if ctx.Err() != nil || !isOpenAIWSIngressTurnRetryable(relayErr) || turnRetry >= 1 {
			return false
		}
		if isStrictAffinityTurn(currentPayload) {
			logOpenAIWSModeInfo(
				"ingress_ws_turn_retry_skip account_id=%d turn=%d conn_id=%s reason=strict_affinity",
				account.ID,
				turn,
				truncateOpenAIWSLogValue(connID, openAIWSIDValueMaxLen),
			)
			return false
		}
		turnRetry++
		logOpenAIWSModeInfo(
			"ingress_ws_turn_retry account_id=%d turn=%d retry=%d reason=%s conn_id=%s",
			account.ID,
			turn,
			turnRetry,
			truncateOpenAIWSLogValue(openAIWSIngressTurnRetryReason(relayErr), openAIWSLogValueMaxLen),
			truncateOpenAIWSLogValue(connID, openAIWSIDValueMaxLen),
		)
		resetSessionLease(true)
		skipBeforeTurn = true
		return true
	}
	for {
		if turn > 1 && !skipBeforeTurn && hooks != nil && hooks.BeforeRequest != nil {
			if err := hooks.BeforeRequest(turn, currentClientPayload, currentOriginalModel); err != nil {
				return err
			}
		}
		if turn > 1 {
			if err := s.quotaFailureForWSTurn(ctx, account, currentClientPayload, currentOriginalModel, currentUpstreamModel); err != nil {
				return err
			}
		}
		if !skipBeforeTurn && hooks != nil && hooks.BeforeTurn != nil {
			if err := hooks.BeforeTurn(turn); err != nil {
				return err
			}
		}
		if !skipBeforeTurn && hooks != nil && hooks.ObserveClientTurn != nil {
			hooks.ObserveClientTurn(turn, currentClientPayload, currentUpstreamModel)
		}
		skipBeforeTurn = false
		// Only client-supplied window IDs indicate compaction. Synthesized
		// upstream metadata can change when a client omits a window.
		_, contextWindowBoundary, boundaryErr := normalizeOpenAIWSContextWindowBoundary(
			currentClientPayload,
			lastTurnWindowID,
		)
		if boundaryErr != nil {
			return fmt.Errorf("normalize Codex websocket context-window boundary: %w", boundaryErr)
		}
		if contextWindowBoundary.Changed {
			lastTurnResponseID = ""
			lastTurnPayload = nil
			lastTurnStrictState = nil
			lastTurnReplayInput = nil
			lastTurnReplayInputExists = false
			lastTurnHistoryComplete = false
			logOpenAIWSModeInfo(
				"ingress_ws_context_window_changed account_id=%d turn=%d conn_id=%s action=break_previous_response_chain previous_window_id=%s current_window_id=%s previous_response_id_removed=%v",
				account.ID,
				turn,
				truncateOpenAIWSLogValue(sessionConnID, openAIWSIDValueMaxLen),
				truncateOpenAIWSLogValue(lastTurnWindowID, openAIWSIDValueMaxLen),
				truncateOpenAIWSLogValue(contextWindowBoundary.WindowID, openAIWSIDValueMaxLen),
				contextWindowBoundary.PreviousResponseIDRemoved,
			)
		}
		// 剥离本会话已知失效的加密项，阻断同一失效密文随历史反复触发上游拒绝。
		// 历史序列须同步剥离，否则与已剥离的当前 input 项错位，prefix 复用失配。
		if invalidDigests := s.sessionInvalidEncryptedContentDigests(groupID, sessionHash); len(invalidDigests) > 0 {
			strippedPayload, strippedCount := s.stripSessionInvalidEncryptedContentLogged(
				currentPayload, invalidDigests, "ingress_ws_invalid_encrypted_lineage_strip", account.ID, turn,
			)
			if strippedCount > 0 {
				currentTurnHistoryFiltered = true
				currentPayload = strippedPayload
				currentPayloadBytes = len(strippedPayload)
			}
			if lastTurnReplayInputExists {
				var stripped int
				lastTurnReplayInput, stripped = stripOpenAIInvalidEncryptedContentFromReplayItems(lastTurnReplayInput, invalidDigests)
				lastTurnHistoryComplete = lastTurnHistoryComplete && stripped == 0
			}
		}
		currentPreviousResponseID := openAIWSPayloadStringFromRaw(currentPayload, "previous_response_id")
		expectedPrev := strings.TrimSpace(lastTurnResponseID)
		toolSignals := ToolContinuationSignals{
			HasFunctionCallOutput: openAIWSRawPayloadHasToolCallOutput(currentPayload),
		}
		if toolSignals.HasFunctionCallOutput {
			var currentReqBody map[string]any
			if err := json.Unmarshal(currentPayload, &currentReqBody); err == nil {
				toolSignals = AnalyzeToolContinuationSignals(currentReqBody)
			}
		}
		currentToolProof := AnalyzeOpenAIContinuationReplayProof(currentPayload)
		if toolSignals.HasFunctionCallOutput {
			toolSignals.HasToolCallContext = openAIInputCoversToolOutputs(currentToolProof)
		}
		hasFunctionCallOutput := toolSignals.HasFunctionCallOutput
		// Store-disabled clients can omit the anchor for a pending tool result.
		// A progress notification alone cannot identify the preceding response.
		if shouldInferIngressFunctionCallOutputPreviousResponseID(
			storeDisabled,
			turn,
			toolSignals,
			currentPreviousResponseID,
			expectedPrev,
		) && (account.Platform != PlatformOpenAI || !openAIWSHasCodexExecNotification(currentPayload)) {
			updatedPayload, setPrevErr := setPreviousResponseIDToRawPayload(currentPayload, expectedPrev)
			if setPrevErr != nil {
				logOpenAIWSModeInfo(
					"ingress_ws_function_call_output_prev_infer_skip account_id=%d turn=%d conn_id=%s reason=set_previous_response_id_error cause=%s expected_previous_response_id=%s",
					account.ID,
					turn,
					truncateOpenAIWSLogValue(sessionConnID, openAIWSIDValueMaxLen),
					truncateOpenAIWSLogValue(setPrevErr.Error(), openAIWSLogValueMaxLen),
					truncateOpenAIWSLogValue(expectedPrev, openAIWSIDValueMaxLen),
				)
			} else {
				currentPayload = updatedPayload
				currentPayloadBytes = len(updatedPayload)
				currentPreviousResponseID = expectedPrev
				logOpenAIWSModeInfo(
					"ingress_ws_function_call_output_prev_infer account_id=%d turn=%d conn_id=%s action=set_previous_response_id previous_response_id=%s",
					account.ID,
					turn,
					truncateOpenAIWSLogValue(sessionConnID, openAIWSIDValueMaxLen),
					truncateOpenAIWSLogValue(expectedPrev, openAIWSIDValueMaxLen),
				)
			}
		}
		if account.Platform == PlatformOpenAI && currentPreviousResponseID == "" {
			if err := ValidateOpenAIContinuationInput(currentPayload); err != nil {
				return NewOpenAIWSClientCloseError(coderws.StatusPolicyViolation, err.Error(), err)
			}
		}
		chainedFromObservedResponse := openAIContinuationMatchesObservedResponse(currentPayload, lastTurnResponseID)
		currentTurnHistoryFiltered = currentTurnHistoryFiltered || !openAIUnambiguousJSONObject(currentClientPayload)
		currentTurnHistoryComplete = !currentTurnHistoryFiltered && (openAIContinuationStartsCompleteHistory(currentPayload) || (chainedFromObservedResponse && lastTurnHistoryComplete))
		if !chainedFromObservedResponse || !currentTurnHistoryComplete {
			observedTurnOutput.reset()
		}
		nextReplayInput, nextReplayInputExists, replayInputErr := buildOpenAIWSReplayInputSequence(
			lastTurnReplayInput,
			lastTurnReplayInputExists && chainedFromObservedResponse,
			currentPayload,
			chainedFromObservedResponse,
			&observedTurnOutput,
		)
		if replayInputErr != nil {
			logOpenAIWSModeInfo(
				"ingress_ws_replay_input_skip account_id=%d turn=%d conn_id=%s reason=build_error cause=%s",
				account.ID,
				turn,
				truncateOpenAIWSLogValue(sessionConnID, openAIWSIDValueMaxLen),
				truncateOpenAIWSLogValue(replayInputErr.Error(), openAIWSLogValueMaxLen),
			)
			currentTurnReplayInput = nil
			currentTurnReplayInputExists = false
			currentTurnHistoryComplete = false
		} else {
			currentTurnReplayInput = nextReplayInput
			currentTurnReplayInputExists = nextReplayInputExists
		}
		replayHasFunctionCallOutput := currentTurnReplayInputExists &&
			openAIWSRawItemsHasFunctionCallOutput(currentTurnReplayInput)
		hasFunctionCallOutput = hasFunctionCallOutput || replayHasFunctionCallOutput
		if storeDisabled && turn > 1 && currentPreviousResponseID != "" {
			shouldKeepPreviousResponseID := false
			strictReason := ""
			var strictErr error
			if lastTurnStrictState != nil {
				shouldKeepPreviousResponseID, strictReason, strictErr = shouldKeepIngressPreviousResponseIDWithStrictState(
					lastTurnStrictState,
					currentPayload,
					lastTurnResponseID,
					hasFunctionCallOutput,
				)
			} else {
				shouldKeepPreviousResponseID, strictReason, strictErr = shouldKeepIngressPreviousResponseID(
					lastTurnPayload,
					currentPayload,
					lastTurnResponseID,
					hasFunctionCallOutput,
				)
			}
			if strictErr != nil {
				logOpenAIWSModeInfo(
					"ingress_ws_prev_response_strict_eval account_id=%d turn=%d conn_id=%s action=keep_previous_response_id reason=%s cause=%s previous_response_id=%s expected_previous_response_id=%s has_function_call_output=%v",
					account.ID,
					turn,
					truncateOpenAIWSLogValue(sessionConnID, openAIWSIDValueMaxLen),
					normalizeOpenAIWSLogValue(strictReason),
					truncateOpenAIWSLogValue(strictErr.Error(), openAIWSLogValueMaxLen),
					truncateOpenAIWSLogValue(currentPreviousResponseID, openAIWSIDValueMaxLen),
					truncateOpenAIWSLogValue(expectedPrev, openAIWSIDValueMaxLen),
					hasFunctionCallOutput,
				)
			} else if !shouldKeepPreviousResponseID && openAIContinuationReplayInputProof(currentPayload, currentTurnReplayInput, currentTurnHistoryComplete, true) {
				updatedPayload, removed, dropErr := dropPreviousResponseIDFromRawPayload(currentPayload)
				if dropErr != nil || !removed {
					dropReason := "not_removed"
					if dropErr != nil {
						dropReason = "drop_error"
					}
					logOpenAIWSModeInfo(
						"ingress_ws_prev_response_strict_eval account_id=%d turn=%d conn_id=%s action=keep_previous_response_id reason=%s drop_reason=%s previous_response_id=%s expected_previous_response_id=%s has_function_call_output=%v",
						account.ID,
						turn,
						truncateOpenAIWSLogValue(sessionConnID, openAIWSIDValueMaxLen),
						normalizeOpenAIWSLogValue(strictReason),
						normalizeOpenAIWSLogValue(dropReason),
						truncateOpenAIWSLogValue(currentPreviousResponseID, openAIWSIDValueMaxLen),
						truncateOpenAIWSLogValue(expectedPrev, openAIWSIDValueMaxLen),
						hasFunctionCallOutput,
					)
				} else {
					updatedWithInput, setInputErr := setOpenAIWSPayloadInputSequence(
						updatedPayload,
						currentTurnReplayInput,
						currentTurnReplayInputExists,
					)
					if setInputErr != nil {
						logOpenAIWSModeInfo(
							"ingress_ws_prev_response_strict_eval account_id=%d turn=%d conn_id=%s action=keep_previous_response_id reason=%s drop_reason=set_full_input_error previous_response_id=%s expected_previous_response_id=%s cause=%s has_function_call_output=%v",
							account.ID,
							turn,
							truncateOpenAIWSLogValue(sessionConnID, openAIWSIDValueMaxLen),
							normalizeOpenAIWSLogValue(strictReason),
							truncateOpenAIWSLogValue(currentPreviousResponseID, openAIWSIDValueMaxLen),
							truncateOpenAIWSLogValue(expectedPrev, openAIWSIDValueMaxLen),
							truncateOpenAIWSLogValue(setInputErr.Error(), openAIWSLogValueMaxLen),
							hasFunctionCallOutput,
						)
					} else {
						currentPayload = updatedWithInput
						currentPayloadBytes = len(updatedWithInput)
						logOpenAIWSModeInfo(
							"ingress_ws_prev_response_strict_eval account_id=%d turn=%d conn_id=%s action=drop_previous_response_id_full_create reason=%s previous_response_id=%s expected_previous_response_id=%s has_function_call_output=%v",
							account.ID,
							turn,
							truncateOpenAIWSLogValue(sessionConnID, openAIWSIDValueMaxLen),
							normalizeOpenAIWSLogValue(strictReason),
							truncateOpenAIWSLogValue(currentPreviousResponseID, openAIWSIDValueMaxLen),
							truncateOpenAIWSLogValue(expectedPrev, openAIWSIDValueMaxLen),
							hasFunctionCallOutput,
						)
						currentPreviousResponseID = ""
					}
				}
			}
		}
		forcePreferredConn := isStrictAffinityTurn(currentPayload)
		if cookieWS && sessionLease != nil && sessionLease.CookieExpired() {
			// Rebuild from the replay history at a turn boundary. Tool output
			// without its original call cannot be moved safely to a new socket.
			if currentPreviousResponseID != "" {
				if !openAIContinuationReplayInputProof(currentPayload, currentTurnReplayInput, currentTurnHistoryComplete, true) {
					return NewOpenAIWSClientCloseError(coderws.StatusPolicyViolation, "upstream Cookie expired; continuation requires complete conversation history", nil)
				}
				migrated, _, dropErr := dropPreviousResponseIDFromRawPayload(currentPayload)
				if dropErr != nil {
					return dropErr
				}
				migrated, replayErr := setOpenAIWSPayloadInputSequence(migrated, currentTurnReplayInput, true)
				if replayErr != nil {
					return replayErr
				}
				currentPayload = migrated
				currentPayloadBytes = len(migrated)
				currentPreviousResponseID = ""
				forcePreferredConn = false
			}
			resetSessionLease(true)
		}
		if sessionLease == nil {
			acquiredLease, acquireErr := acquireTurnLease(turn, preferredConnID, forcePreferredConn, turnRetry > 0)
			if acquireErr != nil {
				if initialEdgeTripped || errors.Is(acquireErr, errOpenAIWSEdgeBackoff) {
					if ctx.Err() != nil {
						return ctx.Err()
					}
					failure := openAIWSNativeEdgeFailure(c, account, acquireErr)
					if failure == nil {
						return acquireErr
					}
					denied := s.nativeOpenAIWSBridgeDenied(ctx, c, account, hooks, firstClientMessage, currentPayload)
					if denied == "" {
						switch {
						case turn != 1 || turnRetry != 0 || forcePreferredConn:
							denied = "retry_or_continuation"
						case !currentTurnHistoryComplete || currentTurnHistoryFiltered || !bytes.Equal(firstPayload.payloadRaw, currentPayload):
							denied = "unproven_history"
						}
					}
					if denied != "" {
						failure.WSRecovery.BridgeDenied = denied
						return failure
					}
					useHTTPBridge = true
					refreshIngressRouteState(firstPayload)
					return runHTTPBridge(failure)
				}
				if cookieWS && turn > 1 {
					acquireErr = wrapOpenAICookieWSCurrentTurnFailover(acquireErr, currentIdentitySourceRaw, currentTurnReplayInput, currentTurnReplayInputExists, currentOriginalModel)
				} else if turn > 1 {
					acquireErr = wrapProvenOpenAIWSCurrentTurnFailover(acquireErr, currentClientPayload, currentTurnReplayInput, currentTurnReplayInputExists && currentTurnHistoryComplete, currentOriginalModel)
				}
				return fmt.Errorf("acquire upstream websocket: %w", acquireErr)
			}
			sessionLease = acquiredLease
			sessionConnID = strings.TrimSpace(sessionLease.ConnID())
			if storeDisabled {
				pinSessionConn(sessionConnID)
			} else {
				unpinSessionConn(sessionConnID)
			}
		}
		if account.IsOpenAIOAuthLike() && sessionLease.initializedWithoutWebSearch() && openAIWSWebSearchDeclared(currentPayload) {
			if !currentTurnReplayInputExists || !openAIContinuationReplayInputProof(currentPayload, currentTurnReplayInput, currentTurnHistoryComplete, true) {
				return NewOpenAIWSClientCloseError(coderws.StatusPolicyViolation, openAIWSWebSearchReconnectMessage, nil)
			}
			fullPayload, err := setOpenAIWSPayloadInputSequence(RemovePreviousResponseIDFromBody(currentPayload), currentTurnReplayInput, true)
			if err != nil {
				return fmt.Errorf("rebuild websocket input for web search activation: %w", err)
			}
			logOpenAIWSModeInfo("ingress_ws_web_search_activation account_id=%d turn=%d action=reconnect", account.ID, turn)
			resetSessionLease(true)
			acquiredLease, acquireErr := acquireTurnLease(turn, "", false, true)
			if acquireErr != nil {
				return fmt.Errorf("acquire upstream websocket for web search activation: %w", acquireErr)
			}
			sessionLease = acquiredLease
			sessionConnID = strings.TrimSpace(sessionLease.ConnID())
			pinSessionConn(sessionConnID)
			currentPayload = fullPayload
			currentPayloadBytes = len(fullPayload)
			currentPreviousResponseID = ""
			forcePreferredConn = false
		}
		// Official Codex never pings upstream between turns; a dead socket shows
		// up on the next write and goes through the normal retry path.
		shouldPreflightPing := turn > 1 && sessionLease != nil && sessionLease.SupportsIdlePingWithoutReader() && turnRetry == 0 &&
			(s.cfg == nil || s.cfg.Gateway.OpenAIWS.ClientPingEnabled)
		if shouldPreflightPing && openAIWSIngressPreflightPingIdle > 0 && !lastTurnFinishedAt.IsZero() {
			if time.Since(lastTurnFinishedAt) < openAIWSIngressPreflightPingIdle {
				shouldPreflightPing = false
			}
		}
		if shouldPreflightPing {
			if pingErr := sessionLease.PingWithTimeout(openAIWSProbePingTO); pingErr != nil {
				logOpenAIWSModeInfo(
					"ingress_ws_upstream_preflight_ping_fail account_id=%d turn=%d conn_id=%s cause=%s",
					account.ID,
					turn,
					truncateOpenAIWSLogValue(sessionConnID, openAIWSIDValueMaxLen),
					truncateOpenAIWSLogValue(pingErr.Error(), openAIWSLogValueMaxLen),
				)
				if forcePreferredConn {
					// 携带 function_call_output 的请求不能丢弃 previous_response_id：
					// 上游 API 需要 response chain 来匹配 tool_result 与之前的 tool_use，
					// 除非 replay input 已经包含与每个 tool_result 匹配的 tool_use 上下文。
					hasFCOutput := hasFunctionCallOutput
					hasReplayToolContext := hasFCOutput &&
						currentTurnReplayInputExists &&
						openAIWSRawItemsHaveToolCallContextForOutputs(currentTurnReplayInput)
					if !turnPrevRecoveryTried && currentPreviousResponseID != "" && openAIContinuationReplayInputProof(currentPayload, currentTurnReplayInput, currentTurnHistoryComplete, true) {
						updatedPayload, removed, dropErr := dropPreviousResponseIDFromRawPayload(currentPayload)
						if dropErr != nil || !removed {
							reason := "not_removed"
							if dropErr != nil {
								reason = "drop_error"
							}
							logOpenAIWSModeInfo(
								"ingress_ws_preflight_ping_recovery_skip account_id=%d turn=%d conn_id=%s reason=%s previous_response_id=%s",
								account.ID,
								turn,
								truncateOpenAIWSLogValue(sessionConnID, openAIWSIDValueMaxLen),
								normalizeOpenAIWSLogValue(reason),
								truncateOpenAIWSLogValue(currentPreviousResponseID, openAIWSIDValueMaxLen),
							)
						} else {
							updatedWithInput, setInputErr := setOpenAIWSPayloadInputSequence(
								updatedPayload,
								currentTurnReplayInput,
								currentTurnReplayInputExists,
							)
							if setInputErr != nil {
								logOpenAIWSModeInfo(
									"ingress_ws_preflight_ping_recovery_skip account_id=%d turn=%d conn_id=%s reason=set_full_input_error previous_response_id=%s cause=%s",
									account.ID,
									turn,
									truncateOpenAIWSLogValue(sessionConnID, openAIWSIDValueMaxLen),
									truncateOpenAIWSLogValue(currentPreviousResponseID, openAIWSIDValueMaxLen),
									truncateOpenAIWSLogValue(setInputErr.Error(), openAIWSLogValueMaxLen),
								)
							} else {
								logOpenAIWSModeInfo(
									"ingress_ws_preflight_ping_recovery account_id=%d turn=%d conn_id=%s action=drop_previous_response_id_retry previous_response_id=%s has_function_call_output=%v has_replay_tool_context=%v",
									account.ID,
									turn,
									truncateOpenAIWSLogValue(sessionConnID, openAIWSIDValueMaxLen),
									truncateOpenAIWSLogValue(currentPreviousResponseID, openAIWSIDValueMaxLen),
									hasFCOutput,
									hasReplayToolContext,
								)
								turnPrevRecoveryTried = true
								currentPayload = updatedWithInput
								currentPayloadBytes = len(updatedWithInput)
								resetSessionLease(true)
								skipBeforeTurn = true
								continue
							}
						}
					}
					if hasFCOutput && currentPreviousResponseID != "" {
						reason := "function_call_output_missing_replay_context"
						if hasReplayToolContext {
							reason = "function_call_output_replay_not_applied"
						}
						logOpenAIWSModeInfo(
							"ingress_ws_preflight_ping_recovery_skip account_id=%d turn=%d conn_id=%s reason=%s action=fail_close previous_response_id=%s has_replay_tool_context=%v",
							account.ID,
							turn,
							truncateOpenAIWSLogValue(sessionConnID, openAIWSIDValueMaxLen),
							reason,
							truncateOpenAIWSLogValue(currentPreviousResponseID, openAIWSIDValueMaxLen),
							hasReplayToolContext,
						)
					}
					resetSessionLease(true)
					return NewOpenAIWSClientCloseError(
						coderws.StatusPolicyViolation,
						"upstream continuation connection is unavailable; please restart the conversation",
						pingErr,
					)
				}
				resetSessionLease(true)

				acquiredLease, acquireErr := acquireTurnLease(turn, preferredConnID, forcePreferredConn, false)
				if acquireErr != nil {
					return fmt.Errorf("acquire upstream websocket after preflight ping fail: %w", acquireErr)
				}
				sessionLease = acquiredLease
				sessionConnID = strings.TrimSpace(sessionLease.ConnID())
				if storeDisabled {
					pinSessionConn(sessionConnID)
				}
			}
		}
		connID := sessionConnID
		if currentPreviousResponseID != "" {
			chainedFromLast := expectedPrev != "" && currentPreviousResponseID == expectedPrev
			currentPreviousResponseIDKind := ClassifyOpenAIPreviousResponseIDKind(currentPreviousResponseID)
			logOpenAIWSModeInfo(
				"ingress_ws_turn_chain account_id=%d turn=%d conn_id=%s previous_response_id=%s previous_response_id_kind=%s last_turn_response_id=%s chained_from_last=%v preferred_conn_id=%s header_session_id=%s header_conversation_id=%s has_turn_state=%v turn_state_len=%d has_prompt_cache_key=%v store_disabled=%v",
				account.ID,
				turn,
				truncateOpenAIWSLogValue(connID, openAIWSIDValueMaxLen),
				truncateOpenAIWSLogValue(currentPreviousResponseID, openAIWSIDValueMaxLen),
				normalizeOpenAIWSLogValue(currentPreviousResponseIDKind),
				truncateOpenAIWSLogValue(expectedPrev, openAIWSIDValueMaxLen),
				chainedFromLast,
				truncateOpenAIWSLogValue(preferredConnID, openAIWSIDValueMaxLen),
				openAIWSHeaderValueForLog(baseAcquireReq.Headers, "session_id"),
				openAIWSHeaderValueForLog(baseAcquireReq.Headers, "conversation_id"),
				turnState != "",
				len(turnState),
				openAIWSPayloadStringFromRaw(currentPayload, "prompt_cache_key") != "",
				storeDisabled,
			)
		}

		currentTurnReplayInputComplete := currentTurnReplayInputExists && openAIContinuationReplayInputProof(currentPayload, currentTurnReplayInput, currentTurnHistoryComplete, true)
		allowPrevResponseRecovery := !turnPrevRecoveryTried &&
			s.openAIWSIngressPreviousResponseRecoveryEnabled() &&
			currentPreviousResponseID != "" &&
			currentTurnReplayInputComplete &&
			!hasCurrentOrReplayFunctionCallOutput(currentPayload)
		result, relayErr := sendAndRelay(turn, sessionLease, currentPayload, currentPayloadBytes, currentOriginalModel, currentImageBillingModel, currentImageSizeTier, currentImageInputSize, currentRequestedReasoningEffort, allowPrevResponseRecovery)
		if relayErr != nil {
			lastTurnClean = false
			if isOpenAIWSSessionPreempted(ctx) {
				sessionLease.MarkBroken()
				settleOpenAIWSPreemptedUsage(hooks, turn, result)
				return errOpenAIWSSessionPreempted
			}
			var rejectedFieldErr *openAIWSRejectedFieldRetryError
			if errors.As(relayErr, &rejectedFieldErr) && rejectedFieldErr != nil && len(rejectedFieldErr.body) > 0 {
				currentTurnHistoryFiltered = currentTurnHistoryFiltered ||
					parseRawJSONView(currentPayload).Get("input").Raw != parseRawJSONView(rejectedFieldErr.body).Get("input").Raw
				currentPayload = append([]byte(nil), rejectedFieldErr.body...)
				currentPayloadBytes = len(currentPayload)
				skipBeforeTurn = true
				continue
			}
			if recoverIngressPrevResponseNotFound(relayErr, turn, connID, currentTurnReplayInputComplete) {
				continue
			}
			if retryIngressTurn(relayErr, turn, connID) {
				continue
			}
			if !cookieWS && turnRetry >= 1 && isOpenAIWSIngressTurnRetryable(relayErr) {
				s.markOpenAIWSSessionFailure(wsSessionScope, openAIWSSessionGeneration(ctx), "read_event", time.Now(), openAIWSFallbackRetryAt(relayErr))
			}
			finalErr := relayErr
			if unwrapped := errors.Unwrap(relayErr); unwrapped != nil {
				finalErr = unwrapped
			}
			if hooks != nil && hooks.AfterTurn != nil {
				hooks.AfterTurn(turn, result, finalErr)
			}
			sessionLease.MarkBroken()
			if cookieWS && turn > 1 {
				finalErr = wrapOpenAICookieWSCurrentTurnFailover(finalErr, currentIdentitySourceRaw, currentTurnReplayInput, currentTurnReplayInputExists, currentOriginalModel)
			} else if turn > 1 {
				noOutputOrUsage := result == nil
				finalErr = wrapProvenOpenAIWSCurrentTurnFailover(finalErr, currentClientPayload, currentTurnReplayInput, noOutputOrUsage && currentTurnReplayInputExists && currentTurnHistoryComplete, currentOriginalModel)
			}
			return finalErr
		}
		turnRetry = 0
		turnPrevRecoveryTried = false
		lastTurnFinishedAt = time.Now()
		lastTurnClean = true
		if hooks != nil && hooks.AfterTurn != nil {
			hooks.AfterTurn(turn, result, nil)
		}
		if result == nil {
			return errors.New("websocket turn result is nil")
		}
		if turnInterruptFailure != nil {
			lastTurnClean = false
			sessionLease.MarkBroken()
			// Retire an unacknowledged socket, but preserve the existing
			// successful usage settlement for an already-abandoned client.
			if result.ClientDisconnect {
				return nil
			}
			return turnInterruptFailure
		}
		responseID := strings.TrimSpace(result.RequestID)
		if result.UpstreamTerminalEvent == "error" {
			responseID = "" // Preserve the result for accounting, but never bind a bare error as a parent.
		}
		if turnInterrupt != nil && turnInterrupt.requested {
			responseID = ""
			lastTurnReplayInput = nil
			lastTurnReplayInputExists = false
			lastTurnHistoryComplete = false
			observedTurnOutput.reset()
			lastTurnStrictState = nil
			lastTurnPayload = nil
		}
		lastTurnResponseID = responseID
		if contextWindowBoundary.WindowID != "" {
			lastTurnWindowID = contextWindowBoundary.WindowID
			acceptedWindowID = lastTurnWindowID
		}
		// 正文共享：currentPayload/currentTurnReplayInput 均不可变，历史直接引用；
		// collector 增量经 combine 合并（新头数组）。
		if turnInterrupt == nil || !turnInterrupt.requested {
			lastTurnReplayInput = currentTurnReplayInput
			lastTurnReplayInputExists = currentTurnReplayInputExists
			lastTurnHistoryComplete = currentTurnHistoryComplete && result.wsReplayInputComplete && successfulOpenAIResponseAuthOwnerTerminal(result.UpstreamTerminalEvent)
			if !chainedFromObservedResponse || !lastTurnHistoryComplete {
				observedTurnOutput.reset()
			}
			if lastTurnHistoryComplete {
				observedTurnOutput.observeCompleteOutput(result.wsReplayInput)
			}
			if result.wsReplayInputExists {
				lastTurnReplayInput = combineOpenAIWSReplayItems(lastTurnReplayInput, result.wsReplayInput)
				lastTurnReplayInputExists = true
			}
			nextStrictState, strictStateErr := buildOpenAIWSIngressPreviousTurnStrictState(currentPayload)
			if strictStateErr != nil {
				lastTurnStrictState = nil
				// strict 状态不可用时保留整份上一轮 payload 供慢路径比较。
				lastTurnPayload = currentPayload
				logOpenAIWSModeInfo(
					"ingress_ws_prev_response_strict_state_skip account_id=%d turn=%d conn_id=%s reason=build_error cause=%s",
					account.ID,
					turn,
					truncateOpenAIWSLogValue(connID, openAIWSIDValueMaxLen),
					truncateOpenAIWSLogValue(strictStateErr.Error(), openAIWSLogValueMaxLen),
				)
			} else {
				lastTurnStrictState = nextStrictState
				lastTurnPayload = nil
			}

		}

		if responseID != "" && responseID != result.wsHTTPResponseOwnerID && stateStore != nil {
			ttl := s.openAIWSResponseStickyTTL()
			if successfulOpenAIResponseAuthOwnerTerminal(result.UpstreamTerminalEvent) {
				s.bindOpenAIResponseAuthOwner(ctx, c, account, responseID)
			}
			logOpenAIWSBindResponseAccountWarn(groupID, account.ID, responseID, stateStore.BindResponseAccount(ctx, groupID, responseID, account.ID, ttl))
			stateStore.BindResponseConn(responseID, connID, ttl)
		}
		if stateStore != nil && sessionHash != "" {
			stateStore.BindSessionConn(groupID, sessionHash, connID, s.openAIWSSessionStickyTTL())
		}
		if connID != "" {
			preferredConnID = connID
		}

		nextClientMessage, readErr := readClientMessage()
		receivedAt = time.Now()
		if readErr != nil {
			if isOpenAIWSSessionPreempted(ctx) {
				return errOpenAIWSSessionPreempted
			}
			if isOpenAIWSClientDisconnectError(readErr) {
				closeStatus, closeReason := summarizeOpenAIWSReadCloseError(readErr)
				logOpenAIWSModeInfo(
					"ingress_ws_client_closed account_id=%d conn_id=%s close_status=%s close_reason=%s",
					account.ID,
					truncateOpenAIWSLogValue(connID, openAIWSIDValueMaxLen),
					closeStatus,
					truncateOpenAIWSLogValue(closeReason, openAIWSHeaderValueMaxLen),
				)
				return nil
			}
			return fmt.Errorf("read client websocket request: %w", readErr)
		}

		for gjson.GetBytes(nextClientMessage, "type").String() == "response.interrupt" {
			if turnInterrupt == nil {
				return NewOpenAIWSClientCloseError(coderws.StatusPolicyViolation, "no response to interrupt", nil)
			}
			if err := turnInterrupt.request(nextClientMessage); err != nil {
				return NewOpenAIWSClientCloseError(coderws.StatusPolicyViolation, "interrupt does not match the current response", err)
			}
			lastTurnClean = false
			if err := sessionLease.WriteJSONWithContextTimeout(ctx, json.RawMessage(nextClientMessage), s.openAIWSWriteTimeout()); err != nil {
				return err
			}
			lateReader := &openAIWSInterruptReader{lease: sessionLease}
			ackBody, _, readErr := lateReader.read(ctx, s.openAIWSReadTimeout(), nil)
			lateReader.close()
			if readErr != nil {
				sessionLease.MarkBroken()
				return NewOpenAIWSClientCloseError(coderws.StatusProtocolError, "websocket interruption acknowledgement missing", readErr)
			}
			kind, id, _ := parseOpenAIWSEventEnvelope(ackBody)
			ack, ackErr := turnInterrupt.observe(ackBody, kind, id)
			if !ack || ackErr != nil || !turnInterrupt.reusable() {
				sessionLease.MarkBroken()
				return NewOpenAIWSClientCloseError(coderws.StatusProtocolError, "invalid websocket interruption acknowledgement", errOpenAIWSInterruptProtocol)
			}
			if err := writeClientMessage(ackBody); err != nil {
				return err
			}
			lastTurnClean = true
			lastTurnResponseID = ""
			webSearchHistory.complete("", false)
			lastTurnReplayInput = nil
			lastTurnReplayInputExists = false
			lastTurnHistoryComplete = false
			observedTurnOutput.reset()
			lastTurnStrictState = nil
			lastTurnPayload = nil
			nextClientMessage, readErr = readClientMessage()
			receivedAt = time.Now()
			if readErr != nil {
				if isOpenAIWSClientDisconnectError(readErr) {
					return nil
				}
				return readErr
			}
		}
		nextPayload, parseErr := parseClientPayload(turn+1, nextClientMessage)
		if parseErr != nil {
			return parseErr
		}
		currentTurnHistoryFiltered = false
		nextRoutingFields := gjson.GetManyBytes(nextPayload.payloadRaw, "model", "service_tier")
		if nextPayload.promptCacheKey != "" || cookieWS {
			// ingress 会话在整个客户端 WS 生命周期内复用同一上游连接；
			// prompt_cache_key 对握手头的更新仅在未来需要重新建连时生效。
			updatedHeaders, _, updHdrErr := s.buildOpenAIWSHeaders(
				ctx,
				c,
				account,
				token,
				wsDecision,
				isCodexCLI,
				turnState,
				strings.TrimSpace(c.GetHeader(openAIWSTurnMetadataHeader)),
				nextPayload.promptCacheKey,
				nextRoutingFields[0].String(),
				nextRoutingFields[1].String(),
			)
			if updHdrErr != nil {
				if cookieWS {
					replay, exists, replayErr := buildOpenAIWSReplayInputSequence(lastTurnReplayInput, lastTurnReplayInputExists, nextPayload.accountIdentitySourceRaw, nextPayload.previousResponseID != "", &observedTurnOutput)
					if replayErr != nil {
						return replayErr
					}
					return wrapOpenAICookieWSCurrentTurnFailover(updHdrErr, nextPayload.accountIdentitySourceRaw, replay, exists, nextPayload.originalModel)
				}
				logOpenAIWSModeInfo("ingress_ws_update_headers_failed account_id=%d err=%v", account.ID, updHdrErr)
			} else {
				if cookieWS {
					setOpenAICookieWSExecutionScope(updatedHeaders, c, sessionHash)
				} else if nativeTurnState {
					updatedHeaders.Del(openAIWSTurnStateHeader)
				}
				baseAcquireReq.Headers = updatedHeaders
			}
		}
		if !cookieWS {
			setOpenAICodexRoutingHint(baseAcquireReq.Headers, account, nextRoutingFields[0].String(), nextRoutingFields[1].String())
		}
		if nextPayload.previousResponseID != "" {
			expectedPrev := strings.TrimSpace(lastTurnResponseID)
			chainedFromLast := expectedPrev != "" && nextPayload.previousResponseID == expectedPrev
			nextPreviousResponseIDKind := ClassifyOpenAIPreviousResponseIDKind(nextPayload.previousResponseID)
			logOpenAIWSModeInfo(
				"ingress_ws_next_turn_chain account_id=%d turn=%d next_turn=%d conn_id=%s previous_response_id=%s previous_response_id_kind=%s last_turn_response_id=%s chained_from_last=%v has_prompt_cache_key=%v store_disabled=%v",
				account.ID,
				turn,
				turn+1,
				truncateOpenAIWSLogValue(connID, openAIWSIDValueMaxLen),
				truncateOpenAIWSLogValue(nextPayload.previousResponseID, openAIWSIDValueMaxLen),
				normalizeOpenAIWSLogValue(nextPreviousResponseIDKind),
				truncateOpenAIWSLogValue(expectedPrev, openAIWSIDValueMaxLen),
				chainedFromLast,
				nextPayload.promptCacheKey != "",
				storeDisabled,
			)
		}
		if stateStore != nil && nextPayload.previousResponseID != "" {
			if stickyConnID, ok := stateStore.GetResponseConn(nextPayload.previousResponseID); ok {
				if sessionConnID != "" && stickyConnID != "" && stickyConnID != sessionConnID {
					logOpenAIWSModeInfo(
						"ingress_ws_keep_session_conn account_id=%d turn=%d conn_id=%s sticky_conn_id=%s previous_response_id=%s",
						account.ID,
						turn,
						truncateOpenAIWSLogValue(sessionConnID, openAIWSIDValueMaxLen),
						truncateOpenAIWSLogValue(stickyConnID, openAIWSIDValueMaxLen),
						truncateOpenAIWSLogValue(nextPayload.previousResponseID, openAIWSIDValueMaxLen),
					)
				} else {
					preferredConnID = stickyConnID
				}
			}
		}
		currentPayload = nextPayload.payloadRaw
		currentIdentitySourceRaw = nextPayload.accountIdentitySourceRaw
		currentClientPayload = nextPayload.rawForHash
		currentOriginalModel = nextPayload.originalModel
		currentUpstreamModel = nextRoutingFields[0].String()
		currentImageBillingModel = nextPayload.imageBillingModel
		currentImageSizeTier = nextPayload.imageSizeTier
		currentImageInputSize = nextPayload.imageInputSize
		currentPayloadBytes = nextPayload.payloadBytes
		currentRequestedReasoningEffort = nextPayload.requestedReasoningEffort
		c.Set(openAIResponsesRejectedFieldRetryBudgetContextKey, &openAIResponsesRejectedFieldRetryBudget{})
		rejectedFieldRetryState = openAIResponsesRejectedFieldRetryStateForRequest(c, currentPayload)
		storeDisabled = s.isOpenAIWSStoreDisabledInRequestRaw(currentPayload, account)
		if !storeDisabled {
			unpinSessionConn(sessionConnID)
		}
		turn++
	}
}
