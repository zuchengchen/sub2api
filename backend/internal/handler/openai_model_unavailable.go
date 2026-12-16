package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/requestmodel"
	middleware2 "github.com/Wei-Shaw/sub2api/internal/server/middleware"

	"github.com/Wei-Shaw/sub2api/internal/service"
	coderws "github.com/coder/websocket"
	"github.com/gin-gonic/gin"
)

// This consumes a classifier hint only at the terminal boundary. Account
// selection, retry budgets and progress/cancellation guards remain upstream.
func writeOpenAIModelUnavailableExhausted(c *gin.Context, failoverErr *service.UpstreamFailoverError, streamStarted, anthropic bool) bool {
	if !service.IsOpenAIModelUnavailableFailover(failoverErr) {
		return false
	}
	if writeOpenAIModelError(c, streamStarted, anthropic, failoverErr.StatusCode, service.OpenAIModelUnavailableClientMessage) {
		failoverErr.RecordOpenAIModelUnavailableDelivery()
	}
	return true
}

func rejectedOpenAIGroupClaudeModel(apiKey *service.APIKey, candidates []string) string {
	for _, model := range candidates {
		if service.IsOpenAIGroupClaudeRequest(apiKey, model) {
			return model
		}
	}
	return ""
}

func markOpenAIGroupClaudeRejection(c *gin.Context, model string, stream bool) string {
	setOpsRequestContext(c, model, stream)
	service.MarkOpenAIRequestModelRejection(c)
	service.MarkOpsClientBusinessLimited(c, service.OpsClientBusinessLimitedReasonLocalModelConfiguration)
	middleware2.MarkIngressRejected(c, middleware2.IngressRejectModelNotAllowed)
	return service.OpenAIGroupClaudeRequestMessage(model)
}

func rejectOpenAIGroupClaudeBody(c *gin.Context, apiKey *service.APIKey, body []byte, anthropic bool) bool {
	if apiKey == nil || apiKey.Group == nil || apiKey.Group.Platform != service.PlatformOpenAI {
		return false
	}
	model := rejectedOpenAIGroupClaudeModel(apiKey, requestmodel.FromBodyCandidates("", "application/json", body))
	if model == "" {
		return false
	}
	writeOpenAIModelError(c, false, anthropic, 0, markOpenAIGroupClaudeRejection(c, model, false))
	return true
}

func rejectOpenAIGroupClaudeWS(c *gin.Context, conn *coderws.Conn, apiKey *service.APIKey, turn int, candidates []string) error {
	model := rejectedOpenAIGroupClaudeModel(apiKey, candidates)
	if model == "" {
		return nil
	}
	if turn > c.GetInt(service.OpsStreamTurnKey) {
		// CheckFrameModel runs before admission and may overlap settlement
		// of a preceding turn. Do not clear its evidence or move its cursor.
		message := service.OpenAIGroupClaudeRequestMessage(model)
		service.MarkOpsClientBusinessLimited(c, service.OpsClientBusinessLimitedReasonLocalModelConfiguration)
		middleware2.MarkIngressRejected(c, middleware2.IngressRejectModelNotAllowed)
		service.MarkOpsRejectedWSFrame(c, turn, service.OpsStreamError{RequestScoped: true, Message: message, Code: "model_not_found", ErrType: "invalid_request_error", IntendedStatus: http.StatusBadRequest})
		sendOpenAIWSModelError(c.Request.Context(), conn, message)
	} else {
		message := markOpenAIGroupClaudeRejection(c, model, true)
		writeOpenAIWSModelError(c, conn, 0, message)
	}
	return service.NewOpenAIWSClientCloseError(coderws.StatusPolicyViolation, "requested model unavailable", errOpenAIWSUnsupportedModelSwitch)
}

func (h *OpenAIGatewayHandler) writeOpenAISelectionError(c *gin.Context, cls noAccountErrorClassification, streamStarted, anthropic bool) {
	if cls.ModelNotFound && cls.Status == http.StatusBadRequest {
		writeOpenAIModelError(c, streamStarted, anthropic, 0, cls.Message)
		return
	}
	if anthropic {
		h.anthropicStreamingAwareError(c, cls.Status, cls.ErrType, cls.Message, streamStarted)
	} else {
		h.handleStreamingAwareError(c, cls.Status, cls.ErrType, cls.Message, streamStarted)
	}
}

func openAIModelErrorObject(message string) gin.H {
	return gin.H{"type": "invalid_request_error", "code": "model_not_found", "param": "model", "message": message}
}

func markOpenAIModelStreamError(c *gin.Context, message string, upstreamStatus int, nonStream bool) {
	service.MarkOpsStreamErrorValue(c, service.OpsStreamError{
		ErrType: "invalid_request_error", Code: "model_not_found", Message: message,
		IntendedStatus: http.StatusBadRequest, CountTowardsSLA: upstreamStatus > 0, RequestScoped: upstreamStatus == 0, NonStream: nonStream,
	})
}

