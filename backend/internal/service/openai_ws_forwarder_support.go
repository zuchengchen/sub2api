package service

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

func (s *OpenAIGatewayService) isOpenAIWSGeneratePrewarmEnabled() bool {
	return s != nil && s.cfg != nil && s.cfg.Gateway.OpenAIWS.PrewarmGenerateEnabled
}

func (s *OpenAIGatewayService) shouldPrewarmOpenAIWS(c *gin.Context, account *Account, payload map[string]any) bool {
	if !s.isOpenAIWSGeneratePrewarmEnabled() || account == nil || !account.IsOpenAIOAuthLike() ||
		GetOpenAIClientTransport(c) != OpenAIClientTransportHTTP {
		return false
	}
	// Native clients own startup prewarm, including a deliberate HTTP fallback.
	if c == nil || openai.IsCodexOfficialClientByHeaders(c.GetHeader("User-Agent"), c.GetHeader("originator")) {
		return false
	}
	_, hasGenerate := payload["generate"]
	return !hasGenerate
}

func (s *OpenAIGatewayService) isOpenAIWSDeltaContextEnabled() bool {
	return s != nil && s.cfg != nil && s.cfg.Gateway.OpenAIWS.DeltaContextEnabled
}

func (s *OpenAIGatewayService) isOpenAIWSExactFidelityEnabled() bool {
	return s != nil && s.cfg != nil && s.cfg.Gateway.OpenAIWS.ExactFidelityEnabled
}

// Preserve a native frame's metadata, including an explicitly empty value.
func applyOpenAIWSNativeTurnState(payload []byte, turnState string) ([]byte, error) {
	path := "client_metadata." + openAIWSTurnStateHeader
	if strings.TrimSpace(turnState) == "" || gjson.GetBytes(payload, path).Exists() {
		return payload, nil
	}
	return sjson.SetBytes(payload, path, turnState)
}

func (s *OpenAIGatewayService) applyOpenAIWSNativeTurnStateForAccount(c *gin.Context, account *Account, payload []byte, turnState string) ([]byte, error) {
	payload, err := applyOpenAIWSNativeTurnState(payload, turnState)
	if err != nil {
		return nil, err
	}
	return s.guardOpenAICodexTurnStatePayload(c, account, payload)
}

// openAIWSPrewarmResult 记录预热交换里入链所需的信息：官方把预热响应当作
// last_response（from_untraced_warmup），真实请求以它为 previous_response_id
// 锚点发送增量（包含首轮实际输入）。
type openAIWSPrewarmResult struct {
	ResponseID string
	// SentItems 是预热帧 input 的逻辑项（按线序原始字节）。
	SentItems []json.RawMessage
	// Only bounded fingerprints of successful, complete upstream output survive.
	OutputHashes []string
	OutputValid  bool
}

// This is a gateway error-settlement budget, not an upstream protocol limit.
// It never authorizes replay or promises all future metering has arrived.
const openAIWSErrorSettlementTimeout = 2 * time.Second

// openAIWSPrewarmTerminalError retains the final evidence after a known
// parameter error began settlement. It is never a transport retry signal.
type openAIWSPrewarmTerminalError struct {
	payload    []byte
	usage      OpenAIUsage
	responseID string
	cause      error
}

func (*openAIWSPrewarmTerminalError) Error() string {
	return "openai websocket prewarm terminal error"
}

func (e *openAIWSPrewarmTerminalError) Unwrap() error { return e.cause }

func openAIWSKnownParameterError(payload []byte) bool {
	err, ok := normalizeOpenAIUpstreamError(payload)
	if !ok || openAIStreamFailureStatus(payload, err.Message) != http.StatusBadRequest {
		return false
	}
	// Preserve the existing recovery/writer policy for these dedicated families.
	if isOpenAIModelUnavailableTerminalEvent(payload) || openAIImageGenerationUserError(payload) != nil ||
		isOpenAIContextWindowError(err.Message, payload) {
		return false
	}
	if hit, _, _ := detectOpenAICyberPolicy(payload); hit {
		return false
	}
	reason, _ := classifyOpenAIWSErrorEventFromRaw(err.Code, err.Type, err.Message)
	if reason == "previous_response_not_found" || reason == openAIWSFallbackReasonInvalidEncryptedContent {
		return false
	}
	code := strings.ToLower(strings.TrimSpace(err.Code))
	typ := strings.ToLower(strings.TrimSpace(err.Type))
	return openAIUpstreamParameterErrorCode(code) || strings.Contains(typ, "invalid_request") || typ == "invalid_json_schema"
}

