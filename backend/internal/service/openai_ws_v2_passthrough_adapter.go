package service

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/codextransport"
	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/Wei-Shaw/sub2api/internal/pkg/requestmodel"
	openaiwsv2 "github.com/Wei-Shaw/sub2api/internal/service/openai_ws_v2"
	coderws "github.com/coder/websocket"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

type openAIWSClientFrameConn struct {
	interruptReader      *openAIWSInterruptClientReader
	conn                 *coderws.Conn
	controlCtx           context.Context
	interTurnIdleTimeout time.Duration
	interTurnStarted     chan struct{}
	waitingForNextTurn   atomic.Bool
	// The relay observes upstream payloads, while clients must keep seeing the
	// model identifier they supplied for the current turn.
	restoreResponseModel func([]byte) []byte
	restoreToolNames     func([]byte) []byte
	// Upstream reports its own catalog ETag; clients compare it with the ETag
	// of the manifest the gateway served them.
	rewriteModelsETag func([]byte) []byte
}

// openAIWSPolicyEnforcingFrameConn wraps a client-side FrameConn and runs
// every client→upstream frame through the OpenAI Fast Policy. It is the
// passthrough-relay equivalent of the parseClientPayload integration in the
// ingress session path. filter returns:
//   - newPayload, nil, nil: forward the (possibly mutated) payload
//   - _, *OpenAIFastBlockedError, nil: block — the wrapper sends an error
//     event via onBlock and surfaces a transport-level error so the relay
//     stops reading from the client.
//   - _, _, err: a transport error other than block.
type openAIWSPolicyEnforcingFrameConn struct {
	inner   openaiwsv2.FrameConn
	filter  func(msgType coderws.MessageType, payload []byte) ([]byte, *OpenAIFastBlockedError, error)
	onBlock func(blocked *OpenAIFastBlockedError)
}

var _ openaiwsv2.FrameConn = (*openAIWSPolicyEnforcingFrameConn)(nil)

func (c *openAIWSPolicyEnforcingFrameConn) ReadFrame(ctx context.Context) (coderws.MessageType, []byte, error) {
	if c == nil || c.inner == nil {
		return coderws.MessageText, nil, errOpenAIWSConnClosed
	}
	msgType, payload, err := c.inner.ReadFrame(ctx)
	if err != nil {
		return msgType, payload, err
	}
	if c.filter == nil {
		return msgType, payload, nil
	}
	updated, blocked, filterErr := c.filter(msgType, payload)
	if filterErr != nil {
		return msgType, payload, filterErr
	}
	if blocked != nil {
		if c.onBlock != nil {
			c.onBlock(blocked)
		}
		return msgType, nil, NewOpenAIWSClientCloseError(coderws.StatusPolicyViolation, blocked.Message, blocked)
	}
	return msgType, updated, nil
}

func (c *openAIWSPolicyEnforcingFrameConn) WriteFrame(ctx context.Context, msgType coderws.MessageType, payload []byte) error {
	if c == nil || c.inner == nil {
		return errOpenAIWSConnClosed
	}
	return c.inner.WriteFrame(ctx, msgType, payload)
}

func (c *openAIWSPolicyEnforcingFrameConn) Close() error {
	if c == nil || c.inner == nil {
		return nil
	}
	return c.inner.Close()
}

// openAIWSPassthroughPolicyModelForFrame returns the model actually forwarded
// by a passthrough WS frame. Mandatory OpenAI routing applies here. Ordinary
// account model_mapping and unrelated Codex aliases keep their wire values.
func openAIWSPassthroughPolicyModelForFrame(account *Account, payload []byte) string {
	if account == nil || len(payload) == 0 {
		return ""
	}
	original := strings.TrimSpace(gjson.GetBytes(payload, "model").String())
	if account.Platform == PlatformOpenAI {
		return routeOpenAIAstraModel(original)
	}
	return original
}

// openAIWSPassthroughPolicyModelFromSessionFrame returns the upstream model
// derived from a session.update frame's session.model field. Returns "" when
// the frame is not a session.update event or carries no session.model. Used
// by the per-frame policy filter (client→upstream direction) to keep
// capturedSessionModel in sync with the session-level model the client may
// rotate mid-session.
//
// Realtime / Responses WS lets the client change the session model after
// the WS handshake via:
//
//	{"type":"session.update","session":{"model":"gpt-5.5", ...}}
//
// If we only capture the model from the very first frame, a client can ship
// gpt-4o on the first response.create (whitelisted as pass), then
// session.update to gpt-5.5, then send response.create without "model" so
// the per-frame resolver returns "" and the stale capturedSessionModel falls
// back to gpt-4o — defeating the gpt-5.5 fast-policy filter.
func openAIWSPassthroughPolicyModelFromSessionFrame(account *Account, payload []byte) string {
	if account == nil || len(payload) == 0 {
		return ""
	}
	frameType := strings.TrimSpace(gjson.GetBytes(payload, "type").String())
	if frameType != "session.update" {
		return ""
	}
	original := strings.TrimSpace(gjson.GetBytes(payload, "session.model").String())
	if original == "" {
		return ""
	}
	return original
}

type openAIWSPassthroughUsageMeta struct {
	serviceTier              atomic.Pointer[string]
	reasoningEffort          atomic.Pointer[string]
	requestedReasoningEffort atomic.Pointer[string]
	requestModel             atomic.Pointer[string]
	upstreamModel            atomic.Pointer[string]

	// 仅在 client->upstream filter goroutine 中读写；Load 侧通过上方原子指针同步。
	sessionRequestModel string
}

func newOpenAIWSPassthroughUsageMeta(initialRequestModel string, firstFrame []byte) *openAIWSPassthroughUsageMeta {
	meta := &openAIWSPassthroughUsageMeta{
		sessionRequestModel: strings.TrimSpace(initialRequestModel),
	}
	if meta.sessionRequestModel == "" {
		meta.sessionRequestModel = openAIWSPassthroughRequestModelForFrame(firstFrame)
	}
	return meta
}

func (m *openAIWSPassthroughUsageMeta) initFromFirstFrame(policyOutput []byte, mappedModel string) {
	if m == nil {
		return
	}
	m.serviceTier.Store(extractOpenAIServiceTierFromBody(policyOutput))
	m.reasoningEffort.Store(extractOpenAIReasoningEffortFromBody(policyOutput, mappedModel, m.sessionRequestModel))
	m.storeTurnModels(m.sessionRequestModel, policyOutput)
}

func (m *openAIWSPassthroughUsageMeta) captureRequestedReasoningEffort(originalBody []byte, modelCandidates ...string) {
	if m == nil {
		return
	}
	candidates := append([]string{m.sessionRequestModel}, modelCandidates...)
	m.requestedReasoningEffort.Store(CanonicalRequestedReasoningEffort(originalBody, candidates...))
}

func (m *openAIWSPassthroughUsageMeta) updateSessionRequestModel(payload []byte) {
	if m == nil {
		return
	}
	if model := openAIWSPassthroughRequestModelFromSessionFrame(payload); model != "" {
		m.sessionRequestModel = model
	}
}

func (m *openAIWSPassthroughUsageMeta) requestModelForFrame(payload []byte) string {
	if m == nil {
		return openAIWSPassthroughRequestModelForFrame(payload)
	}
	if model := openAIWSPassthroughRequestModelForFrame(payload); model != "" {
		return model
	}
	return m.sessionRequestModel
}

func (m *openAIWSPassthroughUsageMeta) updateFromResponseCreate(policyOutput []byte, mappedModel string, requestModelForFrame string) {
	if m == nil {
		return
	}
	m.serviceTier.Store(extractOpenAIServiceTierFromBody(policyOutput))
	m.reasoningEffort.Store(extractOpenAIReasoningEffortFromBody(policyOutput, mappedModel, requestModelForFrame))
	m.storeTurnModels(requestModelForFrame, policyOutput)
}

func (m *openAIWSPassthroughUsageMeta) storeTurnModels(requestModel string, upstreamPayload []byte) {
	if m == nil {
		return
	}
	requestModel = strings.TrimSpace(requestModel)
	upstreamModel := strings.TrimSpace(gjson.GetBytes(upstreamPayload, "model").String())
	if upstreamModel == "" {
		upstreamModel = requestModel
	}
	m.requestModel.Store(openAIWSTrimmedStringPtr(requestModel))
	m.upstreamModel.Store(openAIWSTrimmedStringPtr(upstreamModel))
}

func (m *openAIWSPassthroughUsageMeta) turnModels(fallback string) (string, string) {
	requestModel := strings.TrimSpace(fallback)
	upstreamModel := requestModel
	if m == nil {
		return requestModel, upstreamModel
	}
	if current := m.requestModel.Load(); current != nil && strings.TrimSpace(*current) != "" {
		requestModel = strings.TrimSpace(*current)
	}
	if current := m.upstreamModel.Load(); current != nil && strings.TrimSpace(*current) != "" {
		upstreamModel = strings.TrimSpace(*current)
	}
	return requestModel, upstreamModel
}

func openAIWSTrimmedStringPtr(value string) *string {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil
	}
	return &value
}

func openAIWSDifferentModel(requestModel, upstreamModel string) string {
	upstreamModel = strings.TrimSpace(upstreamModel)
	if upstreamModel == "" || upstreamModel == strings.TrimSpace(requestModel) {
		return ""
	}
	return upstreamModel
}

func openAIWSPassthroughRequestModelForFrame(payload []byte) string {
	if len(payload) == 0 || strings.TrimSpace(gjson.GetBytes(payload, "type").String()) != "response.create" {
		return ""
	}
	return strings.TrimSpace(gjson.GetBytes(payload, "model").String())
}

func openAIWSPassthroughRequestModelFromSessionFrame(payload []byte) string {
	if len(payload) == 0 || strings.TrimSpace(gjson.GetBytes(payload, "type").String()) != "session.update" {
		return ""
	}
	return strings.TrimSpace(gjson.GetBytes(payload, "session.model").String())
}

const openaiWSV2PassthroughModeFields = "ws_mode=passthrough ws_router=v2"

var errOpenAIWSPassthroughFirstOutputTimeout = errors.New("openai websocket passthrough first output timeout")
var errOpenAIWSPassthroughActiveTurnTimeout = errors.New("openai websocket passthrough active turn read timeout")

type openAIWSPassthroughDeadlinePhase uint8

const (
	openAIWSPassthroughDeadlinePhaseFirstSemantic openAIWSPassthroughDeadlinePhase = iota + 1
	openAIWSPassthroughDeadlinePhaseActiveRead
)

type openAIWSPassthroughFirstOutputDeadline struct {
	timeout         time.Duration
	startedAt       time.Time
	requestModel    string
	reasoningEffort string
	phase           openAIWSPassthroughDeadlinePhase
}

type openAIWSPassthroughFirstOutputTimeoutError struct {
	deadline openAIWSPassthroughFirstOutputDeadline
}

func (e *openAIWSPassthroughFirstOutputTimeoutError) Error() string {
	return errOpenAIWSPassthroughFirstOutputTimeout.Error()
}

func (e *openAIWSPassthroughFirstOutputTimeoutError) Unwrap() error {
	return errOpenAIWSPassthroughFirstOutputTimeout
}

type openAIWSPassthroughActiveTurnTimeoutError struct{}

func (e *openAIWSPassthroughActiveTurnTimeoutError) Error() string {
	return errOpenAIWSPassthroughActiveTurnTimeout.Error()
}

func (e *openAIWSPassthroughActiveTurnTimeoutError) Unwrap() error {
	return errOpenAIWSPassthroughActiveTurnTimeout
}

type openAIWSPassthroughFirstOutputDeadlineState struct {
	armed      bool
	generation uint64
	deadline   openAIWSPassthroughFirstOutputDeadline
}

