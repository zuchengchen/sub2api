package handler

import (
	"bytes"
	"encoding/json"
	"strings"
	"sync"

	middleware2 "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"go.uber.org/zap"
)

const pendingAccountModerationContextKey = "sub2api.content_moderation.pending_account"

type pendingAccountModeration struct {
	svc    *service.ContentModerationService
	reqLog *zap.Logger
	input  service.ContentModerationCheckInput

	once     sync.Once
	decision *service.ContentModerationDecision
}

type accountModerationBlockedError struct {
	decision *service.ContentModerationDecision
}

func (e *accountModerationBlockedError) Error() string {
	if e == nil || e.decision == nil || e.decision.Message == "" {
		return "Request blocked by content policy"
	}
	return e.decision.Message
}

// Defer only the account-dependent check. The group security policy and
// pending-body limit must be enforced before selection, including async images.
func deferAccountModerationIfNeeded(c *gin.Context, reqLog *zap.Logger, svc *service.ContentModerationService, input service.ContentModerationCheckInput) bool {
	if !svc.ShouldDeferForAccountExclusion(c.Request.Context(), input) {
		return false
	}
	// The handler may release or transform the request before selecting an
	// account. Both views must retain the exact same original payload.
	input.Body = bytes.Clone(input.Body)
	input.RawRequest.Body = input.Body
	c.Set(contentModerationInputContextKey, input)
	c.Set(pendingAccountModerationContextKey, &pendingAccountModeration{
		svc: svc, reqLog: reqLog, input: input,
	})
	return true
}

// WebSocket failover replays the active turn on a newly selected account.
// Re-evaluate its policy before forwarding, without inheriting the old
// account's exemption or a decision for a different turn.
func resetWSRetryAccountModeration(
	c *gin.Context,
	reqLog *zap.Logger,
	svc *service.ContentModerationService,
	apiKey *service.APIKey,
	subject middleware2.AuthSubject,
	protocol string,
	model string,
	payload []byte,
) *service.ContentModerationDecision {
	if c == nil || c.Request == nil {
		return nil
	}
	c.Set(contentModerationWSDedupeContextKey, nil)
	c.Set(pendingAccountModerationContextKey, nil)
	if decision := checkGroupSecurityPolicy(c, currentSecurityPolicyService(), apiKey, protocol, model, payload); decision != nil && !decision.Allowed {
		return decision
	}
	if svc == nil {
		return nil
	}
	input := buildContentModerationInputForStage(c, apiKey, subject, protocol, model, payload, "subsequent_turn")
	if model = strings.TrimSpace(model); model != "" {
		input.Model = model
	}
	if decision := checkModerationInputForStage(c, reqLog, svc, input, true); decision != nil && !decision.Allowed {
		return decision
	}
	return nil
}

func checkSelectedAccountModeration(c *gin.Context, accountID int64) *service.ContentModerationDecision {
	if c == nil || c.Request == nil || accountID <= 0 {
		return nil
	}
	raw, _ := c.Get(pendingAccountModerationContextKey)
	pending, _ := raw.(*pendingAccountModeration)
	if pending == nil {
		return nil
	}
	ctx := c.Request.Context()
	input := pending.input
	input.AccountID = accountID
	c.Set(contentModerationInputContextKey, input)
	if pending.svc.IsAccountExcluded(ctx, accountID) {
		return nil
	}

	// A failover from an exempt account still needs a first check. A second
	// non-exempt attempt reuses the result for the same original input.
	pending.once.Do(func() {
		pending.decision = runContentModerationWithInput(ctx, pending.reqLog, pending.svc, input)
	})
	return pending.decision
}

func selectionReleaseFunc(selection *service.AccountSelectionResult) func() {
	if selection != nil && selection.Acquired {
		return selection.ReleaseFunc
	}
	return nil
}

func rejectSelectedAccountIfModerated(
	c *gin.Context,
	accountID int64,
	releaseFunc func(),
	writeErr func(*gin.Context, *service.ContentModerationDecision),
) bool {
	decision := checkSelectedAccountModeration(c, accountID)
	if decision == nil || decision.Allowed {
		return false
	}
	if releaseFunc != nil {
		releaseFunc()
	}
	if writeErr != nil && !writeDeferredModerationStreamError(c, decision) {
		writeErr(c, decision)
	}
	return true
}

// A queue probe can switch accounts after admission. Check the replacement
// before binding the sticky session or forwarding any bytes.
func (h *OpenAIGatewayHandler) rejectModeratedAlternative(c *gin.Context, accountID int64, release func()) bool {
	writeErr := h.openAIContentModerationError
	if input, ok := currentContentModerationInput(c); ok && input.Protocol == service.ContentModerationProtocolAnthropicMessages {
		writeErr = h.anthropicContentModerationError
	}
	return rejectSelectedAccountIfModerated(c, accountID, release, writeErr)
}

func writeDeferredModerationStreamError(c *gin.Context, decision *service.ContentModerationDecision) bool {
	if c == nil || c.Writer == nil {
		return false
	}
	// Synchronize with both keepalives before reading the response writer.
	jsonCommitted := service.StopOpenAIImagesJSONKeepaliveCommitted(c)
	sseCommitted := service.StopOpenAICompactSSEKeepaliveCommitted(c)
	if !jsonCommitted && !sseCommitted && !c.Writer.Written() {
		return false
	}
	code := contentModerationDecisionErrorCode(decision)
	message := contentModerationDecisionMessage(decision)
	errType := code
	if !decision.Blocked {
		errType = "api_error"
	}
	service.MarkOpsStreamErrorValue(c, service.OpsStreamError{
		ErrType: errType, Code: code, Message: message,
		IntendedStatus: contentModerationStatus(decision), NonStream: jsonCommitted,
	})
	payload := gin.H{"error": gin.H{"type": errType, "code": code, "message": message}}
	if jsonCommitted {
		// An image keepalive is whitespace in an unfinished JSON document.
		c.JSON(c.Writer.Status(), payload)
		return true
	}
	if inboundIsResponses(c) && writeResponsesFailedSSE(c, errType, code, message) {
		return true
	}
	if input, ok := currentContentModerationInput(c); ok && input.Protocol == service.ContentModerationProtocolAnthropicMessages {
		payload["type"] = "error"
	}
	data, _ := json.Marshal(payload)
	if _, err := c.Writer.WriteString("event: error\ndata: " + string(data) + "\n\n"); err != nil {
		_ = c.Error(err)
	}
	c.Writer.Flush()
	return true
}