// performOpenAIWSGeneratePrewarm 在 WSv2 下执行可选的 generate=false 预热。
// 仅限网关管理的 HTTP→WS 转换；原生客户端拥有自己的预热生命周期。
// 返回预热结果供增量链锚定（未执行或失败时 result 为 nil）。
func (s *OpenAIGatewayService) performOpenAIWSGeneratePrewarm(
	ctx context.Context,
	c *gin.Context,
	lease *openAIWSConnLease,
	decision OpenAIWSProtocolDecision,
	payload map[string]any,
	previousResponseID string,
	reqBody map[string]any,
	bodyRaw []byte,
	account *Account,
	stateStore OpenAIWSStateStore,
	groupID int64,
	trial *responsesStatelessCacheAttempt,
) (*openAIWSPrewarmResult, error) {
	if s == nil {
		return nil, nil
	}
	if lease == nil || account == nil {
		logOpenAIWSModeInfo("prewarm_skip reason=invalid_state has_lease=%v has_account=%v", lease != nil, account != nil)
		return nil, nil
	}
	connID := strings.TrimSpace(lease.ConnID())
	if !s.shouldPrewarmOpenAIWS(c, account, payload) {
		return nil, nil
	}
	if decision.Transport != OpenAIUpstreamTransportResponsesWebsocketV2 {
		logOpenAIWSModeInfo(
			"prewarm_skip account_id=%d conn_id=%s reason=transport_not_v2 transport=%s",
			account.ID,
			connID,
			normalizeOpenAIWSLogValue(string(decision.Transport)),
		)
		return nil, nil
	}
	if strings.TrimSpace(previousResponseID) != "" {
		logOpenAIWSModeInfo(
			"prewarm_skip account_id=%d conn_id=%s reason=has_previous_response_id previous_response_id=%s",
			account.ID,
			connID,
			truncateOpenAIWSLogValue(previousResponseID, openAIWSIDValueMaxLen),
		)
		return nil, nil
	}
	if lease.IsPrewarmed() || lease.Reused() {
		logOpenAIWSModeInfo("prewarm_skip account_id=%d conn_id=%s reason=already_prewarmed", account.ID, connID)
		return nil, nil
	}
	if !s.openAIWSSessionPrewarmPending(resolveOpenAIWSSessionScope(c, account, bodyRaw)) {
		return nil, nil
	}
	// 官方 Codex 客户端在新连接上无条件发送 generate=false 预热帧（包含完整
	// 工具声明），不在 tools/tool_choice 处设门槛；previous_response_id 锚定的
	// 续链请求仍跳过预热（上方 gate），避免预热帧携带上游不认的锚点。
	prewarmStart := time.Now()
	logOpenAIWSModeInfo("prewarm_start account_id=%d conn_id=%s", account.ID, connID)

	prewarmPayload := make(map[string]any, len(payload)+1)
	for k, v := range payload {
		prewarmPayload[k] = v
	}
	// client_metadata 是嵌套 map：浅拷贝会在 applyCodexWireLaneMetadata("prewarm")
	// 时把 prewarm 画像写回业务 payload 的同一 map。克隆后再改。
	if cm, ok := prewarmPayload["client_metadata"].(map[string]any); ok {
		cloned := make(map[string]any, len(cm)+1)
		for k, v := range cm {
			cloned[k] = v
		}
		prewarmPayload["client_metadata"] = cloned
	}
	// Startup and cold restore use the base prompt. Keep the actual history
	// for the first sampling request. Native client prewarm is forwarded as-is.
	prewarmPayload["input"] = []any{}
	prewarmPayload["generate"] = false
	// 官方 prewarm 画像：request_kind=prewarm、turn_id 空串、无 turn 专属键。
	if account.UsesOpenAICodexProtocol() && s.isOpenAIWSExactFidelityEnabled() {
		standardResponses := openAIResponsesMustUseStandard(account, openAIWSPayloadString(payload, "model"), bodyRaw)
		s.applyCodexWireLaneMetadata(prewarmPayload, nil, account, "prewarm", standardResponses)
	}
	// 预热帧的 input 就是将要发送的逻辑项——记录下来作为增量链 baseline。
	prewarmSentItems := openAIWSDeltaWireItems(bodyRaw, prewarmPayload["input"])
	prewarmPayloadJSON := payloadAsJSONBytes(prewarmPayload)
	var prewarmFrame []byte
	if account.UsesOpenAICodexProtocol() && s.isOpenAIWSExactFidelityEnabled() {
		if encoded, marshalErr := marshalCodexWSCreateFrame(bodyRaw, prewarmPayload, s.codexMapOrderJitterEnabled()); marshalErr == nil {
			prewarmFrame = encoded
		}
	}

	if s.shouldPreflightOpenAIHTTPToWS(c, account, reqBody) {
		if len(prewarmFrame) == 0 {
			var err error
			prewarmFrame, err = s.marshalOpenAIWSOutgoingFrame(bodyRaw, prewarmPayload, account)
			if err != nil {
				return nil, err
			}
		}
		if err := s.checkOpenAIWSOutgoingFrameSize(account, prewarmFrame); err != nil {
			return nil, err
		}
	}
	if !s.beginOpenAIWSSessionPrewarm(resolveOpenAIWSSessionScope(c, account, bodyRaw)) {
		return nil, nil
	}
	// Both arms passed the same fresh-lease, frame-size and reservation gates.
	// A skipped prewarm has no response ID. The caller writes its full input.
	if trial != nil && trial.arm != "control_prewarm" {
		trial.skipped = true
		return nil, nil
	}

	var prewarmWriteErr error
	if len(prewarmFrame) > 0 {
		prewarmWriteErr = lease.WriteJSONWithContextTimeout(ctx, json.RawMessage(prewarmFrame), s.openAIWSWriteTimeout())
	} else {
		prewarmWriteErr = lease.WriteJSONWithContextTimeout(ctx, prewarmPayload, s.openAIWSWriteTimeout())
	}
	if prewarmWriteErr != nil {
		lease.MarkBroken()
		logOpenAIWSModeInfo(
			"prewarm_write_fail account_id=%d conn_id=%s cause=%s",
			account.ID,
			connID,
			truncateOpenAIWSLogValue(prewarmWriteErr.Error(), openAIWSLogValueMaxLen),
		)
		return nil, wrapOpenAIWSFallback("prewarm_write", prewarmWriteErr)
	}
	if trial != nil {
		c.Set(responsesStatelessCacheActionKey, "prewarm_written")
	}
	logOpenAIWSModeInfo("prewarm_write_sent account_id=%d conn_id=%s payload_bytes=%d", account.ID, connID, len(prewarmPayloadJSON))

	result := &openAIWSPrewarmResult{SentItems: prewarmSentItems}
	var prewarmOutput openAIWSContinuationOutputCollector
	prewarmEventCount := 0
	prewarmTerminalCount := 0
	var pendingParameterError []byte
	var pendingJSONDocuments [][]byte
	var observedUsage OpenAIUsage
	var prewarmReplayGuard openAIResponseReplayGuard
	var pendingCtx context.Context
	for {
		readCtx := ctx
		if pendingCtx != nil {
			readCtx = pendingCtx
		}
		var message []byte
		var readErr error
		if len(pendingJSONDocuments) > 0 {
			message, pendingJSONDocuments = pendingJSONDocuments[0], pendingJSONDocuments[1:]
		} else {
			message, readErr = lease.ReadMessageWithContextTimeout(readCtx, s.openAIWSReadTimeout())
			if readErr == nil {
				// A single WS message can contain both a bare error and its
				// metered terminal. Apply the same bounded split as a normal turn.
				if documents, repaired := splitOpenAIConcatenatedJSONDocuments(message); repaired {
					message, pendingJSONDocuments = documents[0], documents[1:]
				}
			}
		}
		if readErr != nil && len(pendingParameterError) > 0 {
			lease.MarkBroken()
			markOpenAICyberPolicyEvent(c, pendingParameterError, http.StatusSwitchingProtocols, &observedUsage)
			return nil, &openAIWSPrewarmTerminalError{payload: pendingParameterError, usage: observedUsage, responseID: result.ResponseID, cause: ctx.Err()}
		}
		if readErr != nil {
			lease.MarkBroken()
			closeStatus, closeReason := summarizeOpenAIWSReadCloseError(readErr)
			logOpenAIWSModeInfo(
				"prewarm_read_fail account_id=%d conn_id=%s close_status=%s close_reason=%s cause=%s events=%d",
				account.ID,
				connID,
				closeStatus,
				closeReason,
				truncateOpenAIWSLogValue(readErr.Error(), openAIWSLogValueMaxLen),
				prewarmEventCount,
			)
			return nil, wrapOpenAIWSFallback("prewarm_"+classifyOpenAIWSReadFallbackReason(readErr), readErr)
		}

		eventType, eventResponseID, _ := parseOpenAIWSEventEnvelope(message)
		if eventType == "" {
			continue
		}
		prewarmEventCount++
		if result.ResponseID == "" && eventResponseID != "" {
			result.ResponseID = eventResponseID
		}
		prewarmOutput.observe(message, eventType)

		prewarmReplayGuard.Observe(message, eventType)
		if openAIWSMessageShouldParseUsage(eventType, message) {
			parseOpenAIWSResponseUsageFromCompletedEvent(message, &observedUsage)
		}
		knownParameter := (eventType == "error" || eventType == "response.failed") &&
			(openAIMissingReasoningItemID(message) != "" || openAIWSKnownParameterError(message) || isOpenAIRequestScopedModelError(http.StatusBadRequest, message))
		if eventType == "error" && (knownParameter || len(pendingParameterError) > 0) {
			// Once settlement starts, later bare errors are not an invitation to
			// replay. Read their authoritative terminal and retain its actual usage.
			if pendingCtx == nil {
				// One deadline covers all error frames for this prewarm.
				var pendingCancel context.CancelFunc
				pendingCtx, pendingCancel = context.WithTimeout(ctx, min(openAIWSErrorSettlementTimeout, s.openAIWSReadTimeout()))
				defer pendingCancel()
			}
			if openAIMissingReasoningItemID(pendingParameterError) == "" {
				pendingParameterError = append(pendingParameterError[:0], message...)
			}
			// Only the selected terminal/EOF error owns settlement. A later
			// failure can supersede an intermediate bare cyber-policy event.
			continue
		}
		terminalStatus := gjson.GetBytes(message, "response.status").String()
		successfulTerminal := (eventType == "response.completed" || eventType == "response.done") && result.ResponseID != "" &&
			(terminalStatus == "" || terminalStatus == "completed") &&
			gjson.GetBytes(message, "response.error").Type != gjson.JSON && gjson.GetBytes(message, "error").Type != gjson.JSON
		if knownParameter || (len(pendingParameterError) > 0 && isOpenAIWSTerminalEvent(eventType) && !successfulTerminal) {
			lease.MarkBroken()
			markOpenAICyberPolicyEvent(c, message, http.StatusSwitchingProtocols, &observedUsage)
			if openAIMissingReasoningItemID(pendingParameterError) != "" &&
				(openAIWSSparseMissingReasoningFailure(eventType, message) || openAIMissingReasoningItemID(message) != "") {
				message = openAIWSMissingReasoningDiagnosis(pendingParameterError, message)
			}
			return nil, &openAIWSPrewarmTerminalError{payload: append([]byte(nil), message...), usage: observedUsage, responseID: result.ResponseID}
		}
		if isOpenAIWSTerminalEvent(eventType) {
			pendingParameterError = nil
		}

		if prewarmEventCount <= openAIWSPrewarmEventLogHead || eventType == "error" || isOpenAIWSTerminalEvent(eventType) {
			logOpenAIWSModeInfo(
				"prewarm_event account_id=%d conn_id=%s idx=%d type=%s bytes=%d",
				account.ID,
				connID,
				prewarmEventCount,
				truncateOpenAIWSLogValue(eventType, openAIWSLogValueMaxLen),
				len(message),
			)
		}

		if eventType == "error" {
			errCodeRaw, errTypeRaw, errMsgRaw := parseOpenAIWSErrorEventFields(message)
			prewarmModel, _ := reqBody["model"].(string)
			s.persistOpenAIWSRateLimitSignal(ctx, account, lease.HandshakeHeaders(), message, errCodeRaw, errTypeRaw, errMsgRaw, prewarmModel)
			errMsg := strings.TrimSpace(errMsgRaw)
			if errMsg == "" {
				errMsg = "OpenAI websocket prewarm error"
			}
			fallbackReason, canFallback := classifyOpenAIWSErrorEventFromRaw(errCodeRaw, errTypeRaw, errMsgRaw)
			errCode, errType, errMessage := summarizeOpenAIWSErrorEventFieldsFromRaw(errCodeRaw, errTypeRaw, errMsgRaw)
			logOpenAIWSModeInfo(
				"prewarm_error_event account_id=%d conn_id=%s idx=%d fallback_reason=%s can_fallback=%v err_code=%s err_type=%s err_message=%s",
				account.ID,
				connID,
				prewarmEventCount,
				truncateOpenAIWSLogValue(fallbackReason, openAIWSLogValueMaxLen),
				canFallback,
				errCode,
				errType,
				errMessage,
			)
			lease.MarkBroken()
			if isOpenAIWSRateLimitError(errCodeRaw, errTypeRaw, errMsgRaw) {
				if prewarmReplayGuard.progressed || openAIUsageHasTokens(&observedUsage) {
					return nil, &openAIWSPrewarmTerminalError{payload: message, usage: observedUsage, responseID: result.ResponseID}
				}
				s.recordOpenAIStreamUpstreamError(c, account, false, "", "failover", message, errMsg)
				return nil, s.newOpenAIWSRateLimitFailoverError(account, nil, message, errMsg)
			}
			if status := openAIWSErrorHTTPStatusFromRaw(errCodeRaw, errTypeRaw); status == http.StatusUnauthorized || status == http.StatusForbidden {
				s.handleOpenAIWSFailureAccountSideEffects(ctx, account, prewarmModel, lease.HandshakeHeaders(), message)
				return nil, wrapOpenAIWSFallback("prewarm_auth_failed", errors.New(errMsg))
			}
			if canFallback {
				return nil, wrapOpenAIWSEventFallback("prewarm_"+fallbackReason, errors.New(errMsg), message)
			}
			return nil, wrapOpenAIWSFallback("prewarm_policy_violation", errors.New(errMsg))
		}

		if isOpenAIWSTerminalEvent(eventType) {
			status := gjson.GetBytes(message, "response.status").String()
			if (eventType != "response.completed" && eventType != "response.done") || result.ResponseID == "" ||
				(status != "" && status != "completed") || gjson.GetBytes(message, "response.error").Type == gjson.JSON || gjson.GetBytes(message, "error").Type == gjson.JSON {
				lease.MarkBroken()
				s.handleOpenAIWSFailureAccountSideEffects(ctx, account, openAIWSPayloadString(payload, "model"), lease.HandshakeHeaders(), message)
				status := openAIStreamFailureStatus(message, extractOpenAISSEErrorMessage(message))
				if status == http.StatusTooManyRequests {
					if prewarmReplayGuard.progressed || openAIUsageHasTokens(&observedUsage) {
						return nil, &openAIWSPrewarmTerminalError{payload: message, usage: observedUsage, responseID: result.ResponseID}
					}
					s.recordOpenAIStreamUpstreamError(c, account, false, "", "failover", message, "prewarm rate limited")
					return nil, s.newOpenAIWSRateLimitFailoverError(account, nil, message, "prewarm rate limited")
				}
				if status == http.StatusUnauthorized || status == http.StatusForbidden {
					return nil, wrapOpenAIWSFallback("prewarm_auth_failed", errors.New("prewarm authentication failed"))
				}
				if status == http.StatusBadRequest {
					return nil, wrapOpenAIWSFallback("prewarm_policy_violation", errors.New("prewarm request rejected"))
				}
				return nil, wrapOpenAIWSEventFallback("prewarm_error_event", errors.New("prewarm did not complete successfully"), message)
			}
			output := gjson.GetBytes(message, "response.output")
			if !output.Exists() && len(prewarmOutput.items) == 0 {
				output = gjson.Parse("[]") // generate=false can complete without an output field.
			}
			items, valid := prewarmOutput.finish(output)
			result.OutputValid = valid
			if valid {
				for _, item := range items {
					result.OutputHashes = append(result.OutputHashes, hex.EncodeToString(item.digest[:]))
				}
			}
			if finalID := gjson.GetBytes(message, "response.id").String(); finalID != "" {
				result.ResponseID = finalID
			}
			prewarmTerminalCount++
			break
		}
	}

	lease.MarkPrewarmed()
	if result.ResponseID != "" && stateStore != nil {
		ttl := s.openAIWSResponseStickyTTL()
		s.bindOpenAIResponseAuthOwner(ctx, c, account, result.ResponseID)
		logOpenAIWSBindResponseAccountWarn(groupID, account.ID, result.ResponseID, stateStore.BindResponseAccount(ctx, groupID, result.ResponseID, account.ID, ttl))
		stateStore.BindResponseConn(result.ResponseID, lease.ConnID(), ttl)
	}
	logOpenAIWSModeInfo(
		"prewarm_done account_id=%d conn_id=%s response_id=%s events=%d terminal_events=%d duration_ms=%d",
		account.ID,
		connID,
		truncateOpenAIWSLogValue(result.ResponseID, openAIWSIDValueMaxLen),
		prewarmEventCount,
		prewarmTerminalCount,
		time.Since(prewarmStart).Milliseconds(),
	)
	return result, nil
}