func writeOpenAIModelError(c *gin.Context, streamStarted, anthropic bool, upstreamStatus int, message string) bool {
	if c == nil || c.Writer == nil {
		return false
	}
	if service.StopOpenAICompactSSEKeepaliveCommitted(c) {
		streamStarted = true
	}
	imagePadding := service.StopOpenAIImagesJSONKeepaliveCommitted(c)
	if c.Request != nil && c.Request.Context().Err() != nil {
		return false
	}
	if service.IsResponseCommitted(c) {
		return false
	}
	if _, recorded := service.GetOpsStreamError(c); recorded && c.Writer.Written() {
		// A service has already emitted the authoritative error. Do not append
		// another terminal or replace its root cause with exhaustion metadata.
		return false
	}
	if upstreamStatus > 0 {
		service.SetOpsUpstreamError(c, upstreamStatus, message, "")
	}
	streamStarted = streamStarted || c.Writer.Written()
	errorObject := openAIModelErrorObject(message)
	envelope := gin.H{"error": errorObject}
	if anthropic {
		envelope["type"] = "error"
	}
	body, _ := json.Marshal(envelope)
	service.MarkResponseCommitted(c)
	if imagePadding {
		markOpenAIModelStreamError(c, message, upstreamStatus, true)
		c.Data(c.Writer.Status(), "application/json; charset=utf-8", body)
		return true
	}
	if !streamStarted {
		c.Data(http.StatusBadRequest, "application/json; charset=utf-8", body)
		return true
	}

	markOpenAIModelStreamError(c, message, upstreamStatus, false)
	if !c.Writer.Written() {
		c.Header("Content-Type", "text/event-stream")
		c.Header("Cache-Control", "no-cache")
	}
	event := "error"
	if !anthropic && inboundIsResponses(c) {
		event = "response.failed"
		body, _ = json.Marshal(gin.H{
			"type": "response.failed", "sequence_number": 0,
			"response": gin.H{
				"id": synthesizeResponseID(c), "object": "response", "created_at": time.Now().Unix(),
				"model": requestModel(c), "status": "failed", "output": []any{}, "error": errorObject,
			},
		})
	}
	if _, err := fmt.Fprintf(c.Writer, "event: %s\ndata: %s\n\n", event, body); err != nil {
		_ = c.Error(err)
		return false
	}
	c.Writer.Flush()
	return true
}

// The error frame is the useful protocol response; the policy close terminates
// the session without disguising deterministic model rejection as a retryable
// transport failure. Only the actual upstream status is retained in Ops.
func closeOpenAIWSModelUnavailable(c *gin.Context, conn *coderws.Conn, failoverErr *service.UpstreamFailoverError) bool {
	if !service.IsOpenAIModelUnavailableFailover(failoverErr) {
		return false
	}
	if writeOpenAIWSModelError(c, conn, failoverErr.StatusCode, service.OpenAIModelUnavailableClientMessage) {
		failoverErr.RecordOpenAIModelUnavailableDelivery()
	}
	closeOpenAIClientWS(conn, coderws.StatusPolicyViolation, "requested model unavailable")
	return true
}

func writeOpenAIWSModelError(c *gin.Context, conn *coderws.Conn, upstreamStatus int, message string) bool {
	ctx := context.Background()
	if c != nil && c.Request != nil {
		ctx = c.Request.Context()
	}
	if ctx.Err() != nil {
		return false
	}
	alreadySent := upstreamStatus > 0 && c != nil && service.IsResponseCommitted(c)
	if c != nil {
		if previous, recorded := service.GetOpsStreamError(c); recorded {
			turnValue, _ := c.Get(service.OpsStreamTurnKey)
			turn, _ := turnValue.(int)
			alreadySent = alreadySent || previous.Turn == turn
		}
	}
	if alreadySent {
		return false
	}
	if upstreamStatus > 0 {
		service.SetOpsUpstreamError(c, upstreamStatus, message, "")
	}
	markOpenAIModelStreamError(c, message, upstreamStatus, false)
	if c != nil {
		service.MarkResponseCommitted(c)
	}
	return sendOpenAIWSModelError(ctx, conn, message)
}

func sendOpenAIWSModelError(ctx context.Context, conn *coderws.Conn, message string) bool {
	if conn == nil || ctx.Err() != nil {
		return false
	}
	payload, _ := json.Marshal(gin.H{"type": "error", "status": http.StatusBadRequest, "error": openAIModelErrorObject(message)})
	writeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	return conn.Write(writeCtx, coderws.MessageText, payload) == nil
}