type openAIWSPassthroughTurnLifecycle struct {
	mu       sync.Mutex
	inFlight bool
}

func newOpenAIWSPassthroughTurnLifecycle(inFlight bool) *openAIWSPassthroughTurnLifecycle {
	return &openAIWSPassthroughTurnLifecycle{inFlight: inFlight}
}

func (l *openAIWSPassthroughTurnLifecycle) beginResponseCreate(onAccepted func()) bool {
	if l == nil {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.inFlight {
		return false
	}
	l.inFlight = true
	if onAccepted != nil {
		onAccepted()
	}
	return true
}

func (l *openAIWSPassthroughTurnLifecycle) cancelResponseCreate() {
	if l == nil {
		return
	}
	l.mu.Lock()
	l.inFlight = false
	l.mu.Unlock()
}

func (l *openAIWSPassthroughTurnLifecycle) beginTerminalWrite() {
	if l != nil {
		l.mu.Lock()
	}
}

func (l *openAIWSPassthroughTurnLifecycle) finishTerminalWrite(succeeded bool, onSucceeded func()) {
	if l == nil {
		return
	}
	if succeeded {
		if onSucceeded != nil {
			onSucceeded()
		}
		l.inFlight = false
	}
	l.mu.Unlock()
}

type openAIWSPassthroughFirstOutputFrameConn struct {
	businessWrites    atomic.Uint64
	inner             openaiwsv2.FrameConn
	resolveDeadline   func(payload []byte) openAIWSPassthroughFirstOutputDeadline
	activeReadTimeout time.Duration
	// Written and consumed synchronously by the sole upstream reader.
	lastEventType string

	mu              sync.Mutex
	state           openAIWSPassthroughFirstOutputDeadlineState
	deadlineChanged chan struct{}
}

func (c *openAIWSPassthroughFirstOutputFrameConn) ReadFrame(ctx context.Context) (coderws.MessageType, []byte, error) {
	if c == nil || c.inner == nil {
		return coderws.MessageText, nil, errOpenAIWSConnClosed
	}
	if ctx == nil {
		ctx = context.Background()
	}

	type readResult struct {
		msgType coderws.MessageType
		payload []byte
		err     error
	}
	readCtx, cancelRead := context.WithCancel(ctx)
	readResultCh := make(chan readResult, 1)
	go func() {
		msgType, payload, err := c.inner.ReadFrame(readCtx)
		readResultCh <- readResult{msgType: msgType, payload: payload, err: err}
	}()

	var timer *time.Timer
	var timerCh <-chan time.Time
	resetTimer := func() {
		state := c.deadlineState()
		if timer != nil {
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
		}
		if !state.armed || state.deadline.timeout <= 0 {
			timerCh = nil
			return
		}
		remaining := time.Until(state.deadline.startedAt.Add(state.deadline.timeout))
		if remaining < 0 {
			remaining = 0
		}
		if timer == nil {
			timer = time.NewTimer(remaining)
		} else {
			timer.Reset(remaining)
		}
		timerCh = timer.C
	}
	resetTimer()

	defer func() {
		cancelRead()
		if timer != nil {
			timer.Stop()
		}
	}()
	for {
		select {
		case result := <-readResultCh:
			if result.err == nil {
				c.observeUpstreamActivity(result.msgType, result.payload)
			}
			return result.msgType, result.payload, result.err
		case <-c.deadlineChanged:
			resetTimer()
		case <-timerCh:
			state := c.deadlineState()
			if !state.armed || state.deadline.timeout <= 0 || time.Now().Before(state.deadline.startedAt.Add(state.deadline.timeout)) {
				resetTimer()
				continue
			}
			if ctx.Err() != nil {
				cancelRead()
				<-readResultCh
				return coderws.MessageText, nil, ctx.Err()
			}
			cancelRead()
			<-readResultCh
			if state.deadline.phase == openAIWSPassthroughDeadlinePhaseActiveRead {
				return coderws.MessageText, nil, &openAIWSPassthroughActiveTurnTimeoutError{}
			}
			return coderws.MessageText, nil, &openAIWSPassthroughFirstOutputTimeoutError{deadline: state.deadline}
		case <-ctx.Done():
			cancelRead()
			<-readResultCh
			return coderws.MessageText, nil, ctx.Err()
		}
	}
}

func (c *openAIWSPassthroughFirstOutputFrameConn) WriteFrame(ctx context.Context, msgType coderws.MessageType, payload []byte) error {
	if c == nil || c.inner == nil {
		return errOpenAIWSConnClosed
	}
	generation := uint64(0)
	businessWrite := false
	if (msgType == coderws.MessageText || msgType == coderws.MessageBinary) && strings.TrimSpace(gjson.GetBytes(payload, "type").String()) == "response.create" {
		if !openAIWSNonGeneratingPrewarm(payload) {
			if blocked := beginOpenAIRecoverySend(ctx); blocked != nil {
				return blocked
			}
			businessWrite = true
		}
		generation = c.armDeadline(payload)
	}
	if err := c.inner.WriteFrame(ctx, msgType, payload); err != nil {
		c.disarmDeadline(generation)
		return err
	}
	if businessWrite {
		observeCodexWSWrite(c.inner)
		recordOpenAIWSBusinessWrite(&c.businessWrites, "passthrough")
	}
	return nil
}

func (c *openAIWSPassthroughFirstOutputFrameConn) Close() error {
	if c == nil || c.inner == nil {
		return nil
	}
	return c.inner.Close()
}

func (c *openAIWSPassthroughFirstOutputFrameConn) armDeadline(payload []byte) uint64 {
	if c == nil || c.resolveDeadline == nil {
		return 0
	}
	deadline := c.resolveDeadline(payload)
	if deadline.timeout <= 0 {
		return 0
	}
	if deadline.startedAt.IsZero() {
		deadline.startedAt = time.Now()
	}
	deadline.phase = openAIWSPassthroughDeadlinePhaseFirstSemantic
	c.mu.Lock()
	c.state.generation++
	generation := c.state.generation
	c.state.armed = true
	c.state.deadline = deadline
	c.mu.Unlock()
	c.notifyDeadlineChanged()
	return generation
}

func (c *openAIWSPassthroughFirstOutputFrameConn) observeUpstreamActivity(msgType coderws.MessageType, payload []byte) {
	if c == nil {
		return
	}
	if msgType == coderws.MessageText {
		c.lastEventType = strings.TrimSpace(gjson.GetBytes(payload, "type").String())
		if isOpenAIWSTerminalEvent(c.lastEventType) {
			c.disarmDeadline(0)
			return
		}
	}
	state := c.deadlineState()
	if state.armed && state.deadline.phase == openAIWSPassthroughDeadlinePhaseActiveRead {
		c.armActiveReadDeadline()
		return
	}
	if msgType == coderws.MessageText && openAIWSPassthroughStartsSemanticOutput(payload) {
		c.armActiveReadDeadline()
	}
}

func (c *openAIWSPassthroughFirstOutputFrameConn) armActiveReadDeadline() {
	if c == nil {
		return
	}
	if c.activeReadTimeout <= 0 {
		c.disarmDeadline(0)
		return
	}
	c.mu.Lock()
	c.state.generation++
	c.state.armed = true
	c.state.deadline = openAIWSPassthroughFirstOutputDeadline{
		timeout:   c.activeReadTimeout,
		startedAt: time.Now(),
		phase:     openAIWSPassthroughDeadlinePhaseActiveRead,
	}
	c.mu.Unlock()
	c.notifyDeadlineChanged()
}

func (c *openAIWSPassthroughFirstOutputFrameConn) disarmDeadline(generation uint64) {
	if c == nil {
		return
	}
	c.mu.Lock()
	if !c.state.armed || (generation != 0 && generation != c.state.generation) {
		c.mu.Unlock()
		return
	}
	c.state.armed = false
	c.mu.Unlock()
	c.notifyDeadlineChanged()
}

func (c *openAIWSPassthroughFirstOutputFrameConn) deadlineState() openAIWSPassthroughFirstOutputDeadlineState {
	if c == nil {
		return openAIWSPassthroughFirstOutputDeadlineState{}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.state
}

func (c *openAIWSPassthroughFirstOutputFrameConn) notifyDeadlineChanged() {
	if c == nil || c.deadlineChanged == nil {
		return
	}
	select {
	case c.deadlineChanged <- struct{}{}:
	default:
	}
}

func openAIWSPassthroughStartsSemanticOutput(payload []byte) bool {
	eventType := strings.TrimSpace(gjson.GetBytes(payload, "type").String())
	switch eventType {
	case "response.completed", "response.done", "response.failed", "response.incomplete", "response.cancelled", "response.canceled":
		return true
	case "", "response.created", "response.in_progress", "response.output_item.added", "response.output_item.done":
		return false
	}
	return strings.Contains(eventType, ".delta") ||
		strings.HasPrefix(eventType, "response.output_text") ||
		strings.HasPrefix(eventType, "response.output")
}

func openAIWSPassthroughIsTerminalOutput(payload []byte) bool {
	switch strings.TrimSpace(gjson.GetBytes(payload, "type").String()) {
	case "response.completed", "response.done", "response.failed", "response.incomplete", "response.cancelled", "response.canceled":
		return true
	default:
		return false
	}
}

var _ openaiwsv2.FrameConn = (*openAIWSClientFrameConn)(nil)
var _ openaiwsv2.FrameConn = (*openAIWSPassthroughFirstOutputFrameConn)(nil)

func (c *openAIWSClientFrameConn) ReadFrame(ctx context.Context) (coderws.MessageType, []byte, error) {
	if c == nil || c.conn == nil {
		return coderws.MessageText, nil, errOpenAIWSConnClosed
	}
	controlCtx := ctx
	if c.controlCtx != nil {
		controlCtx = c.controlCtx
	}
	if c.interruptReader != nil {
		return c.interruptReader.nextFrame(controlCtx, c.interTurnIdleTimeout, c.interTurnStarted, func() bool { return c.waitingForNextTurn.Load() })
	}
	msgType, payload, err := readOpenAIWSClientMessageWithTimeoutStart(
		controlCtx,
		c.conn,
		c.interTurnIdleTimeout,
		coderws.StatusNormalClosure,
		"websocket idle timeout",
		c.interTurnStarted,
		func() bool { return c.waitingForNextTurn.Load() },
	)
	return msgType, payload, err
}

func (c *openAIWSClientFrameConn) markTurnStarted() {
	if c != nil {
		c.waitingForNextTurn.Store(false)
	}
}

func (c *openAIWSClientFrameConn) markTurnCompleted() {
	if c == nil {
		return
	}
	c.waitingForNextTurn.Store(true)
	select {
	case c.interTurnStarted <- struct{}{}:
	default:
	}
}

func (c *openAIWSClientFrameConn) WriteFrame(ctx context.Context, msgType coderws.MessageType, payload []byte) error {
	if c == nil || c.conn == nil {
		return errOpenAIWSConnClosed
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if msgType == coderws.MessageText {
		if normalized, changed := normalizeOpenAIParameterErrorClientEvent(payload); changed {
			payload = normalized
		}
		if normalized, changed := normalizeCompletedImageGenerationStatus(payload); changed {
			payload = normalized
		}
		if stripped, ok := stripOpenAISafetyReviewDetailsForClient(payload); ok {
			payload = stripped
		}
		if c.restoreResponseModel != nil {
			payload = c.restoreResponseModel(payload)
		}
		if c.restoreToolNames != nil {
			payload = c.restoreToolNames(payload)
		}
		if c.rewriteModelsETag != nil {
			payload = c.rewriteModelsETag(payload)
		}
		if rewritten, changed := sanitizeOpenAICapacityShedErrorCodeForClient(payload); changed {
			payload = rewritten
		}
	}
	return c.conn.Write(ctx, msgType, payload)
}

func (c *openAIWSClientFrameConn) Close() error {
	if c == nil || c.conn == nil {
		return nil
	}
	_ = c.conn.Close(coderws.StatusNormalClosure, "")
	_ = c.conn.CloseNow()
	return nil
}

func (s *OpenAIGatewayService) proxyResponsesWebSocketV2Passthrough(
	ctx context.Context,
	c *gin.Context,
	clientConn *coderws.Conn,
	account *Account,
	token string,
	firstClientMessage []byte,
	hooks *OpenAIWSIngressHooks,
	wsDecision OpenAIWSProtocolDecision,
) error {
	// The same request context survives scheduler failover attempts. Clear any
	// reverse mapping installed by the prior account before processing frames.
	setCodexToolNameReverse(c, nil)
	setOpenAIImageOutputRequest(c, firstClientMessage)
	if s == nil {
		return errors.New("service is nil")
	}
	if clientConn == nil {
		return errors.New("client websocket is nil")
	}
	if account == nil {
		return errors.New("account is nil")
	}
	if err := s.validateOpenAIResponseAuthOwner(ctx, c, account, gjson.GetBytes(firstClientMessage, "previous_response_id").String()); err != nil {
		return NewOpenAIWSClientCloseError(coderws.StatusPolicyViolation, err.Error(), err)
	}
	if err := validateOpenAIWSBearerToken(account, token); err != nil {
		return err
	}
	beginOpenAIResponsesValidation(c, firstClientMessage)
	originalFirstClientMessage := firstClientMessage
	if next, policyErr := applyOpenAIWSReasoningEffortPolicy(firstClientMessage, hooks); policyErr != nil {
		return NewOpenAIWSClientCloseError(coderws.StatusPolicyViolation, policyErr.Error(), policyErr)
	} else {
		firstClientMessage = next
	}
	requestModel := strings.TrimSpace(gjson.GetBytes(firstClientMessage, "model").String())
	requestPreviousResponseID := strings.TrimSpace(gjson.GetBytes(firstClientMessage, "previous_response_id").String())
	promptCacheKey := strings.TrimSpace(gjson.GetBytes(firstClientMessage, "prompt_cache_key").String())
	logOpenAIWSV2Passthrough(
		"relay_start account_id=%d model=%s previous_response_id=%s first_message_type=%s first_message_bytes=%d",
		account.ID,
		truncateOpenAIWSLogValue(requestModel, openAIWSLogValueMaxLen),
		truncateOpenAIWSLogValue(requestPreviousResponseID, openAIWSIDValueMaxLen),
		openaiwsv2RelayMessageTypeName(coderws.MessageText),
		len(firstClientMessage),
	)

	// Apply OpenAI Fast Policy on the first response.create frame. Subsequent
	// frames are filtered via a wrapping FrameConn below so every client→
	// upstream frame goes through the same policy evaluator/normalize/scope as
	// HTTP entrypoints.
	//
	// We capture the session-level model from the first frame here so the
	// per-frame filter (below) can fall back to it when a follow-up frame
	// omits "model" — Realtime clients are allowed to send response.create
	// without re-stating the model, in which case the upstream uses the model
	// negotiated at session.update time. Without this fallback, an empty
	// model would miss any admin-configured model whitelist and be silently
	// passed through, defeating that policy on every frame after the first.
	initialRequestModel := ""
	if hooks != nil {
		initialRequestModel = strings.TrimSpace(hooks.InitialRequestModel)
	}
	if initialRequestModel == "" {
		initialRequestModel = openAIWSPassthroughRequestModelForFrame(firstClientMessage)
	}
	if hooks != nil && hooks.MapRequestModel != nil {
		mappedModel, mapErr := hooks.MapRequestModel(1, initialRequestModel)
		if mapErr != nil {
			return mapErr
		}
		if mappedModel = strings.TrimSpace(mappedModel); mappedModel != "" {
			firstClientMessage = s.ReplaceModelInBody(firstClientMessage, mappedModel)
		}
	}
	capturedSessionModel := openAIWSPassthroughPolicyModelForFrame(account, firstClientMessage)
	if err := s.CheckOpenAIAstraModelPolicy(ctx, account, capturedSessionModel); err != nil {
		return err
	}
	if capturedSessionModel != "" && capturedSessionModel != strings.TrimSpace(gjson.GetBytes(firstClientMessage, "model").String()) {
		firstClientMessage = s.ReplaceModelInBody(firstClientMessage, capturedSessionModel)
	}
	if next, policyErr := normalizeOpenAIWSEffort(account, firstClientMessage, firstNonEmpty(capturedSessionModel, initialRequestModel), hooks); policyErr != nil {
		return s.handleOpenAIWSEffortError(ctx, c, clientConn, hooks, policyErr)
	} else {
		firstClientMessage = next
	}
	firstClientMessage = s.rewriteOpenAIClientLocalTimeForRequest(c, account, firstClientMessage)
	var webSearchHistory openAIWSWebSearchHistory
	preparedFirst, preflightErr := prepareOpenAIFinalWSProtocol(c, account, capturedSessionModel, firstClientMessage, webSearchHistory.begin(account, firstClientMessage))
	if preflightErr != nil {
		return s.writeOpenAIProtocolValidationWS(ctx, c, clientConn, hooks, preflightErr)
	}
	firstClientMessage = preparedFirst
	preserveSourceToolUUIDs := s.preserveCodexToolUUIDs(c, account, firstClientMessage)
	firstMessageResponsesLite := openAIResponsesLiteForNormalization(account, capturedSessionModel, "", firstClientMessage)
	if normalized, compatibilityChanged, normalizeErr := normalizeOpenAIResponsesWebSocketCompatibilityBodyWithConfig(s.cfg, firstClientMessage, account, firstMessageResponsesLite, preserveSourceToolUUIDs); normalizeErr != nil {
		return fmt.Errorf("normalize first websocket response.create: %w", normalizeErr)
	} else if compatibilityChanged {
		firstClientMessage = normalized
	}
	if account.IsOpenAIOAuthLike() {
		aliasedBody, reverse, aliased, aliasErr := aliasOpenAIOAuthReservedToolNamesBody(firstClientMessage)
		if aliasErr != nil {
			return aliasErr
		}
		updateCodexToolNameReverseForWSFrame(c, firstClientMessage, reverse)
		if aliased {
			firstClientMessage = aliasedBody
		}
	}
	// Resolve full-mode IDs before account projection, then stage the same
	// snapshot for the Upgrade headers. Native passthrough must follow the
	// same identity sequence as ctx_pool and HTTP Responses.
	identityFirst, identityErr := s.applyCodexIdentityToWSPayload(c, account, firstClientMessage)
	if identityErr != nil {
		return NewOpenAIWSClientCloseError(coderws.StatusPolicyViolation, "invalid websocket identity metadata", identityErr)
	}
	firstClientMessage = identityFirst
	usageMeta := newOpenAIWSPassthroughUsageMeta(initialRequestModel, firstClientMessage)
	updatedFirst, blocked, policyErr := s.applyOpenAIFastPolicyToWSResponseCreate(ctx, account, capturedSessionModel, firstClientMessage)
	if policyErr != nil {
		return fmt.Errorf("apply openai fast policy on first ws frame: %w", policyErr)
	}
	if blocked != nil {
		MarkOpsClientBusinessLimited(c, OpsClientBusinessLimitedReasonLocalPolicyDenied)
		// coder/websocket@v1.8.14 Conn.Write is synchronous: it acquires
		// writeFrameMu, writes the entire frame, and Flushes the underlying
		// bufio writer before returning (write.go:42 → write.go:307-311).
		// The subsequent close handshake re-acquires the same writeFrameMu
		// to send the close frame, so the error event is guaranteed to
		// reach the kernel send buffer before any close frame is queued.
		// No explicit flush hop is required here.
		eventBytes := buildOpenAIFastPolicyBlockedWSEvent(blocked)
		if eventBytes != nil {
			writeCtx, cancelWrite := context.WithTimeout(ctx, s.openAIWSWriteTimeout())
			_ = clientConn.Write(writeCtx, coderws.MessageText, eventBytes)
			cancelWrite()
		}
		return NewOpenAIWSClientCloseError(coderws.StatusPolicyViolation, blocked.Message, blocked)
	}
	firstClientMessage = updatedFirst
	if validationErr := validateOpenAIOAuthFinalRequest(c, account, capturedSessionModel, "", firstClientMessage); validationErr != nil {
		return s.writeOpenAIProtocolValidationWS(ctx, c, clientConn, hooks, validationErr)
	}

	// 在 policy filter 之后再提取 service_tier / reasoning_effort 用于
	// usage 上报：filter 命中时 service_tier 已经从 firstClientMessage 中删除，
	// 最终出站 tier 应为 nil，而不是用户最初请求的 "priority"。观察到的回包
	// tier 单独保存在 UpstreamResponseServiceTier，由 usage 阶段统一决策。
	// HTTP 入口（line ~2728 extractOpenAIServiceTier(reqBody)）
	// 与 WS ingress（openai_ws_forwarder.go:2991 取自 payload）的语义一致。
	//
	// 多轮 passthrough：OpenAI Realtime / Responses WS 协议允许客户端在
	// 同一连接的不同 response.create 帧上发送不同 service_tier（参考
	// codex-rs/core/src/client.rs build_responses_request 每次重新填值）。
	// 因此使用 atomic.Pointer[string] 在 filter（runClientToUpstream
	// goroutine）和 OnTurnComplete / final result（runUpstreamToClient
	// goroutine）之间同步当前 turn 的 usage metadata。
	usageMeta.initFromFirstFrame(firstClientMessage, capturedSessionModel)
	usageMeta.captureRequestedReasoningEffort(originalFirstClientMessage, capturedSessionModel)
	_, initialUpstreamModel := usageMeta.turnModels(initialRequestModel)
	if failure := openAIModelCooldownFailure(account, initialUpstreamModel); failure != nil {
		return failure
	}
	SetOpsUpstreamModel(c, initialUpstreamModel)
	if hooks != nil && hooks.ObserveClientTurn != nil {
		hooks.ObserveClientTurn(1, originalFirstClientMessage, initialUpstreamModel)
	}
	wsURL, err := s.buildOpenAIResponsesWSURL(account)
	if err != nil {
		return fmt.Errorf("build ws url: %w", err)
	}
	wsHost := "-"
	wsPath := "-"
	if parsedURL, parseErr := url.Parse(wsURL); parseErr == nil && parsedURL != nil {
		wsHost = normalizeOpenAIWSLogValue(parsedURL.Host)
		wsPath = normalizeOpenAIWSLogValue(parsedURL.Path)
	}
	logOpenAIWSV2Passthrough(
		"relay_dial_start account_id=%d ws_host=%s ws_path=%s proxy_enabled=%v",
		account.ID,
		wsHost,
		wsPath,
		account.ProxyID != nil && account.Proxy != nil,
	)

	isCodexCLI := false
	if c != nil {
		isCodexCLI = openai.IsCodexOfficialClientByHeaders(c.GetHeader("User-Agent"), c.GetHeader("originator"))
	}
	nativeTurnState := account.UsesOpenAICodexProtocol() || isCodexCLI
	if s.cfg != nil && s.cfg.Gateway.ForceCodexCLI {
		isCodexCLI = true
	}
	turnState := ""
	turnMetadata := ""
	if c != nil {
		turnState = strings.TrimSpace(c.GetHeader(openAIWSTurnStateHeader))
		turnMetadata = strings.TrimSpace(c.GetHeader(openAIWSTurnMetadataHeader))
	}
	headers, _, buildHdrErr := s.buildOpenAIWSHeaders(
		ctx,
		c,
		account,
		token,
		wsDecision,
		isCodexCLI,
		turnState,
		turnMetadata,
		promptCacheKey,
		gjson.GetBytes(firstClientMessage, "model").String(),
		gjson.GetBytes(firstClientMessage, "service_tier").String(),
	)
	if buildHdrErr != nil {
		return fmt.Errorf("build ws headers: %w", buildHdrErr)
	}
	if nativeTurnState {
		headers.Del(openAIWSTurnStateHeader)
	}
	var dialResult openAIWSPassthroughDialResult
	if pre := s.takeSourcePreconnection(ctx, c, account, initialUpstreamModel, OpenAIWSIngressModePassthrough, wsURL, headers, originalFirstClientMessage); pre != nil {
		dialResult = pre.dial
	} else {
		waitCtx := withOpenAIWSEdgeWait(ctx, s, hooks, firstClientMessage)
		dialResult, err = s.dialOpenAIWSPassthrough(waitCtx, c, account, wsURL, headers, capturedSessionModel, initialUpstreamModel, originalFirstClientMessage, clientConn)
		if err != nil {
			if failure := openAIWSNativeEdgeFailure(c, account, err); failure != nil {
				if failure.WSRecovery.BridgeDenied != "" {
					return failure
				}
				if denied := s.nativeOpenAIWSBridgeDenied(ctx, c, account, hooks, originalFirstClientMessage, firstClientMessage); denied != "" {
					failure.WSRecovery.BridgeDenied = denied
					return failure
				}
				return &openAIWSPassthroughEdgeBridge{payload: firstClientMessage, originalModel: initialRequestModel, requestedReasoningEffort: usageMeta.requestedReasoningEffort.Load(), failure: failure}
			}
			return err
		}
	}
	upstreamConn, modelAttempt := dialResult.conn, dialResult.modelAttempt
	statusCode, handshakeHeaders := dialResult.statusCode, dialResult.handshakeHeaders
	defer func() {
		_ = upstreamConn.Close()
	}()
	if nativeTurnState {
		// Codex connects with turn_state=None; the Upgrade response does not
		// initialize the turn's state (0.166.0 core/client.rs:1464,1531).
		// Only explicit frame state / subsequent turn events belong in JSON.
		if !isCodexOAuthAccount(account) {
			if state := strings.TrimSpace(handshakeHeaders.Get(openAIWSTurnStateHeader)); state != "" {
				turnState = state
			}
		}
		firstClientMessage, err = s.applyOpenAIWSNativeTurnStateForAccount(c, account, firstClientMessage, turnState)
		if err != nil {
			return fmt.Errorf("apply websocket turn state: %w", err)
		}
	}
	logOpenAIWSV2Passthrough(
		"relay_dial_ok account_id=%d status_code=%d upstream_request_id=%s",
		account.ID,
		statusCode,
		openAIWSHeaderValueForLog(handshakeHeaders, "x-request-id"),
	)

	upstreamFrameConn, ok := upstreamConn.(openaiwsv2.FrameConn)
	if !ok {
		return errors.New("openai ws passthrough upstream connection does not support frame relay")
	}
	relayUpstreamFrameConn := &openAIWSPassthroughFirstOutputFrameConn{
		inner:             upstreamFrameConn,
		activeReadTimeout: s.openAIWSPassthroughIdleTimeout(),
		deadlineChanged:   make(chan struct{}, 1),
		resolveDeadline: func(payload []byte) openAIWSPassthroughFirstOutputDeadline {
			reasoningEffort := ""
			if current := usageMeta.reasoningEffort.Load(); current != nil {
				reasoningEffort = *current
			}
			timeout := s.openAIFirstOutputTimeout(reasoningEffort)
			if timeout <= 0 {
				timeout = s.openAIWSPassthroughIdleTimeout()
			}
			model := openAIWSPassthroughRequestModelForFrame(payload)
			if model == "" {
				model = usageMeta.requestModelForFrame(payload)
			}
			if model == "" {
				model = requestModel
			}
			return openAIWSPassthroughFirstOutputDeadline{
				timeout:         timeout,
				startedAt:       time.Now(),
				requestModel:    model,
				reasoningEffort: reasoningEffort,
			}
		},
	}

	completedTurns := atomic.Int32{}
	turnLifecycle := newOpenAIWSPassthroughTurnLifecycle(true)
	// Only an accepted response.create owns a model rejection. Control frames
	// between turns must not cool down the preceding turn's model.
	var pendingRejectionModel atomic.Pointer[string]
	pendingRejectionModel.Store(usageMeta.upstreamModel.Load())
	var currentClientCreate atomic.Pointer[[]byte]
	var hasConnectionState atomic.Bool
	searchEnabledOnConnection := openAIWSWebSearchDeclared(firstClientMessage)
	var acceptedTurnStartedAt atomic.Pointer[time.Time]
	clientFrameConn := &openAIWSClientFrameConn{
		interruptReader:      openAIWSExistingInterruptClientReader(c, clientConn),
		conn:                 clientConn,
		controlCtx:           ctx,
		interTurnIdleTimeout: s.openAIWSIngressInterTurnIdleTimeout(),
		interTurnStarted:     make(chan struct{}, 1),
		restoreResponseModel: func(payload []byte) []byte {
			eventType := strings.TrimSpace(gjson.GetBytes(payload, "type").String())
			s.observeOpenAICodexTicketEvent(c, eventType, payload)
			if !openAIWSEventMayContainModel(eventType) {
				return payload
			}
			requestModel, upstreamModel := usageMeta.turnModels("")
			return replaceOpenAIWSMessageModel(payload, upstreamModel, requestModel)
		},
		restoreToolNames: func(payload []byte) []byte {
			return prepareOpenAIImageOutput(c, restoreCodexToolNamesFromContext(c, payload))
		},
		rewriteModelsETag: func(payload []byte) []byte {
			return rewriteCodexResponseMetadataModelsETag(getOpenAIGroupIDFromContext(c), payload)
		},
	}
	policyClientConn := &openAIWSPolicyEnforcingFrameConn{
		inner: clientFrameConn,
		// 注意线程安全：filter 仅在 runClientToUpstream 这一条
		// goroutine 中被调用（passthrough_relay.go: ReadFrame loop），
		// capturedSessionModel 的读写都发生在该 goroutine 内，因此无需
		// 加锁/原子化。
		filter: func(msgType coderws.MessageType, payload []byte) (out []byte, blocked *OpenAIFastBlockedError, filterErr error) {
			if msgType != coderws.MessageText && msgType != coderws.MessageBinary {
				return payload, nil, nil
			}
			eventType := strings.TrimSpace(gjson.GetBytes(payload, "type").String())
			turnNo := max(2, int(completedTurns.Load())+1)
			isResponseCreate := eventType == "response.create"
			if (isResponseCreate || eventType == "session.update") && hooks != nil && hooks.CheckFrameModel != nil {
				if err := hooks.CheckFrameModel(turnNo, payload); err != nil {
					return payload, nil, err
				}
			}
			// passthrough 原样转发 session.update 等所有客户端事件；任何帧内的重复
			// 字段都会让网关（gjson 取首个、sjson 只改首个）与上游读到不同的值
			// （GHSA-p3r4-jcm3-2hph），在修改会话或转发之前拒绝。
			if field, conflict := requestmodel.ConflictingField("application/json", payload); conflict {
				return payload, nil, NewOpenAIWSClientCloseError(coderws.StatusPolicyViolation, fmt.Sprintf("websocket request payload declares field %.64q more than once", field), nil)
			}
			if !isResponseCreate && eventType != "response.cancel" {
				// This relay never reconstructs configuration or items sent on
				// control frames. A reconnect needs the client to supply them.
				hasConnectionState.Store(true)
			}
			if isResponseCreate {
				if account.Platform == PlatformOpenAI && openAIWSHasCodexExecNotification(payload) {
					if err := ValidateOpenAIContinuationInput(payload); err != nil {
						return payload, nil, NewOpenAIWSClientCloseError(coderws.StatusPolicyViolation, err.Error(), err)
					}
				}
				if err := s.validateOpenAIResponseAuthOwner(ctx, c, account, gjson.GetBytes(payload, "previous_response_id").String()); err != nil {
					return payload, nil, NewOpenAIWSClientCloseError(coderws.StatusPolicyViolation, err.Error(), err)
				}
			}
			responseCreateAt := time.Time{}
			acceptedTurn := false
			var rawCreate []byte
			if isResponseCreate {
				responseCreateAt = time.Now()
				if !turnLifecycle.beginResponseCreate(clientFrameConn.markTurnStarted) {
					err := errors.New("overlapping response.create is not supported")
					return payload, nil, NewOpenAIWSClientCloseError(coderws.StatusPolicyViolation, err.Error(), err)
				}
				rawCreate = append([]byte(nil), payload...)
				currentClientCreate.Store(&rawCreate)
				setOpenAIImageOutputRequest(c, payload)
				defer func() {
					if !acceptedTurn {
						turnLifecycle.cancelResponseCreate()
					}
				}()
			}
			if isResponseCreate {
				if nativeTurnState {
					payload, filterErr = s.applyOpenAIWSNativeTurnStateForAccount(c, account, payload, turnState)
					if filterErr != nil {
						return payload, nil, filterErr
					}
				}
				payload = s.rewriteOpenAIClientLocalTimeForRequest(c, account, payload)
			}
			if account.IsOpenAIOAuthLike() && (isResponseCreate || eventType == "session.update") {
				aliasedBody, reverse, aliased, aliasErr := aliasOpenAIOAuthReservedToolNamesBody(payload)
				if aliasErr != nil {
					return payload, nil, NewOpenAIWSClientCloseError(coderws.StatusPolicyViolation, aliasErr.Error(), aliasErr)
				}
				updateCodexToolNameReverseForWSFrame(c, payload, reverse)
				if aliased {
					payload = aliasedBody
				}
			}
			if isResponseCreate {
				identityPayload, identityErr := s.applyCodexIdentityToWSPayload(c, account, payload)
				if identityErr != nil {
					return payload, nil, NewOpenAIWSClientCloseError(coderws.StatusPolicyViolation, "invalid websocket identity metadata", identityErr)
				}
				payload = identityPayload
			} else if eventType == "session.update" {
				accountScopedPayload, accountScoped, scopeErr := applyCodexAccountIdentityClientMetadataRaw(payload, codexAccountIdentitySource(c, account), getAPIKeyIDFromContext(c), codexClientSessionID(c))
				if scopeErr != nil {
					return payload, nil, NewOpenAIWSClientCloseError(coderws.StatusPolicyViolation, "invalid websocket identity metadata", scopeErr)
				}
				if accountScoped {
					payload = accountScopedPayload
				}
			}
			if isResponseCreate {
				beginOpenAIResponsesValidation(c, payload)
				originalResponseCreate := payload
				if next, policyErr := applyOpenAIWSReasoningEffortPolicy(payload, hooks); policyErr != nil {
					return payload, nil, NewOpenAIWSClientCloseError(coderws.StatusPolicyViolation, policyErr.Error(), policyErr)
				} else {
					payload = next
				}
				usageMeta.captureRequestedReasoningEffort(originalResponseCreate)
			}
			requestModelForThisFrame := ""
			if isResponseCreate {
				requestModelForThisFrame = usageMeta.requestModelForFrame(payload)
				if requestModelForThisFrame == "" {
					requestModelForThisFrame = capturedSessionModel
				}
				if hooks != nil && hooks.BeforeRequest != nil {
					if err := hooks.BeforeRequest(turnNo, payload, requestModelForThisFrame); err != nil {
						return payload, nil, err
					}
				}
				if hooks != nil && hooks.MapRequestModel != nil {
					upstreamModel, err := hooks.MapRequestModel(turnNo, requestModelForThisFrame)
					if err != nil {
						return payload, nil, err
					}
					if upstreamModel = strings.TrimSpace(upstreamModel); upstreamModel != "" {
						payload = s.ReplaceModelInBody(payload, upstreamModel)
					}
				}
			}
			// 在评估策略前先刷新 capturedSessionModel：客户端可能通过
			// session.update 修改 session-level model（Realtime /
			// Responses WS 协议允许），如果不刷新就会出现
			// "首帧 model=gpt-4o（pass）→ session.update 改成 gpt-5.5
			// → 不带 model 的 response.create fallback 到 gpt-4o" 的
			// 绕过路径。这里只看 session.update 事件中的 session.model
			// 字段，response.create 自己的 model 仍然由其本帧字段决定。
			usageMeta.updateSessionRequestModel(payload)
			if eventType == "session.update" && account.Platform == PlatformOpenAI {
				payload, filterErr = routeOpenAIAstraModelInJSON(payload, "session.model")
				if filterErr != nil {
					return payload, nil, filterErr
				}
			}
			if updated := openAIWSPassthroughPolicyModelFromSessionFrame(account, payload); updated != "" {
				capturedSessionModel = updated
			}
			if requestModelForThisFrame == "" {
				requestModelForThisFrame = usageMeta.requestModelForFrame(payload)
			}
			// Per-frame model first; if the client omits "model" on a
			// follow-up frame (legal in Realtime), fall back to the
			// session-level model captured from the first frame so the
			// model whitelist still resolves. An empty model would miss
			// any whitelist and silently fall back to pass.
			model := openAIWSPassthroughPolicyModelForFrame(account, payload)
			if model == "" {
				model = capturedSessionModel
			}
			if isResponseCreate {
				var retrySource []byte
				if !hasConnectionState.Load() {
					retrySource = rawCreate
				}
				if err := s.quotaFailureForWSTurn(ctx, account, retrySource, requestModelForThisFrame, model); err != nil {
					return payload, nil, err
				}
				if hooks != nil && hooks.BeforeTurn != nil {
					if err := hooks.BeforeTurn(turnNo); err != nil {
						return payload, nil, err
					}
				}
				if err := s.CheckOpenAIAstraModelPolicy(ctx, account, model); err != nil {
					return payload, nil, NewOpenAIWSClientCloseError(coderws.StatusPolicyViolation, "model is no longer available on this account; reconnect", err)
				}
			}
			if isResponseCreate && model != "" && model != strings.TrimSpace(gjson.GetBytes(payload, "model").String()) {
				payload = s.ReplaceModelInBody(payload, model)
			}
			if isResponseCreate {
				if next, policyErr := normalizeOpenAIWSEffort(account, payload, model, hooks); policyErr != nil {
					return payload, nil, s.handleOpenAIWSEffortError(ctx, c, clientConn, hooks, policyErr)
				} else {
					payload = next
				}
				prepared, preflightErr := prepareOpenAIFinalWSProtocol(c, account, model, payload, webSearchHistory.begin(account, payload))
				if preflightErr != nil {
					return payload, nil, s.writeOpenAIProtocolValidationWS(ctx, c, clientConn, hooks, preflightErr)
				}
				payload = prepared
				responsesLite := openAIResponsesLiteForNormalization(account, model, "", payload)
				if normalized, changed, normalizeErr := normalizeOpenAIResponsesWebSocketCompatibilityBodyWithConfig(s.cfg, payload, account, responsesLite, preserveSourceToolUUIDs); normalizeErr != nil {
					return payload, nil, NewOpenAIWSClientCloseError(coderws.StatusPolicyViolation, "invalid websocket request payload", normalizeErr)
				} else if changed {
					payload = normalized
				}
				if validationErr := validateOpenAIOAuthFinalRequest(c, account, model, "", payload); validationErr != nil {
					return payload, nil, s.writeOpenAIProtocolValidationWS(ctx, c, clientConn, hooks, validationErr)
				}
				if account.IsOpenAIOAuthLike() && !searchEnabledOnConnection && openAIWSWebSearchDeclared(payload) {
					return payload, nil, NewOpenAIWSClientCloseError(coderws.StatusPolicyViolation, openAIWSWebSearchReconnectMessage, nil)
				}
			}
			out, blocked, policyErr := s.applyOpenAIFastPolicyToWSResponseCreate(ctx, account, model, payload)
			// 多轮 passthrough usage：仅在成功（non-block / non-err）
			// 的 response.create 帧上更新 usageMeta，使用
			// filter 处理后的 payload，与首帧 policy-after-extract 语义
			// 保持一致（参见上方 extractOpenAIServiceTierFromBody 注释）。
			//   - 非 response.create 帧（response.cancel /
			//     conversation.item.create / session.update 等）不携带
			//     per-response metadata，不应覆盖前一轮值。
			//   - blocked != nil：该帧不会发送上游，usage metadata 应保持
			//     上一轮值。
			//   - policyErr != nil：异常路径，保持上一轮值。
			//   - 不带 service_tier 的 response.create 会让
			//     extractOpenAIServiceTierFromBody 返回 nil；这里有意
			//     覆盖（Store(nil)），因为 OpenAI 上游对该帧实际不传
			//     service_tier 时按 default 处理，billing 应如实反映。
			if policyErr == nil && blocked == nil && isResponseCreate {
				usageMeta.updateFromResponseCreate(out, model, requestModelForThisFrame)
				_, actualModel := usageMeta.turnModels(requestModelForThisFrame)
				SetOpsUpstreamModel(c, actualModel)
				if hooks != nil && hooks.ObserveClientTurn != nil {
					hooks.ObserveClientTurn(turnNo, rawCreate, actualModel)
				}
				responseCreateAtCopy := responseCreateAt
				acceptedTurnStartedAt.Store(&responseCreateAtCopy)
				acceptedTurn = true
			}
			return out, blocked, policyErr
		},
		onBlock: func(blocked *OpenAIFastBlockedError) {
			MarkOpsClientBusinessLimited(c, OpsClientBusinessLimitedReasonLocalPolicyDenied)
			// See note above on Conn.Write being synchronous w.r.t. flush;
			// no explicit flush is required to ensure the error event lands
			// before the close frame.
			eventBytes := buildOpenAIFastPolicyBlockedWSEvent(blocked)
			if eventBytes == nil {
				return
			}
			writeCtx, cancel := context.WithTimeout(ctx, s.openAIWSWriteTimeout())
			_ = clientConn.Write(writeCtx, coderws.MessageText, eventBytes)
			cancel()
		},
	}
	upstreamFirstMessageSent := false
	firstWriteCtx, cancelFirstWrite := context.WithTimeout(ctx, s.openAIWSWriteTimeout())
	firstWriteErr := relayUpstreamFrameConn.WriteFrame(firstWriteCtx, coderws.MessageText, firstClientMessage)
	cancelFirstWrite()
	if firstWriteErr != nil {
		if rustCodexWS(upstreamConn) && !openAIWSNonGeneratingPrewarm(firstClientMessage) {
			firstWriteErr = codextransport.NoReplay(firstWriteErr)
		}
		return wrapOpenAIWSIngressTurnError(
			"write_upstream",
			fmt.Errorf("write first upstream websocket request: %w", firstWriteErr),
			false,
		)
	}
	upstreamFirstMessageSent = true

	readNextClientFrame := func(readCtx context.Context, conn openaiwsv2.FrameConn) (coderws.MessageType, []byte, error) {
		for {
			msgType, payload, readErr := conn.ReadFrame(readCtx)
			if readErr != nil {
				return msgType, payload, readErr
			}
			if (msgType == coderws.MessageText || msgType == coderws.MessageBinary) && strings.TrimSpace(gjson.GetBytes(payload, "type").String()) == "response.create" {
				return msgType, payload, nil
			}
			if writeErr := upstreamFrameConn.WriteFrame(readCtx, msgType, payload); writeErr != nil {
				return msgType, payload, writeErr
			}
		}
	}

	firstTurnStartedAt := time.Time{}
	if hooks != nil {
		firstTurnStartedAt = hooks.InitialTurnStartedAt
	}
	failureAccountSideEffectsApplied := false
	cooldownForModelRejection := func() {
		// An error frame and its response.failed may describe one rejection.
		if model := pendingRejectionModel.Swap(nil); model != nil {
			// The relay invokes AfterTurn before writing a standalone terminal
			// to the client. Exclude this rejection from account health now.
			MarkOpenAIRequestModelRejection(c)
			s.cooldownOpenAIWSModelUnavailable(ctx, account, modelAttempt, *model)
		}
	}
	var upstreamFrames openaiwsv2.FrameConn = relayUpstreamFrameConn
	missingContext := &openAINativeWSMissingContextConn{
		openAIWSPassthroughFirstOutputFrameConn: relayUpstreamFrameConn,
		activeModel: func() (string, bool) {
			model, _ := usageMeta.turnModels(initialRequestModel)
			return model, pendingRejectionModel.Load() != nil
		},
	}
	if account.Platform == PlatformOpenAI {
		upstreamFrames = missingContext
	}
	turnBilling := newOpenAIOverloadBilling(account)
	var confirmation codexPassthroughConfirmation
	var interruptedTurnErr error
	bareOverloadWritten := false
	observedTurn := false
	relayInput := openaiwsv2.EntryInput{
		Ctx:                ctx,
		ClientConn:         policyClientConn,
		UpstreamConn:       upstreamFrames,
		FirstClientMessage: firstClientMessage,
		Options: openaiwsv2.RelayOptions{
			WriteTimeout:       s.openAIWSWriteTimeout(),
			FirstTurnStartedAt: firstTurnStartedAt,
			IsFirstTokenEvent:  openAIWSFirstTokenEventFunc(s.openAITTFTMode(ctx)),
			ObserveFirstOutput: observeOpenAIWSFirstOutput,
			TakeNextTurnStartedAt: func() time.Time {
				startedAt := acceptedTurnStartedAt.Swap(nil)
				if startedAt == nil {
					return time.Time{}
				}
				// Publish only when the relay is about to write this turn.
				// Earlier, a late control frame could be attributed to a
				// request still being inspected by ObserveClientTurn.
				pendingRejectionModel.Store(usageMeta.upstreamModel.Load())
				return *startedAt
			},
			// Passthrough idle is enforced only after a completed turn by
			// clientFrameConn. The relay-wide activity watchdog would also
			// terminate a healthy active upstream turn.
			IdleTimeout:                     0,
			FirstMessageType:                coderws.MessageText,
			FirstMessageSent:                upstreamFirstMessageSent,
			StartClientAfterFirstDownstream: true,
			ReadClientFrame:                 readNextClientFrame,
			OnUsageParseFailure: func(eventType string, _ string) {
				logOpenAIWSV2Passthrough("usage_parse_failed event_type=%s", truncateOpenAIWSLogValue(eventType, openAIWSLogValueMaxLen))
			},
			OnTurnEvent: func(eventType string, payload []byte) {
				observedTurn = true
				turnBilling.observe(payload, eventType)
			},
			OnTurnComplete: func(turn openaiwsv2.RelayTurnResult) {
				turnNo := int(completedTurns.Add(1))
				if hooks != nil && hooks.TurnStarted != nil && !turn.StartedAt.IsZero() {
					hooks.TurnStarted(turnNo, turn.StartedAt)
				}
				turnRequestModel, turnUpstreamModel := usageMeta.turnModels(turn.RequestModel)
				turnResult := &OpenAIForwardResult{
					RequestID: turn.RequestID,
					Usage: OpenAIUsage{
						InputTokens:                 turn.Usage.InputTokens,
						ImageInputTokens:            turn.Usage.ImageInputTokens,
						OutputTokens:                turn.Usage.OutputTokens,
						CacheCreationInputTokens:    turn.Usage.CacheCreationInputTokens,
						CacheCreation30mInputTokens: turn.Usage.CacheCreation30mInputTokens,
						CacheCreation12hInputTokens: turn.Usage.CacheCreation12hInputTokens,
						CacheReadInputTokens:        turn.Usage.CacheReadInputTokens,
						ImageOutputTokens:           turn.Usage.ImageOutputTokens,
					},
					Model:                         turnRequestModel,
					UpstreamModel:                 openAIWSDifferentModel(turnRequestModel, turnUpstreamModel),
					UpstreamResponseModel:         turn.ResponseModel,
					UpstreamResponseModelConflict: turn.ResponseModelConflict,
					UpstreamResponseServiceTier:   normalizeObservedOpenAIServiceTier(turn.ResponseServiceTier),
					ServiceTier:                   usageMeta.serviceTier.Load(),
					ReasoningEffort:               usageMeta.reasoningEffort.Load(),
					RequestedReasoningEffort:      usageMeta.requestedReasoningEffort.Load(),
					Stream:                        true,
					OpenAIWSMode:                  true,
					UpstreamTerminalEvent:         normalizeOpenAIWSTerminalEvent(turn.TerminalEventType),
					ResponseHeaders:               cloneHeader(handshakeHeaders),
					Duration:                      turn.Duration,
					FirstTokenMs:                  turn.FirstTokenMs,
				}
				// A successful terminal supersedes a held error. Keep the real
				// usage even if that terminal itself omitted the counters.
				if missingContext.pending.seen && openAIUsageHasTokens(&missingContext.heldUsage) && !openAIUsageHasTokens(&turnResult.Usage) {
					turnResult.Usage = missingContext.heldUsage
				}
				if missingContext.rejected || missingContext.canceled != nil {
					// A client-facing synthesized terminal can carry a local
					// response ID. Only upstream IDs identify metered work.
					turnResult.ResponseID = missingContext.responseID
					turnResult.RequestID = firstNonEmpty(missingContext.responseID, handshakeHeaders.Get("x-request-id"))
				}
				missingContext.heldUsage = OpenAIUsage{}
				turnResult.ProviderOverloaded = turnBilling.overloaded && !turnResult.SucceededForScheduling()
				if turnResult.ProviderOverloaded {
					turnBilling.recordWS(c, account, handshakeHeaders.Get("x-request-id"), turnResult.RequestID, &turnResult.Usage)
					if bareOverloadWritten {
						markOpenAIBareOverload(c)
					}
				} else if interruptedTurnErr != nil {
					turnBilling.classifyReadFailure(c, interruptedTurnErr, ctx.Err() != nil)
					auditOpenAIReadFailure(c, account, OpenAIAttemptEvents(c), "", turnBilling.wsDiagnostic(turnResult.RequestID, &turnResult.Usage))
				}
				turnResult.SkipFailureBilling = turnBilling.skipEstimate() && !openAIUsageHasTokens(&turnResult.Usage)
				turnBilling = newOpenAIOverloadBilling(account)
				observedTurn = false
				bareOverloadWritten = false
				logOpenAIWSV2Passthrough(
					"relay_turn_completed account_id=%d turn=%d request_id=%s terminal_event=%s turn_requested_model=%s turn_upstream_model=%s duration_ms=%d first_token_ms=%d input_tokens=%d output_tokens=%d cache_read_tokens=%d",
					account.ID,
					turnNo,
					truncateOpenAIWSLogValue(turnResult.RequestID, openAIWSIDValueMaxLen),
					truncateOpenAIWSLogValue(turn.TerminalEventType, openAIWSLogValueMaxLen),
					truncateOpenAIWSLogValue(turnRequestModel, openAIWSLogValueMaxLen),
					truncateOpenAIWSLogValue(turnUpstreamModel, openAIWSLogValueMaxLen),
					turnResult.Duration.Milliseconds(),
					openAIWSFirstTokenMsForLog(turnResult.FirstTokenMs),
					turnResult.Usage.InputTokens,
					turnResult.Usage.OutputTokens,
					turnResult.Usage.CacheReadInputTokens,
				)
				if hooks != nil && hooks.AfterTurn != nil {
					turnErr := interruptedTurnErr
					if missingContext.canceled != nil {
						turnErr = missingContext.canceled
					} else if missingContext.rejected {
						turnResult.UpstreamTerminalEvent = "response.failed"
						turnErr = openAIMissingReasoningError()
					}
					hooks.AfterTurn(turnNo, turnResult, turnErr)
				}
			},
			BeforeClientWrite: func(msgType coderws.MessageType, payload []byte) {
				if missingContext.rejected {
					return
				}
				if msgType != coderws.MessageText && msgType != coderws.MessageBinary {
					return
				}
				eventType := strings.TrimSpace(gjson.GetBytes(payload, "type").String())
				if msgType == coderws.MessageText && isOpenAIWSTerminalEvent(eventType) {
					turnLifecycle.beginTerminalWrite()
				}
				s.bindOpenAIWSHTTPResponse(ctx, c, account, "", eventType, payload)
			},
			AfterClientWrite: func(msgType coderws.MessageType, payload []byte, writeErr error) {
				if msgType != coderws.MessageText {
					return
				}
				if missingContext.rejected {
					if writeErr == nil {
						markOpenAIWSClientVisibleFailure(c, gjson.GetBytes(payload, "type").String(), payload)
					}
					return
				}
				completedResponseID := ""
				if writeErr == nil {
					s.noteOpenAICodexTurnStateEvent(c, account, payload)
					eventType, responseID, _ := parseOpenAIWSEventEnvelope(payload)
					if strings.HasPrefix(eventType, "response.") && !strings.HasPrefix(eventType, "response.interrupt.") {
						missingContext.started = true
						if responseID != "" && (eventType == "response.created" || eventType == "response.in_progress") {
							missingContext.responseID = responseID
						}
					}
					if eventType == "error" && turnBilling.overloaded {
						bareOverloadWritten = true
					} else {
						markOpenAIWSClientVisibleFailure(c, eventType, payload)
					}
					if successfulOpenAIResponseAuthOwnerTerminal(eventType) {
						status := gjson.GetBytes(payload, "response.status").String()
						if status == "" || status == "completed" {
							completedResponseID = gjson.GetBytes(payload, "response.id").String()
							s.bindOpenAIResponseAuthOwner(ctx, c, account, completedResponseID)
						}
					}
				}
				if openAIWSPassthroughIsTerminalOutput(payload) {
					if rustCodexWS(upstreamConn) {
						confirmation.terminal(ctx, relayUpstreamFrameConn.businessWrites.Load(), uint64(completedTurns.Load()),
							writeErr == nil && missingContext.canceled == nil, payload, completedResponseID)
					}
					missingContext.pending = openAINativeWSMissingContext{}
					missingContext.responseID = ""
					missingContext.started = false
					missingContext.heldUsage = OpenAIUsage{}
					webSearchHistory.complete(completedResponseID, writeErr == nil)
					pendingRejectionModel.Store(nil)
					currentClientCreate.Store(nil)
					turnLifecycle.finishTerminalWrite(writeErr == nil, clientFrameConn.markTurnCompleted)
				}
			},
			BeforeRelayCancel: func(exit openaiwsv2.RelayExit) {
				if context.Cause(ctx) != nil {
					return
				}
				status, reason, ok := openAIWSPassthroughRelayClientClose(exit, int(completedTurns.Load()))
				if !ok {
					return
				}
				// Match the handler close path and stay within the WebSocket control
				// frame limit; an oversized reason makes coder/websocket skip the
				// close frame, leaving the client with EOF instead of the status code.
				reason = truncateString(reason, 120)
				_ = clientConn.Close(status, reason)
				_ = clientConn.CloseNow()
			},
			BeforeWriteClient: func(msgType coderws.MessageType, payload []byte, wroteDownstream bool) error {
				if missingContext.rejected {
					if cause := context.Cause(ctx); cause != nil {
						missingContext.canceled = cause
						return cause
					}
					recordOpenAIMissingReasoning(c, account, true, handshakeHeaders.Get("x-request-id"), "ws_error", 0, missingContext.pending.diagnosis)
					return nil
				}
				if msgType != coderws.MessageText {
					// Binary frames are passed through unchanged.
					if msgType == coderws.MessageBinary && bytes.Contains(payload, []byte(OpenAIModelUnavailableClientMessage)) {
						eventType := gjson.GetBytes(payload, "type").String()
						if (eventType == "error" || eventType == "response.failed") && openAIErrorHasFixedModelMessage(http.StatusBadRequest, payload) {
							cooldownForModelRejection()
						}
					}
					return nil
				}
				eventType, _, _ := parseOpenAIWSEventEnvelope(payload)
				if eventType == "response.created" {
					failureAccountSideEffectsApplied = false
				}
				if eventType == "error" || eventType == "response.failed" {
					cyberHit := markOpenAIWSV2PassthroughCyberPolicy(c, payload)
					if openAIWSModelUnavailableFrame(eventType, payload) {
						cooldownForModelRejection()
						return nil
					}
					if cyberHit {
						return nil
					}
				}
				errCodeRaw, errTypeRaw, errMsgRaw := parseOpenAIWSErrorEventFields(payload)
				var guard openAIResponseReplayGuard
				guard.Observe(payload, eventType)
				_, hardQuota := openAIQuotaSignal(account, http.StatusTooManyRequests, payload)
				quotaTerminal := eventType == "error" || (eventType == "response.failed" && hardQuota)
				isPreOutputRateLimit := quotaTerminal && !missingContext.pending.seen && !wroteDownstream && guard.CanReplay(c) && isOpenAIWSRateLimitError(errCodeRaw, errTypeRaw, errMsgRaw)
				_, failureModel := usageMeta.turnModels(initialUpstreamModel)
				if (eventType == "error" || eventType == "response.failed") && !failureAccountSideEffectsApplied && !isPreOutputRateLimit {
					failureAccountSideEffectsApplied = s.handleOpenAIWSFailureAccountSideEffects(ctx, account, failureModel, handshakeHeaders, payload)
				}
				if !isPreOutputRateLimit {
					return nil
				}
				s.persistOpenAIWSRateLimitSignal(ctx, account, handshakeHeaders, payload, errCodeRaw, errTypeRaw, errMsgRaw, failureModel)
				logOpenAIWSV2Passthrough(
					"relay_rate_limit_failover account_id=%d err_code=%s err_type=%s err_message=%s",
					account.ID,
					truncateOpenAIWSLogValue(errCodeRaw, openAIWSLogValueMaxLen),
					truncateOpenAIWSLogValue(errTypeRaw, openAIWSLogValueMaxLen),
					truncateOpenAIWSLogValue(errMsgRaw, openAIWSLogValueMaxLen),
				)
				if completedTurns.Load() > 0 {
					if hardQuota {
						failure := s.newOpenAIWSRateLimitFailoverError(account, nil, payload, errMsgRaw)
						if current := currentClientCreate.Load(); current != nil && !hasConnectionState.Load() {
							requestModel, _ := usageMeta.turnModels(initialRequestModel)
							retry := openAIWSIndependentRetryPayload(*current, requestModel)
							return newOpenAIWSCurrentTurnFailoverError(failure, retry)
						}
						return newOpenAIWSCurrentTurnFailoverError(failure, nil)
					}
					return NewOpenAIWSClientCloseError(
						coderws.StatusTryAgainLater,
						"upstream rate limit exceeded; please reconnect",
						errors.New("later passthrough turn was rate limited before output"),
					)
				}
				return s.newOpenAIWSRateLimitFailoverError(account, handshakeHeaders, payload, errMsgRaw)
			},
			OnTrace: func(event openaiwsv2.RelayTraceEvent) {
				logOpenAIWSV2Passthrough(
					"relay_trace account_id=%d stage=%s direction=%s msg_type=%s bytes=%d graceful=%v wrote_downstream=%v err=%s",
					account.ID,
					truncateOpenAIWSLogValue(event.Stage, openAIWSLogValueMaxLen),
					truncateOpenAIWSLogValue(event.Direction, openAIWSLogValueMaxLen),
					truncateOpenAIWSLogValue(event.MessageType, openAIWSLogValueMaxLen),
					event.PayloadBytes,
					event.Graceful,
					event.WroteDownstream,
					truncateOpenAIWSLogValue(event.Error, openAIWSLogValueMaxLen),
				)
			},
		},
	}
	relayResult, relayExit := openaiwsv2.RunEntry(relayInput)
	settledCancellation := missingContext.canceled != nil && openAIUsageHasTokens(&missingContext.heldUsage)
	// Only the relay reader owns the pending turn. It has exited at this point,
	// so a late terminal cannot race this one-shot partial settlement.
	if !settledCancellation && relayResult.InterruptedTurn != nil && GetOpsCyberPolicy(c) == nil {
		interruptedTurnErr = context.Canceled
		if relayExit != nil && relayExit.Stage == "read_upstream" && relayExit.Err != nil {
			interruptedTurnErr = relayExit.Err
		}
		relayInput.Options.OnTurnComplete(*relayResult.InterruptedTurn)
	} else if !settledCancellation && relayExit != nil && relayExit.Stage == "read_upstream" && (observedTurn || completedTurns.Load() == 0) {
		turnBilling.classifyReadFailure(c, relayExit.Err, ctx.Err() != nil)
		auditOpenAIReadFailure(c, account, OpenAIAttemptEvents(c), "", turnBilling.wsDiagnostic("", nil))
	}
	if settledCancellation {
		// The withheld error never reached the relay, so no terminal callback
		// could settle this metered turn. Do so once after its reader exits.
		turn := openaiwsv2.RelayTurnResult{RequestModel: relayResult.RequestModel}
		if completedTurns.Load() == 0 {
			turn.StartedAt = firstTurnStartedAt
			turn.Duration = relayResult.Duration
		}
		relayInput.Options.OnTurnComplete(turn)
	}
	if cause := context.Cause(ctx); cause != nil {
		if isOpenAIWSSessionPreempted(ctx) {
			return errOpenAIWSSessionPreempted
		}
		status := coderws.StatusGoingAway
		reason := "websocket request canceled"
		if errors.Is(cause, ErrOpenAIWSIngressLeaseLost) {
			status = coderws.StatusTryAgainLater
			reason = "websocket ingress capacity lease lost; please reconnect"
		}
		_ = clientConn.Close(status, reason)
		_ = clientConn.CloseNow()
		return NewOpenAIWSClientCloseError(status, reason, cause)
	}

	if missingContext.canceled != nil && relayExit == nil {
		// A peer close can end the relay's drain before settlement. Never
		// turn this withheld rejection into a zero-usage successful turn.
		return nil
	}
	if missingContext.rejected {
		// The relay has already settled this turn. Do not synthesize a second
		// AfterTurn callback for the connection retirement.
		return openAINativeWSMissingContextClose()
	}
	resultRequestModel, resultUpstreamModel := usageMeta.turnModels(relayResult.RequestModel)
	result := &OpenAIForwardResult{
		RequestID: relayResult.RequestID,
		Usage: OpenAIUsage{
			InputTokens:                 relayResult.Usage.InputTokens,
			ImageInputTokens:            relayResult.Usage.ImageInputTokens,
			OutputTokens:                relayResult.Usage.OutputTokens,
			CacheCreationInputTokens:    relayResult.Usage.CacheCreationInputTokens,
			CacheCreation30mInputTokens: relayResult.Usage.CacheCreation30mInputTokens,
			CacheCreation12hInputTokens: relayResult.Usage.CacheCreation12hInputTokens,
			CacheReadInputTokens:        relayResult.Usage.CacheReadInputTokens,
			ImageOutputTokens:           relayResult.Usage.ImageOutputTokens,
		},
		Model:                         resultRequestModel,
		UpstreamModel:                 openAIWSDifferentModel(resultRequestModel, resultUpstreamModel),
		UpstreamResponseModel:         relayResult.ResponseModel,
		UpstreamResponseModelConflict: relayResult.ResponseModelConflict,
		UpstreamResponseServiceTier:   normalizeObservedOpenAIServiceTier(relayResult.ResponseServiceTier),
		ServiceTier:                   usageMeta.serviceTier.Load(),
		ReasoningEffort:               usageMeta.reasoningEffort.Load(),
		RequestedReasoningEffort:      usageMeta.requestedReasoningEffort.Load(),
		Stream:                        true,
		OpenAIWSMode:                  true,
		UpstreamTerminalEvent:         normalizeOpenAIWSTerminalEvent(relayResult.TerminalEventType),
		ResponseHeaders:               cloneHeader(handshakeHeaders),
		Duration:                      relayResult.Duration,
		FirstTokenMs:                  relayResult.FirstTokenMs,
	}

	turnCount := int(completedTurns.Load())
	if relayExit == nil {
		logOpenAIWSV2Passthrough(
			"relay_completed account_id=%d request_id=%s terminal_event=%s duration_ms=%d c2u_frames=%d u2c_frames=%d dropped_frames=%d turns=%d",
			account.ID,
			truncateOpenAIWSLogValue(result.RequestID, openAIWSIDValueMaxLen),
			truncateOpenAIWSLogValue(relayResult.TerminalEventType, openAIWSLogValueMaxLen),
			result.Duration.Milliseconds(),
			relayResult.ClientToUpstreamFrames,
			relayResult.UpstreamToClientFrames,
			relayResult.DroppedDownstreamFrames,
			turnCount,
		)
		// 正常路径按 terminal 事件逐 turn 已回调；仅在零 turn 场景兜底回调一次。
		if turnCount == 0 && hooks != nil && hooks.AfterTurn != nil {
			if hooks.TurnStarted != nil {
				hooks.TurnStarted(1, time.Now().Add(-result.Duration))
			}
			hooks.AfterTurn(1, result, nil)
		}
		return nil
	}
	logOpenAIWSV2Passthrough(
		"relay_failed account_id=%d stage=%s wrote_downstream=%v err=%s duration_ms=%d c2u_frames=%d u2c_frames=%d dropped_frames=%d turns=%d",
		account.ID,
		truncateOpenAIWSLogValue(relayExit.Stage, openAIWSLogValueMaxLen),
		relayExit.WroteDownstream,
		truncateOpenAIWSLogValue(relayErrorText(relayExit.Err), openAIWSLogValueMaxLen),
		result.Duration.Milliseconds(),
		relayResult.ClientToUpstreamFrames,
		relayResult.UpstreamToClientFrames,
		relayResult.DroppedDownstreamFrames,
		turnCount,
	)

	relayErr := relayExit.Err
	var firstOutputTimeoutErr *openAIWSPassthroughFirstOutputTimeoutError
	if errors.As(relayErr, &firstOutputTimeoutErr) {
		deadline := firstOutputTimeoutErr.deadline
		// The relay ran over the WebSocket transport, so a missing managed
		// proxy is an unknown route (http.DefaultClient), not a direct one.
		wsProxyID, wsProxyName := opsUpstreamWSProxyAttribution(account)
		failoverErr := s.newOpenAIFirstOutputTimeoutError(
			ctx,
			c,
			account,
			wsProxyID,
			wsProxyName,
			deadline.startedAt,
			deadline.requestModel,
			deadline.reasoningEffort,
			deadline.timeout,
			"websocket_first_semantic_output",
			handshakeHeaders,
		)
		// A Rust write can already have reached the model before the
		// semantic output timer fires, even on the first turn.
		if turnCount == 0 && !relayExit.WroteDownstream && !rustCodexWS(upstreamConn) {
			relayErr = failoverErr
		} else {
			// The handler only retains the initial response.create across
			// account attempts. Replaying it after a later-turn timeout would
			// duplicate the first turn, so later turns end the client session.
			relayErr = NewOpenAIWSClientCloseError(
				coderws.StatusGoingAway,
				"upstream produced no semantic output; please reconnect",
				firstOutputTimeoutErr,
			)
		}
	}
	var activeTurnTimeoutErr *openAIWSPassthroughActiveTurnTimeoutError
	if errors.As(relayErr, &activeTurnTimeoutErr) {
		relayErr = NewOpenAIWSClientCloseError(
			coderws.StatusGoingAway,
			"upstream websocket read timeout; please reconnect",
			activeTurnTimeoutErr,
		)
	}
	if relayExit.Stage == "idle_timeout" {
		relayErr = NewOpenAIWSClientCloseError(
			coderws.StatusPolicyViolation,
			"client websocket idle timeout",
			relayErr,
		)
	}
	turnErr := wrapOpenAIWSIngressTurnError(
		relayExit.Stage,
		relayErr,
		relayExit.WroteDownstream,
	)
	if !settledCancellation && interruptedTurnErr == nil && hooks != nil && hooks.AfterTurn != nil {
		if hooks.TurnStarted != nil {
			hooks.TurnStarted(turnCount+1, time.Now().Add(-result.Duration))
		}
		hooks.AfterTurn(turnCount+1, nil, turnErr)
	}
	return turnErr
}

func openAIWSPassthroughRelayClientClose(exit openaiwsv2.RelayExit, completedTurns int) (coderws.StatusCode, string, bool) {
	var closeErr *OpenAIWSClientCloseError
	if errors.As(exit.Err, &closeErr) {
		return closeErr.StatusCode(), closeErr.Reason(), true
	}
	var activeTurnTimeoutErr *openAIWSPassthroughActiveTurnTimeoutError
	if errors.As(exit.Err, &activeTurnTimeoutErr) {
		return coderws.StatusGoingAway, "upstream websocket read timeout; please reconnect", true
	}
	var firstOutputTimeoutErr *openAIWSPassthroughFirstOutputTimeoutError
	if errors.As(exit.Err, &firstOutputTimeoutErr) {
		if completedTurns > 0 || exit.WroteDownstream {
			return coderws.StatusGoingAway, "upstream produced no semantic output; please reconnect", true
		}
		return 0, "", false
	}
	if !exit.Graceful && exit.Stage == "read_upstream" {
		return coderws.StatusInternalError, "upstream websocket proxy failed", true
	}
	return 0, "", false
}

func markOpenAIWSV2PassthroughCyberPolicy(c *gin.Context, payload []byte) bool {
	usage := OpenAIUsage{}
	parseOpenAIWSResponseUsageFromCompletedEvent(payload, &usage)
	return markOpenAICyberPolicyEvent(c, payload, http.StatusOK, &usage)
}

// openAIWSPassthroughDialResult describes the last actual upgrade attempt.
// A successful caller owns conn. On failure, dialErr retains the upstream
// response and cause separately from the relay's mapped error.
type openAIWSPassthroughDialResult struct {
	conn             openAIWSClientConn
	statusCode       int
	handshakeHeaders http.Header
	modelAttempt     openAIWSModelAttempt
	dialErr          *openAIWSDialError
	handshakeDigest  [32]byte
}

func (s *OpenAIGatewayService) dialOpenAIWSPassthrough(
	ctx context.Context,
	c *gin.Context,
	account *Account,
	wsURL string,
	headers http.Header,
	capturedSessionModel, initialUpstreamModel string,
	originalFirstClientMessage []byte,
	clientConn *coderws.Conn,
) (openAIWSPassthroughDialResult, error) {
	var result openAIWSPassthroughDialResult
	var err error
	proxyURL := resolveAccountProxyURL(account)

	dialer := s.getOpenAIWSPassthroughDialer()
	if dialer == nil {
		return result, errors.New("openai ws passthrough dialer is nil")
	}

	agentTaskRecoveryTried := false
	oauthRecoveryStep := 0
	var oauthCredentialOwner *Account
	var upstreamConn openAIWSClientConn
	var modelAttempt openAIWSModelAttempt
	statusCode := 0
	var handshakeHeaders http.Header
	var downstream *openAIWSInterruptClientReader
	var beforeFreshDial openAIWSFreshDialHook
	if originalFirstClientMessage != nil && account.IsOpenAIOAuth() {
		beforeFreshDial = s.nativeOpenAIWSEdgeDialHook(c, initialUpstreamModel, OpenAIWSIngressModePassthrough, headers)
	}
	for {
		var dialCredentialOwner *Account
		headers, dialCredentialOwner, err = s.refreshOpenAIWSAuthHeaders(ctx, account, headers)
		if err != nil {
			return result, fmt.Errorf("refresh ws authentication headers: %w", err)
		}
		dialCtx, cancelDial := context.WithTimeout(ctx, s.openAIWSDialTimeout())
		var edgeLease *openAIWSEdgeDialLease
		if beforeFreshDial != nil {
			edgeLease, err = beforeFreshDial(dialCtx, openAIWSFreshDialInfo{
				credentialOwner: dialCredentialOwner,
				Request:         openAIWSAcquireRequest{Account: account, WSURL: wsURL, ProxyURL: proxyURL, Headers: headers, sessionGeneration: openAIWSSessionGeneration(ctx)},
				Headers:         headers, Config: s.cfg, Dialer: dialer,
			})
			var pending *openAIWSEdgeWait
			if errors.As(err, &pending) {
				// After Upgrade, a peer close needs a socket read. Start the existing
				// single connection reader only on deferral. The relay and any later
				// bridge or account attempt consume its bounded lookahead in order.
				if downstream == nil && clientConn != nil && c != nil {
					downstream = openAIWSGetInterruptClientReader(c, clientConn, pending.opts.client)
					var stop context.CancelFunc
					ctx, stop = context.WithCancel(ctx)
					defer stop()
					defer context.AfterFunc(downstream.closed, stop)()
					// Preserve the current dial deadline while attaching peer cancellation
					// to this wait and any subsequent authentication or handshake.
					deadline, _ := dialCtx.Deadline()
					cancelDial()
					dialCtx, cancelDial = context.WithDeadline(ctx, deadline)
					if downstream.closed.Err() != nil {
						stop()
					}
				}
				err = pending.resume(dialCtx)
				if downstream != nil && downstream.closed.Err() != nil {
					err = context.Canceled
				}
				if err == nil {
					cancelDial()
					continue
				}
			}
			if err != nil {
				cancelDial()
				return result, err
			}
			if edgeLease != nil {
				dialCtx = edgeLease.Context()
			}
		}
		sentHeaders := cloneHeader(headers)
		attempted := s.openAIInferenceAuthAttemptAccount(dialCtx, account, sentHeaders)
		modelAttempt = openAIWSModelAttemptForDial(account, attempted, sentHeaders)
		upstreamConn, statusCode, handshakeHeaders, err = dialOpenAIWSForAccount(dialCtx, s.cfg, openAIWSAcquireRequest{
			passthrough: true, preconnect: originalFirstClientMessage == nil,
			reconnecting: oauthRecoveryStep > 0 || agentTaskRecoveryTried,
			edgeProbe:    edgeLease != nil && edgeLease.probe, edgeConfirm: edgeLease != nil && edgeLease.confirm,
			Account: codexAccountIdentitySource(c, account), WSURL: wsURL, ProxyURL: proxyURL,
		}, headers, dialer)
		if downstream != nil && downstream.closed.Err() != nil {
			cancelDial()
			edgeLease.Finish(context.Canceled, time.Now())
			if upstreamConn != nil {
				_ = upstreamConn.Close()
			}
			return result, context.Canceled
		}
		modelAttempt = modelAttempt.verified(upstreamConn, err)
		result = openAIWSPassthroughDialResult{
			conn:             upstreamConn,
			statusCode:       statusCode,
			handshakeHeaders: handshakeHeaders,
			modelAttempt:     modelAttempt,
		}
		if err == nil {
			edgeLease.Finish(nil, time.Now())
			cancelDial()
			if originalFirstClientMessage == nil {
				result.handshakeDigest = sourceHandshakeDigest(sentHeaders, wsURL, proxyURL, dialCredentialOwner)
			}
			recordOpenAIWSUpstreamMessageLimit(account.ID, handshakeHeaders)
			break
		}
		var handshakeErr *openAIWSHandshakeError
		responseBody := []byte(nil)
		if errors.As(err, &handshakeErr) && handshakeErr != nil {
			responseBody = handshakeErr.Body
		}
		dialErr := &openAIWSDialError{StatusCode: statusCode, ResponseHeaders: cloneHeader(handshakeHeaders), ResponseBody: responseBody, Err: err}
		edgeLease.Finish(dialErr, time.Now())
		dialErr.setEdgeRecovery(edgeLease)
		cancelDial()
		result.dialErr = dialErr
		if isOpenAIRequestScopedModelError(statusCode, responseBody) {
			s.cooldownOpenAIWSModelUnavailable(ctx, account, modelAttempt, initialUpstreamModel)
			recordOpenAIWSDialRejected(c, account, dialErr)
			return result, newOpenAIUpstreamFailoverError(statusCode, handshakeHeaders, responseBody, err.Error(), false)
		}
		if s.isAgentIdentityAccount(ctx, account) && isAgentIdentityTaskInvalidWSDialError(dialErr) && !agentTaskRecoveryTried {
			agentTaskRecoveryTried = true
			if recoveryErr := s.recoverAgentIdentityTask(ctx, account, account.GetCredential("task_id")); recoveryErr != nil {
				return result, fmt.Errorf("agent identity task recovery failed: %w", recoveryErr)
			}
			continue
		}
		if statusCode == http.StatusUnauthorized {
			if p := s.openAITokenProvider; p != nil {
				p.refreshAPI.rejectVerifiedOpenAIAccess(dialCredentialOwner, sentHeaders.Get("Authorization"))
			}
			if oauthRecoveryStep < 2 {
				var recovered bool
				if oauthRecoveryStep == 0 {
					headers, oauthCredentialOwner, recovered = s.reloadOpenAIOAuthHeaders(ctx, account, sentHeaders)
				} else {
					headers, oauthCredentialOwner, recovered = s.recoverOpenAIOAuthHeaders(ctx, oauthCredentialOwner, sentHeaders)
				}
				oauthRecoveryStep++
				if recovered {
					continue
				}
			} else if oauthCredentialOwner != nil && s.openAITokenProvider != nil && openAIWSDialAuthAttemptUnchanged(dialErr) {
				s.recordOpenAIInferenceUnauthorizedAfterRefresh(ctx, oauthCredentialOwner, strings.TrimPrefix(sentHeaders.Get("Authorization"), "Bearer "), attempted)
			}
			if openAIWSDialAuthAttemptUnchanged(dialErr) {
				s.recordOpenAIInferenceUnauthorized(ctx, attempted, dialErr.ResponseBody)
			}
		}
		logOpenAIWSV2Passthrough(
			"relay_dial_failed account_id=%d status_code=%d err=%s",
			account.ID,
			statusCode,
			truncateOpenAIWSLogValue(err.Error(), openAIWSLogValueMaxLen),
		)
		s.handleOpenAIWSDialTransientFailure(ctx, account, capturedSessionModel, dialErr)
		recordOpenAIWSDialRejected(c, account, dialErr)
		if statusCode == http.StatusTooManyRequests {
			s.handleOpenAIAccountUpstreamError(ctx, account, http.StatusTooManyRequests, handshakeHeaders, dialErr.ResponseBody, capturedSessionModel)
			return result, s.newOpenAIAccountFailoverError(account, dialErr.StatusCode, handshakeHeaders, dialErr.ResponseBody, err.Error(), false, false)
		}
		// The relay has not started: the handler can replay the first frame on
		// another account instead of closing with "authentication failed".
		if statusCode == http.StatusForbidden {
			return result, s.newOpenAIWSDialForbiddenFailoverError(ctx, account, capturedSessionModel, dialErr)
		}
		if action := openAIWSSessionFallbackActionFor(classifyOpenAIWSAcquireError(dialErr)); action.capability {
			s.markOpenAIWSSessionDisabled(resolveOpenAIWSSessionScope(c, account, originalFirstClientMessage), action.reason)
		}
		return result, s.mapOpenAIWSPassthroughDialError(err, statusCode, handshakeHeaders)
	}
	return result, nil
}

func (s *OpenAIGatewayService) mapOpenAIWSPassthroughDialError(
	err error,
	statusCode int,
	handshakeHeaders http.Header,
) error {
	if err == nil {
		return nil
	}
	wrappedErr := err
	var dialErr *openAIWSDialError
	if !errors.As(err, &dialErr) {
		var handshakeErr *openAIWSHandshakeError
		var responseBody []byte
		if errors.As(err, &handshakeErr) && handshakeErr != nil {
			responseBody = append([]byte(nil), handshakeErr.Body...)
		}
		wrappedErr = &openAIWSDialError{
			StatusCode:      statusCode,
			ResponseHeaders: cloneHeader(handshakeHeaders),
			ResponseBody:    responseBody,
			Err:             err,
		}
	}

	if errors.Is(err, context.Canceled) {
		return err
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return NewOpenAIWSClientCloseError(
			coderws.StatusTryAgainLater,
			"upstream websocket connect timeout",
			wrappedErr,
		)
	}
	if statusCode == http.StatusTooManyRequests {
		return NewOpenAIWSClientCloseError(
			coderws.StatusTryAgainLater,
			"upstream websocket is busy, please retry later",
			wrappedErr,
		)
	}
	if statusCode == http.StatusUnauthorized || statusCode == http.StatusForbidden {
		return NewOpenAIWSClientCloseError(
			coderws.StatusPolicyViolation,
			"upstream websocket authentication failed",
			wrappedErr,
		)
	}
	if statusCode >= http.StatusBadRequest && statusCode < http.StatusInternalServerError {
		return NewOpenAIWSClientCloseError(
			coderws.StatusPolicyViolation,
			"upstream websocket handshake rejected",
			wrappedErr,
		)
	}
	return fmt.Errorf("openai ws passthrough dial: %w", wrappedErr)
}

func openaiwsv2RelayMessageTypeName(msgType coderws.MessageType) string {
	switch msgType {
	case coderws.MessageText:
		return "text"
	case coderws.MessageBinary:
		return "binary"
	default:
		return fmt.Sprintf("unknown(%d)", msgType)
	}
}

func relayErrorText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// openAIWSFirstTokenEventFunc applies the configured TTFT mode to WebSocket
// events so they report first-token time on the same basis as SSE streams.
// codex.* frames are WebSocket-only out-of-band events, not model output.
func openAIWSFirstTokenEventFunc(mode string) func(eventType string, message []byte) bool {
	return func(eventType string, message []byte) bool {
		if strings.HasPrefix(strings.TrimSpace(eventType), "codex.") {
			return false
		}
		return openAIStreamDataStartsTTFT(string(message), eventType, false, mode)
	}
}

func openAIWSFirstTokenMsForLog(firstTokenMs *int) int {
	if firstTokenMs == nil {
		return -1
	}
	return *firstTokenMs
}

func logOpenAIWSV2Passthrough(format string, args ...any) {
	logger.LegacyPrintf(
		"service.openai_ws_v2",
		"[OpenAI WS v2 passthrough] %s "+format,
		append([]any{openaiWSV2PassthroughModeFields}, args...)...,
	)
}