func payloadAsJSON(payload map[string]any) string {
	return string(payloadAsJSONBytes(payload))
}

func payloadAsJSONBytes(payload map[string]any) []byte {
	if len(payload) == 0 {
		return []byte("{}")
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return []byte("{}")
	}
	return body
}

func isOpenAIWSTerminalEvent(eventType string) bool {
	switch strings.TrimSpace(eventType) {
	case "response.completed", "response.done", "response.failed", "response.incomplete", "response.cancelled", "response.canceled":
		return true
	default:
		return false
	}
}

func normalizeOpenAIWSTerminalEvent(eventType string) string {
	switch strings.TrimSpace(eventType) {
	case "response.completed":
		return "response.completed"
	case "response.done":
		return "response.done"
	case "response.failed":
		return "response.failed"
	case "response.incomplete":
		return "response.incomplete"
	case "response.cancelled", "response.canceled":
		return "response.cancelled"
	default:
		return ""
	}
}

// markOpenAIWSClientVisibleFailure records only terminal/error protocol events
// that were delivered to the client. Callers invoke it only after any hidden
// failover/recovery decision and a successful downstream write.
func markOpenAIWSClientVisibleFailure(c *gin.Context, eventType string, payload []byte) {
	eventType = strings.TrimSpace(eventType)
	if eventType != "error" && eventType != "response.failed" {
		return
	}
	code, errType, message := parseOpenAIWSErrorEventFields(payload)
	status := openAIStreamFailureStatus(payload, message)
	if isOpenAIRequestScopedModelError(status, payload) {
		MarkOpenAIRequestModelRejection(c)
	}
	if isOpenAIModelUnavailableTerminalEvent(payload) {
		code, errType, message, status = "model_not_found", "invalid_request_error", OpenAIModelUnavailableClientMessage, http.StatusBadRequest
	}

	if errType == "" {
		errType = "upstream_error"
		if status == http.StatusBadRequest {
			errType = "invalid_request_error"
		}
	}
	if code == "" {
		code = strings.ReplaceAll(eventType, ".", "_")
	}
	if message == "" {
		message = "upstream websocket request failed"
	}
	MarkOpsStreamFailure(c, errType, code, message, status)
}

