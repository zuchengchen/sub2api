package service

import (
	"context"
	"errors"
	"time"

	coderws "github.com/coder/websocket"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

// A bare error may immediately precede the authoritative terminal with usage.
// Keep only this specific rejection pending, with one fixed deadline per turn.
type openAINativeWSMissingContext struct {
	raw       []byte
	diagnosis []byte
	deadline  time.Time
	// An explicit different terminal supersedes the pending diagnosis but
	// does not make replaying this turn safe.
	seen bool
}

func (m *openAINativeWSMissingContext) observe(eventType string, payload []byte) bool {
	if eventType != "error" && eventType != "response.failed" {
		if m.raw != nil && isOpenAIWSTerminalEvent(eventType) {
			m.raw = nil
		}
		return false
	}
	if m.raw == nil {
		if openAIMissingReasoningItemID(payload) == "" {
			return false
		}
		if !m.seen {
			m.seen = true
			m.deadline = time.Now().Add(openAIWSErrorSettlementTimeout)
		}
		m.diagnosis = nil
	} else {
		if openAIMissingReasoningItemID(payload) == "" && !openAIWSSparseMissingReasoningFailure(eventType, payload) {
			m.raw = nil
			return false
		}
		payload = openAIRetainMissingReasoningUsage(m.raw, payload)
	}
	if eventType == "error" {
		// Retain our own copy across upstream reads.
		m.raw = append([]byte(nil), payload...)
		if m.diagnosis == nil {
			m.diagnosis = m.raw
		}
	} else {
		m.diagnosis = openAIWSMissingReasoningDiagnosis(m.diagnosis, payload)
		m.raw = payload
	}
	return true
}

func (m *openAINativeWSMissingContext) message(responseID, model string, started bool) []byte {
	var progress openAIResponseReplayGuard
	progress.Observe(m.raw, "response.failed")
	if started || progress.progressed || gjson.GetBytes(m.raw, "type").String() == "response.failed" {
		return openAIMissingReasoningFailedEvent(responseID, model, m.raw)
	}
	return openAIMissingReasoningWSError(m.raw)
}

func openAINativeWSMissingContextClose() error {
	return NewOpenAIWSClientCloseError(coderws.StatusNormalClosure, openAIMissingReasoningCode, openAIMissingReasoningError())
}

// A control-plane cancellation takes precedence over a pending diagnosis.
func openAINativeWSCanceled(ctx context.Context) error {
	cause := context.Cause(ctx)
	if cause == nil {
		return nil
	}
	if errors.Is(cause, ErrOpenAIWSIngressLeaseLost) {
		return NewOpenAIWSClientCloseError(coderws.StatusTryAgainLater, "websocket ingress capacity lease lost; please reconnect", cause)
	}
	return NewOpenAIWSClientCloseError(coderws.StatusGoingAway, "websocket request canceled", cause)
}

func (m *openAINativeWSMissingContext) finish(c *gin.Context, responseID, model string, started, disconnected bool, write func([]byte) error) error {
	if !disconnected {
		message := m.message(responseID, model, started)
		if write(message) == nil {
			markOpenAIWSClientVisibleFailure(c, gjson.GetBytes(message, "type").String(), message)
		}
	}
	return openAINativeWSMissingContextClose()
}

// Filter before the relay observes a terminal so it settles and forwards one
// turn. All fields except the embedded connection are owned by its read loop.
// RunEntry joins that loop before the adapter examines the result.
type openAINativeWSMissingContextConn struct {
	*openAIWSPassthroughFirstOutputFrameConn
	pending     openAINativeWSMissingContext
	heldUsage   OpenAIUsage
	activeModel func() (string, bool)
	responseID  string
	started     bool
	rejected    bool
	canceled    error
}

func (c *openAINativeWSMissingContextConn) ReadFrame(ctx context.Context) (coderws.MessageType, []byte, error) {
	if c.rejected {
		return coderws.MessageText, nil, openAINativeWSMissingContextClose()
	}
	for {
		readCtx := ctx
		var cancel context.CancelFunc
		if c.pending.raw != nil {
			readCtx, cancel = context.WithDeadline(ctx, c.pending.deadline)
		}
		kind, payload, err := c.openAIWSPassthroughFirstOutputFrameConn.ReadFrame(readCtx)
		if cancel != nil {
			cancel()
		}
		if err != nil {
			if c.pending.raw == nil {
				return kind, payload, err
			}
		} else {
			// Reuse the deadline observer's parse. Binary frames stay opaque.
			eventType := c.lastEventType
			if kind != coderws.MessageText {
				return kind, payload, nil
			}
			if eventType != "error" && !isOpenAIWSTerminalEvent(eventType) {
				// If the control context is canceled, the relay cannot finalize
				// its in-flight counters via a terminal. Preserve observed work.
				if openAIWSMessageShouldParseUsage(eventType, payload) {
					parseOpenAIWSResponseUsageFromCompletedEvent(payload, &c.heldUsage)
				}
				return kind, payload, nil
			}
			if c.pending.raw == nil && eventType != "error" && eventType != "response.failed" {
				return kind, payload, nil
			}
			if _, active := c.activeModel(); !active {
				return kind, payload, nil
			}
			if !c.pending.observe(eventType, payload) {
				return kind, payload, nil
			}
			// The general relay requires both token totals. Some rejected
			// responses carry only input_tokens, which still reflects real work.
			parseOpenAIWSResponseUsageFromCompletedEvent(payload, &c.heldUsage)
			if id := gjson.GetBytes(payload, "response.id").String(); id != "" {
				c.responseID = id
			}
			if eventType == "error" && ctx.Err() == nil && time.Now().Before(c.pending.deadline) {
				continue
			}
		}
		if cause := context.Cause(ctx); cause != nil {
			c.canceled = cause
			return coderws.MessageText, nil, cause
		}
		model, _ := c.activeModel()
		c.rejected = true
		return coderws.MessageText, c.pending.message(c.responseID, model, c.started), nil
	}
}