func openAIWSPayloadTransientStatus(payload []byte) int {
	if len(payload) == 0 {
		return 0
	}
	status := int(gjson.GetBytes(payload, "response.error.status_code").Int())
	if status == 0 {
		status = int(gjson.GetBytes(payload, "response.error.status").Int())
	}
	if status == 0 {
		status = int(gjson.GetBytes(payload, "error.status_code").Int())
	}
	if status == 0 {
		status = int(gjson.GetBytes(payload, "error.status").Int())
	}
	if shouldCooldownOpenAITransientUpstreamError(status, payload) {
		return status
	}
	if status != 0 {
		return 0
	}
	code := strings.ToLower(strings.TrimSpace(gjson.GetBytes(payload, "response.error.code").String()))
	errType := strings.ToLower(strings.TrimSpace(gjson.GetBytes(payload, "response.error.type").String()))
	if code == "" {
		code = strings.ToLower(strings.TrimSpace(gjson.GetBytes(payload, "error.code").String()))
	}
	if errType == "" {
		errType = strings.ToLower(strings.TrimSpace(gjson.GetBytes(payload, "error.type").String()))
	}
	switch {
	case code == "server_is_overloaded", code == "slow_down":
		return http.StatusServiceUnavailable
	case strings.Contains(code, "server_error"),
		strings.Contains(code, "server_err"),
		strings.Contains(code, "internal_error"),
		strings.Contains(code, "upstream_error"),
		strings.Contains(errType, "server_error"),
		strings.Contains(errType, "server_err"),
		strings.Contains(errType, "internal_error"),
		strings.Contains(errType, "upstream_error"):
		return http.StatusInternalServerError
	default:
		return 0
	}
}

// openAIWSErrorEventPolicySignal maps a WS error event onto the HTTP status and
// body that the account error policy (temp-unschedulable rules) evaluates.
// Server errors become a normalized 502 so WS failures share the HTTP policy.
func openAIWSErrorEventPolicySignal(payload []byte) (int, []byte) {
	message := extractOpenAISSEErrorMessage(payload)
	rawStatus := openAIWSPayloadTransientStatus(payload)
	if isOpenAIUpstreamCapacityShedEvent(payload) {
		return http.StatusServiceUnavailable, payload
	}
	code, errType, rawMessage := parseOpenAIWSErrorEventFields(payload)
	serverError := strings.Contains(strings.ToLower(code), "server_err") ||
		strings.Contains(strings.ToLower(errType), "server_err") ||
		isOpenAITransientProcessingError(http.StatusBadRequest, rawMessage, payload)
	if !serverError && rawStatus == 0 {
		return 0, payload
	}
	if rawStatus != 0 && rawStatus != http.StatusInternalServerError {
		return rawStatus, payload
	}
	normalized, err := json.Marshal(map[string]any{
		"error": map[string]any{
			"code":             "server_error",
			"type":             "upstream_error",
			"message":          "Upstream request failed",
			"upstream_message": strings.TrimSpace(firstNonEmpty(rawMessage, message)),
		},
	})
	if err != nil {
		return http.StatusBadGateway, payload
	}
	return http.StatusBadGateway, normalized
}

func (s *OpenAIGatewayService) handleOpenAIWSTerminalTransientFailure(ctx context.Context, account *Account, canonicalModel string, headers http.Header, payload []byte) string {
	eventType, _, _ := parseOpenAIWSEventEnvelope(payload)
	terminalEvent := normalizeOpenAIWSTerminalEvent(eventType)
	if terminalEvent != "response.failed" {
		return terminalEvent
	}
	s.handleOpenAIWSFailureAccountSideEffects(ctx, account, canonicalModel, headers, payload)
	return terminalEvent
}

func (s *OpenAIGatewayService) handleOpenAIWSErrorEventTransientFailure(ctx context.Context, account *Account, canonicalModel string, headers http.Header, payload []byte) {
	eventType, _, _ := parseOpenAIWSEventEnvelope(payload)
	if eventType != "error" {
		return
	}
	status, policyBody := openAIWSErrorEventPolicySignal(payload)
	if status == 0 {
		return
	}
	if status == http.StatusTooManyRequests {
		headers = openAIWSSemantic429Headers(account, canonicalModel, headers)
	}
	s.handleOpenAIAccountUpstreamError(ctx, account, status, headers, policyBody, canonicalModel)
}

// handleOpenAIWSFailureAccountSideEffects applies both structured credential
// failures and transient failures. Its return value lets stream callers avoid
// applying the same transition twice for an error/response.failed pair.
func (s *OpenAIGatewayService) handleOpenAIWSFailureAccountSideEffects(ctx context.Context, account *Account, canonicalModel string, headers http.Header, payload []byte) bool {
	message := extractOpenAISSEErrorMessage(payload)
	status := openAIStreamFailureStatus(payload, message)
	if isOpenAIRequestScopedModelError(status, payload) {
		return false
	}
	switch status {
	case http.StatusUnauthorized, http.StatusTooManyRequests, 529:
		s.handleOpenAIStreamTerminalAccountSideEffects(nil, account, payload, message, headers, canonicalModel)
		return true
	case http.StatusForbidden:
		if !openAIStream403AccountFailure(payload, message) {
			return false
		}
		s.handleOpenAIStreamTerminalAccountSideEffects(nil, account, payload, message, headers, canonicalModel)
		return true
	}

	status = openAIWSPayloadTransientStatus(payload)
	if status == 0 {
		return false
	}
	s.handleOpenAIAccountUpstreamError(ctx, account, status, headers, payload, canonicalModel)
	return true
}

func (s *OpenAIGatewayService) handleOpenAIWSDialTransientFailure(ctx context.Context, account *Account, canonicalModel string, err error) {
	var dialErr *openAIWSDialError
	if !errors.As(err, &dialErr) || dialErr == nil || !shouldCooldownOpenAITransientUpstreamError(dialErr.StatusCode, dialErr.ResponseBody) {
		return
	}
	s.handleOpenAIAccountUpstreamError(ctx, account, dialErr.StatusCode, dialErr.ResponseHeaders, dialErr.ResponseBody, canonicalModel)
}

func isOpenAIWSTokenEvent(eventType string) bool {
	eventType = strings.TrimSpace(eventType)
	if eventType == "" {
		return false
	}
	switch eventType {
	case "response.created", "response.in_progress", "response.output_item.added", "response.output_item.done":
		return false
	}
	if strings.Contains(eventType, ".delta") {
		return true
	}
	if strings.HasPrefix(eventType, "response.output_text") {
		return true
	}
	if strings.HasPrefix(eventType, "response.output") {
		return true
	}
	// 终止事件（response.completed/done/failed/...）由 isOpenAIWSTerminalEvent 单独处理。
	// 不能把它们当作 token event，否则当上游没有可识别的 delta 时，
	// firstTokenMs 会被填到终止时刻，等于把"总耗时"误报为"首 token 延迟"。
	return false
}

func replaceOpenAIWSMessageModel(message []byte, fromModel, toModel string) []byte {
	if len(message) == 0 {
		return message
	}
	if strings.TrimSpace(fromModel) == "" || strings.TrimSpace(toModel) == "" || fromModel == toModel {
		return message
	}
	if !bytes.Contains(message, []byte(`"model"`)) || !bytes.Contains(message, []byte(fromModel)) {
		return message
	}
	modelValues := gjson.GetManyBytes(message, "model", "response.model")
	replaceModel := modelValues[0].Exists() && modelValues[0].Str == fromModel
	replaceResponseModel := modelValues[1].Exists() && modelValues[1].Str == fromModel
	if !replaceModel && !replaceResponseModel {
		return message
	}
	updated := message
	if replaceModel {
		if next, err := sjson.SetBytes(updated, "model", toModel); err == nil {
			updated = next
		}
	}
	if replaceResponseModel {
		if next, err := sjson.SetBytes(updated, "response.model", toModel); err == nil {
			updated = next
		}
	}
	return updated
}

func populateOpenAIUsageFromResponseJSON(body []byte, usage *OpenAIUsage) {
	if usage == nil || len(body) == 0 {
		return
	}
	if parsed, ok := extractOpenAIUsageFromJSONBytes(body); ok {
		*usage = parsed
	}
}

func getOpenAIGroupIDFromContext(c *gin.Context) int64 {
	if c == nil {
		return 0
	}
	value, exists := c.Get("api_key")
	if !exists {
		return 0
	}
	apiKey, ok := value.(*APIKey)
	if !ok || apiKey == nil || apiKey.GroupID == nil {
		return 0
	}
	return *apiKey.GroupID
}

// SelectAccountByPreviousResponseID 按 previous_response_id 命中账号粘连。
// 未命中或账号不可用时返回 (nil, nil)，由调用方继续走常规调度。
func (s *OpenAIGatewayService) SelectAccountByPreviousResponseID(
	ctx context.Context,
	groupID *int64,
	previousResponseID string,
	requestedModel string,
	excludedIDs map[int64]struct{},
	requireCompact bool,
) (*AccountSelectionResult, error) {
	// 分组利润控制：公共入口装门，保证不经 selectAccountWithScheduler
	// 的调用方也无法绕过利润准入（scheduler 内部路径已在唯一调度入口装门）。
	ctx = s.withOpenAIProfitControlGate(ctx, groupID)
	return s.selectAccountByPreviousResponseIDForCapability(ctx, groupID, previousResponseID, requestedModel, excludedIDs, "", requireCompact)
}

func (s *OpenAIGatewayService) selectAccountByPreviousResponseIDForCapability(
	ctx context.Context,
	groupID *int64,
	previousResponseID string,
	requestedModel string,
	excludedIDs map[int64]struct{},
	requiredCapability OpenAIEndpointCapability,
	requireCompact bool,
) (*AccountSelectionResult, error) {
	if s == nil {
		return nil, nil
	}
	accountID, account, responseID, store := s.resolveAccountByPreviousResponseIDForCapability(ctx, groupID, previousResponseID, requestedModel, excludedIDs, requiredCapability, requireCompact)
	if accountID <= 0 || account == nil || store == nil {
		return nil, nil
	}

	result, acquireErr := s.tryAcquireAccountSlot(ctx, accountID, account.Concurrency)
	if acquireErr == nil && result.Acquired {
		logOpenAIWSBindResponseAccountWarn(
			derefGroupID(groupID),
			accountID,
			responseID,
			store.BindResponseAccount(ctx, derefGroupID(groupID), responseID, accountID, s.openAIWSResponseStickyTTL()),
		)
		return attachSelectionProfitGate(ctx, &AccountSelectionResult{
			Account:     account,
			Acquired:    true,
			ReleaseFunc: result.ReleaseFunc,
		}), nil
	}

	cfg := s.schedulingConfig()
	if s.concurrencyService != nil {
		return attachSelectionProfitGate(ctx, &AccountSelectionResult{
			Account: account,
			WaitPlan: &AccountWaitPlan{
				AccountID:      accountID,
				MaxConcurrency: account.Concurrency,
				Timeout:        cfg.StickySessionWaitTimeout,
				MaxWaiting:     cfg.StickySessionMaxWaiting,
			},
		}), nil
	}
	return nil, nil
}

func (s *OpenAIGatewayService) ResolveAccountIDByPreviousResponseIDForScheduler(
	ctx context.Context,
	groupID *int64,
	previousResponseID string,
	requestedModel string,
	excludedIDs map[int64]struct{},
	requiredCapability OpenAIEndpointCapability,
	requireCompact bool,
) int64 {
	accountID, _, _, _ := s.resolveAccountByPreviousResponseIDForCapability(ctx, groupID, previousResponseID, requestedModel, excludedIDs, requiredCapability, requireCompact)
	return accountID
}

// openAICompositePoolHTTPResponsesOwner 报告账号是否可作为 composite account_pool
// 请求的 native HTTP Responses previous_response_id 归属账号。判定口径（已核对
// 实际方法而非名称推论）：池上下文 + OpenAI 兼容族（IsOpenAICompatible = 7 族
// 全集 openai/grok/kimi/zhipu/deepseek/minimax/opencode_go，含 grok——
// IsMultiProtocolAPIKeyProvider 不含 grok，不可用）+ APIKey 类型。
// 这些平台的 HTTP Responses 归属本就经 bindHTTPResponseAccount 写入同一 store；
// 本次请求池外成员与 OpenAI 平台同权——resolve 放行、由 scheduler.Select 的池
// 成员/claims/组复检拒绝并保留绑定，避免绑定仅因非 OpenAI 被误删。
// OAuth/SetupToken 续链状态属 WSv2 session，不在此列；WS 入口不写 active pool
// ctx、单平台无池，范围天然受限。required capability 等门在后续原位校验。
func openAICompositePoolHTTPResponsesOwner(ctx context.Context, account *Account) bool {
	return openAICompositePoolActive(ctx) && account != nil &&
		account.Type == AccountTypeAPIKey && account.IsOpenAICompatible()
}

func (s *OpenAIGatewayService) resolveAccountByPreviousResponseIDForCapability(
	ctx context.Context,
	groupID *int64,
	previousResponseID string,
	requestedModel string,
	excludedIDs map[int64]struct{},
	requiredCapability OpenAIEndpointCapability,
	requireCompact bool,
) (int64, *Account, string, OpenAIWSStateStore) {
	if s == nil {
		return 0, nil, "", nil
	}
	responseID := strings.TrimSpace(previousResponseID)
	if responseID == "" {
		return 0, nil, "", nil
	}
	store := s.getOpenAIWSStateStore()
	if store == nil {
		return 0, nil, "", nil
	}

	accountID, err := store.GetResponseAccount(ctx, derefGroupID(groupID), responseID)
	if err != nil || accountID <= 0 {
		return 0, nil, "", nil
	}
	if excludedIDs != nil {
		if _, excluded := excludedIDs[accountID]; excluded {
			return 0, nil, "", nil
		}
	}

	// composite 账号池要求续链必须命中归属账号（handler 池守卫），删除绑定即永久断链：
	// 池上下文中只在归属账号永久不可用时删除（previousResponseOwnerPermanentlyUnusable），
	// 限流、过载、临时不可调度、运行时熔断、调度阈值门等瞬态与配额暂停、利润否决同语义，
	// 只跳过本次复用、保留绑定。非池请求保持原语义：瞬态即删除，会话改锚到新账号。
	keepOnTransient := openAICompositePoolActive(ctx)
	dropTransient := func() {
		if !keepOnTransient {
			_ = store.DeleteResponseAccount(ctx, derefGroupID(groupID), responseID)
		}
	}
	account, err := s.getSchedulableAccount(ctx, accountID)
	if errors.Is(err, ErrAccountNotFound) {
		_ = store.DeleteResponseAccount(ctx, derefGroupID(groupID), responseID)
		return 0, nil, "", nil
	}
	if err != nil || account == nil {
		dropTransient()
		return 0, nil, "", nil
	}
	if s.cfg.SimpleModeGroupIsolationEnabled() && !account.matchesSchedulingGroup(groupID) {
		_ = store.DeleteResponseAccount(ctx, derefGroupID(groupID), responseID)
		return 0, nil, "", nil
	}
	// OAuth/SetupToken continuation state lives on the WSv2 session and cannot
	// survive an HTTP fallback. Official API-key Responses HTTP requests are
	// different: previous_response_id is supported by the provider and scoped to
	// the selected key/project, so the response-id binding must retain that key.
	// composite account_pool 例外：池上下文中的 CN/OpenCode APIKey 账号经
	// bindHTTPResponseAccount 持有同 key 的真实 HTTP 归属，与 OpenAI APIKey 同权。
	if !openAICompositePoolHTTPResponsesOwner(ctx, account) && !account.IsOpenAIApiKey() &&
		s.getOpenAIWSProtocolResolver().Resolve(account).Transport != OpenAIUpstreamTransportResponsesWebsocketV2 {
		return 0, nil, "", nil
	}
	if previousResponseOwnerPermanentlyUnusable(ctx, account) {
		_ = store.DeleteResponseAccount(ctx, derefGroupID(groupID), responseID)
		return 0, nil, "", nil
	}
	// A model-specific cooldown leaves the response binding usable for
	// other models and for later requests after this window expires.
	ctx = s.withOpenAISchedulingModel(ctx, requestedModel, OpenAIUpstreamTransportAny, requiredCapability, requireCompact)
	ctx = withCompositePoolSchedulingModels(ctx, groupID, requestedModel, requireCompact, s.ResolveChannelMapping)
	if !account.IsSchedulable() {
		dropTransient()
		return 0, nil, "", nil
	}
	if account.isModelRateLimitedWithContext(ctx, requestedModel) {
		return 0, nil, "", nil
	}
	if requestedModel != "" && !openAISchedulingModelSupported(ctx, account, requestedModel, requireCompact) {
		return 0, nil, "", nil
	}
	if !account.SupportsOpenAIEndpointCapability(requiredCapability) {
		return 0, nil, "", nil
	}
	// Quota auto-pause must also gate the previous_response_id sticky path; otherwise an
	// account over its 5h/7d threshold keeps serving the same response chain even though
	// normal scheduling skips it. Pause is transient, so fall through to normal scheduling
	// without deleting the binding (the window may reset before the next turn).
	if paused, _ := shouldAutoPauseOpenAIAccountByQuota(ctx, account); paused {
		return 0, nil, "", nil
	}
	// 分组利润控制：与 quota auto-pause 同语义——利润不合格是暂时
	// 状态（上游倍率/高峰随时间变化），只跳过本次复用、落回普通调度，不删除
	// 绑定（倍率恢复后可继续按 previous_response_id 粘连）。
	if vetoed, _ := openAIProfitControlVetoReason(ctx, account); vetoed {
		return 0, nil, "", nil
	}
	if s.schedulerSnapshot != nil && s.accountRepo != nil {
		latest, latestErr := s.accountRepo.GetByID(ctx, account.ID)
		if errors.Is(latestErr, ErrAccountNotFound) {
			_ = store.DeleteResponseAccount(ctx, derefGroupID(groupID), responseID)
			return 0, nil, "", nil
		}
		if latestErr != nil || latest == nil {
			return 0, nil, "", nil
		}
		if previousResponseOwnerPermanentlyUnusable(ctx, latest) {
			_ = store.DeleteResponseAccount(ctx, derefGroupID(groupID), responseID)
			return 0, nil, "", nil
		}
		if !latest.IsSchedulable() {
			dropTransient()
			return 0, nil, "", nil
		}
		if latest.isModelRateLimitedWithContext(ctx, requestedModel) {
			return 0, nil, "", nil
		}
		if !s.openAIAccountMatchesSchedulingGroup(latest, groupID) {
			return 0, nil, "", nil
		}
		if s.openAIGroupRequiresPrivacySet(ctx, groupID) && !latest.IsPrivacySet() {
			return 0, nil, "", nil
		}
		if requestedModel != "" && !openAISchedulingModelSupported(ctx, latest, requestedModel, requireCompact) {
			return 0, nil, "", nil
		}
		if !latest.SupportsOpenAIEndpointCapability(requiredCapability) {
			return 0, nil, "", nil
		}
		if paused, _ := shouldAutoPauseOpenAIAccountByQuota(ctx, latest); paused {
			return 0, nil, "", nil
		}
		// 利润门对最新账号状态复检一次，语义同上：跳过复用、不删绑定。
		if vetoed, _ := openAIProfitControlVetoReason(ctx, latest); vetoed {
			return 0, nil, "", nil
		}
		if s.isOpenAIAccountRequestRuntimeBlockedWithContext(ctx, latest, requestedModel, requireCompact) {
			dropTransient()
			return 0, nil, "", nil
		}
		account = latest
	} else if !s.openAIAccountMatchesSchedulingGroup(account, groupID) {
		// With only one account source, the fetched account already carries
		// its memberships. An empty list means ungrouped, not unrestricted.
		return 0, nil, "", nil
	}
	if requireCompact && openAICompactSupportTier(account) == 0 {
		_ = store.DeleteResponseAccount(ctx, derefGroupID(groupID), responseID)
		return 0, nil, "", nil
	}
	return accountID, account, responseID, store
}

// previousResponseOwnerPermanentlyUnusable 报告续链归属账号是否已永久不能继续该响应链
// （停用、关闭调度、已过期、平台不符），此时删除绑定；其余不可用状态均为瞬态。
func previousResponseOwnerPermanentlyUnusable(ctx context.Context, account *Account) bool {
	if account == nil || !account.IsActive() || !account.Schedulable {
		return true
	}
	if account.AutoPauseOnExpired && account.ExpiresAt != nil && !time.Now().Before(*account.ExpiresAt) {
		return true
	}
	return !account.IsOpenAI() && !openAICompositePoolHTTPResponsesOwner(ctx, account)
}

// HasPreviousResponseBinding 报告 previous_response_id 是否仍绑定到某个账号（不校验
// 账号当前是否可用）。供 composite 池守卫区分「归属账号暂时不可用」与「无归属」。
func (s *OpenAIGatewayService) HasPreviousResponseBinding(ctx context.Context, groupID *int64, previousResponseID string) bool {
	responseID := strings.TrimSpace(previousResponseID)
	if s == nil || responseID == "" {
		return false
	}
	store := s.getOpenAIWSStateStore()
	if store == nil {
		return false
	}
	accountID, err := store.GetResponseAccount(ctx, derefGroupID(groupID), responseID)
	return err == nil && accountID > 0
}

func classifyOpenAIWSAcquireError(err error) string {
	if errors.Is(err, errOpenAIWSEdgeBackoff) {
		return openAIWSEdgeBackoffReason
	}

	if err == nil {
		return "acquire_conn"
	}
	var dialErr *openAIWSDialError
	if errors.As(err, &dialErr) {
		switch dialErr.StatusCode {
		case 426:
			return "upgrade_required"
		case 401:
			return "auth_failed"
		case 403:
			return openAIWSUpstreamForbiddenReason
		case 429:
			return "upstream_rate_limited"
		}
		if dialErr.StatusCode >= 500 {
			return "upstream_5xx"
		}
		return "dial_failed"
	}
	if errors.Is(err, errOpenAIWSConnQueueFull) {
		return "conn_queue_full"
	}
	if errors.Is(err, errOpenAIWSPreferredConnUnavailable) {
		return "preferred_conn_unavailable"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "acquire_timeout"
	}
	return "acquire_conn"
}

func isOpenAIWSRateLimitError(codeRaw, errTypeRaw, msgRaw string) bool {
	code := strings.ToLower(strings.TrimSpace(codeRaw))
	errType := strings.ToLower(strings.TrimSpace(errTypeRaw))
	msg := strings.ToLower(strings.TrimSpace(msgRaw))

	if strings.Contains(errType, "rate_limit") || strings.Contains(errType, "usage_limit") {
		return true
	}
	if strings.Contains(code, "rate_limit") || strings.Contains(code, "usage_limit") || strings.Contains(code, "insufficient_quota") {
		return true
	}
	if strings.Contains(msg, "usage limit") && strings.Contains(msg, "reached") {
		return true
	}
	if strings.Contains(msg, "rate limit") && (strings.Contains(msg, "reached") || strings.Contains(msg, "exceeded")) {
		return true
	}
	return false
}

func (s *OpenAIGatewayService) persistOpenAIWSRateLimitSignal(ctx context.Context, account *Account, headers http.Header, responseBody []byte, codeRaw, errTypeRaw, msgRaw string, canonicalModel ...string) {
	if s == nil || s.rateLimitService == nil || account == nil || account.Platform != PlatformOpenAI {
		return
	}
	if !isOpenAIWSRateLimitError(codeRaw, errTypeRaw, msgRaw) {
		return
	}
	model := firstNonEmpty(canonicalModel...)
	if model == "" {
		model = firstNonEmpty(gjson.GetBytes(responseBody, "model").String(), gjson.GetBytes(responseBody, "response.model").String())
	}
	// 非空 responseBody 表示已建立连接后收到的语义错误事件；握手响应头
	// 可能只是成功连接时的全局快照，不能用于普通模型的 429 账号级限流。
	// 实际拨号 HTTP 429 使用 nil responseBody，必须保留响应头。
	if len(responseBody) > 0 {
		headers = openAIWSSemantic429Headers(account, model, headers)
	}
	s.handleOpenAIAccountUpstreamError(ctx, account, http.StatusTooManyRequests, headers, responseBody, model)
}

func openAIWSSemantic429Headers(_ *Account, _ string, _ http.Header) http.Header {
	return nil
}

func (s *OpenAIGatewayService) newOpenAIWSRateLimitFailoverError(account *Account, headers http.Header, responseBody []byte, message string) *UpstreamFailoverError {
	classificationHeaders := headers
	if len(responseBody) > 0 {
		classificationHeaders = nil
	}
	return s.newOpenAIAccountFailoverErrorWithClassificationHeaders(
		account,
		http.StatusTooManyRequests,
		headers, classificationHeaders,
		responseBody,
		strings.TrimSpace(message),
		false,
		false,
	)
}

// openAIWSV2PreOutputAccountFailover converts a WSv2 error event that arrives
// before upstream output/usage or any client-visible byte into an account failover, matching the HTTP
// SSE, ingress WS, and WS→HTTP bridge paths. Capacity shed
// (server_is_overloaded / slow_down) and rate-limit events classify as
// non-fallback for same-account HTTP retry, so without this they were written
// straight to the client as 502 even though another account (or a delayed
// same-account retry) could serve the request.
//
// Account side effects were already applied by the caller
// (handleOpenAIWSErrorEventTransientFailure / persistOpenAIWSRateLimitSignal);
// this helper only records the attempt and builds the failover sentinel.
func (s *OpenAIGatewayService) openAIWSV2PreOutputAccountFailover(
	c *gin.Context,
	account *Account,
	headers http.Header,
	payload []byte,
	errCodeRaw, errTypeRaw, errMsgRaw string,
	replayUnsafe bool,
	clientDisconnected bool,
) *UpstreamFailoverError {
	if s == nil || account == nil || replayUnsafe || clientDisconnected {
		return nil
	}
	if c != nil && c.Writer != nil && c.Writer.Written() {
		return nil
	}
	if hit, _, _ := detectOpenAICyberPolicy(payload); hit {
		return nil
	}
	statusCode := 0
	switch {
	case isOpenAIUpstreamCapacityShedEvent(payload):
		statusCode = http.StatusServiceUnavailable
	case isOpenAIWSRateLimitError(errCodeRaw, errTypeRaw, errMsgRaw):
		statusCode = http.StatusTooManyRequests
	default:
		return nil
	}
	message := strings.TrimSpace(errMsgRaw)
	if message == "" {
		message = extractOpenAISSEErrorMessage(payload)
	}
	message = s.recordOpenAIStreamUpstreamError(c, account, false, "", "failover", payload, message)
	if statusCode == http.StatusTooManyRequests {
		return s.newOpenAIWSRateLimitFailoverError(account, headers, payload, message)
	}
	return s.newOpenAIAccountFailoverError(account, statusCode, headers, payload, message, false, false)
}

func classifyOpenAIWSErrorEventFromRaw(codeRaw, errTypeRaw, msgRaw string) (string, bool) {
	code := strings.ToLower(strings.TrimSpace(codeRaw))
	errType := strings.ToLower(strings.TrimSpace(errTypeRaw))
	msg := strings.ToLower(strings.TrimSpace(msgRaw))

	switch code {
	case "upgrade_required":
		return "upgrade_required", true
	case "websocket_not_supported", "websocket_unsupported":
		return "ws_unsupported", true
	case "websocket_connection_limit_reached":
		return "ws_connection_limit_reached", true
	case "invalid_encrypted_content":
		return "invalid_encrypted_content", true
	case "previous_response_not_found":
		return "previous_response_not_found", true
	}
	if isOpenAIWSRateLimitError(codeRaw, errTypeRaw, msgRaw) {
		return "upstream_rate_limited", false
	}
	if strings.Contains(msg, "upgrade required") || strings.Contains(msg, "status 426") {
		return "upgrade_required", true
	}
	if strings.Contains(errType, "upgrade") {
		return "upgrade_required", true
	}
	if strings.Contains(msg, "websocket") && strings.Contains(msg, "unsupported") {
		return "ws_unsupported", true
	}
	if strings.Contains(msg, "connection limit") && strings.Contains(msg, "websocket") {
		return "ws_connection_limit_reached", true
	}
	if strings.Contains(msg, "invalid_encrypted_content") ||
		(strings.Contains(msg, "encrypted content") && strings.Contains(msg, "could not be verified")) {
		return "invalid_encrypted_content", true
	}
	if strings.Contains(msg, "previous_response_not_found") ||
		(strings.Contains(msg, "previous response") && strings.Contains(msg, "not found")) {
		return "previous_response_not_found", true
	}
	if strings.Contains(errType, "server_error") || strings.Contains(errType, "server_err") ||
		strings.Contains(code, "server_error") || strings.Contains(code, "server_err") {
		return "upstream_error_event", true
	}
	return "event_error", false
}

func classifyOpenAIWSErrorEvent(message []byte) (string, bool) {
	if len(message) == 0 {
		return "event_error", false
	}
	return classifyOpenAIWSErrorEventFromRaw(parseOpenAIWSErrorEventFields(message))
}

func openAIWSErrorHTTPStatusFromRaw(codeRaw, errTypeRaw string) int {
	code := strings.ToLower(strings.TrimSpace(codeRaw))
	errType := strings.ToLower(strings.TrimSpace(errTypeRaw))
	switch {
	case strings.Contains(errType, "invalid_request"),
		errType == "invalid_json_schema",
		openAIUpstreamParameterErrorCode(code),
		isOpenAIImageGenerationUserErrorType(errType),
		strings.Contains(code, "invalid_request"),
		strings.Contains(code, "bad_request"),
		code == "invalid_encrypted_content",
		code == "previous_response_not_found":
		return http.StatusBadRequest
	case strings.Contains(errType, "authentication"),
		strings.Contains(code, "invalid_api_key"),
		strings.Contains(code, "unauthorized"):
		return http.StatusUnauthorized
	case strings.Contains(errType, "permission"),
		strings.Contains(code, "forbidden"):
		return http.StatusForbidden
	case isOpenAIWSRateLimitError(codeRaw, errTypeRaw, ""):
		return http.StatusTooManyRequests
	default:
		return http.StatusBadGateway
	}
}

func openAIWSErrorHTTPStatus(message []byte) int {
	if len(message) == 0 {
		return http.StatusBadGateway
	}
	codeRaw, errTypeRaw, _ := parseOpenAIWSErrorEventFields(message)
	return openAIWSErrorHTTPStatusFromRaw(codeRaw, errTypeRaw)
}

// 逻辑会话级 WS 禁用（官方 Codex disable_websockets 语义）见
// openai_ws_session_disable.go；旧的 fallback_cooldown_seconds 快捷冷却已被取代。
