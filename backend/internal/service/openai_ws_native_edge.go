package service

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/tidwall/gjson"
)

// A native session may recover only before its first frame has ever reached
// upstream. Keep the admitted passthrough frame intact across the transport
// change. In particular, do not re-run mapping, policy or tool aliasing.
type openAIWSPassthroughEdgeBridge struct {
	payload                  []byte
	originalModel            string
	requestedReasoningEffort *string
	failure                  *UpstreamFailoverError
}

func (*openAIWSPassthroughEdgeBridge) Error() string {
	return "use admitted websocket frame for HTTP recovery"
}

// The pool serves every WS credential kind. The edge hook and preconnect
// have narrower eligibility and must never be enabled based on this digest.
// An incomplete identity gets a private scope instead of the shared empty key.
func openAIWSOAuthReuseScope(c *gin.Context, account *Account, url, proxy, model, protocol string) string {
	if c == nil || account == nil || account.ID <= 0 || strings.TrimSpace(url) == "" ||
		strings.TrimSpace(model) == "" || strings.TrimSpace(protocol) == "" {
		return uuid.NewString()
	}
	key := getAPIKeyFromContext(c)
	if key == nil || key.ID <= 0 || key.UserID <= 0 {
		return uuid.NewString()
	}
	groupID, ok := openAIWSEffectiveGroupID(key)
	if !ok {
		return uuid.NewString()
	}
	// The selected account controls the dial profile, even when its bearer
	// is resolved from another credential owner. Extra is not part of the
	// credential revision, so bind this transport setting separately.
	var profile string
	if account.UsesOpenAICodexProtocol() {
		profile = codexWireTLSProfileName(account)
	}
	return hashOpenAIWSEdgeDialParts(strconv.FormatInt(key.UserID, 10), strconv.FormatInt(key.ID, 10),
		strconv.FormatInt(groupID, 10), strconv.FormatInt(account.ID, 10), account.Platform, account.Type,
		url, proxy, strings.TrimSpace(model), protocol, profile)
}

// Agent Identity signs a fresh assertion only at dial time. Verify that the
// actual timestamped assertion belongs to the current task and signing key
// before replacing it with their stable local identity for pool lookup.
func openAIWSAgentAssertionMatches(account *Account, authorization string) bool {
	encoded, ok := strings.CutPrefix(authorization, "AgentAssertion ")
	if !ok {
		return false
	}
	envelope, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil {
		return false
	}
	key, err := agentIdentityKeyFromAccount(account)
	if err != nil || key.taskID == "" {
		return false
	}
	fields := gjson.ParseBytes(envelope)
	if fields.Get("agent_runtime_id").String() != key.runtimeID || fields.Get("task_id").String() != key.taskID {
		return false
	}
	timestamp := fields.Get("timestamp").String()
	if _, err := time.Parse(time.RFC3339, timestamp); err != nil {
		return false
	}
	signature, err := base64.StdEncoding.DecodeString(fields.Get("signature").String())
	message := []byte(key.runtimeID + ":" + key.taskID + ":" + timestamp)
	return err == nil && ed25519.Verify(key.privateKey.Public().(ed25519.PublicKey), message, signature)
}

// Use a separate registry namespace for native ingress and HTTP-originated
// requests. The pool invokes this only after failing to find a reusable socket.
// A blocked unsafe turn receives a retry hint, never an inferred HTTP request.
func (s *OpenAIGatewayService) nativeOpenAIWSEdgeDialHook(c *gin.Context, model, mode string, initial http.Header) openAIWSFreshDialHook {
	if c == nil || strings.TrimSpace(model) == "" {
		return nil
	}
	hook := s.openAIWSEdgeDialHook(getAPIKeyFromContext(c), hashOpenAIWSEdgeDialParts("native", mode, model), true)
	if hook == nil {
		return nil
	}
	identity := func(h http.Header) string {
		return hashOpenAIWSEdgeDialParts(h.Get("Authorization"), h.Get("Chatgpt-Account-Id"))
	}
	expected := identity(initial)
	return func(ctx context.Context, info openAIWSFreshDialInfo) (*openAIWSEdgeDialLease, error) {
		// An in-place refresh belongs to the ordinary WS recovery path. Do not
		// fall back using the entry token after authenticating with a different one.
		if identity(info.Headers) != expected {
			return nil, nil
		}
		info.native = true
		info.nativeModel = model
		return hook(ctx, info)
	}
}

func openAIWSNativeEdgeBackoffError(detail *OpenAIWSRecoveryDetail) *UpstreamFailoverError {
	return &UpstreamFailoverError{WSRecovery: detail, StatusCode: http.StatusServiceUnavailable, Reason: OpenAIWSEdgeForbiddenReason, Scope: GatewayFailureScopeRequest}
}

// HTTP Responses always generates output. Never strip a WS-only prewarm
// flag and then send a paid inference, including on an existing bridge.
func openAIWSBridgeNonGenerating(body []byte) bool {
	return openAIWSBridgePrewarm(body, false)
}

func openAIWSBridgePrewarm(body []byte, allowOmittedInput bool) bool {
	root := parseRawJSONView(body)
	if value := root.Get("generate"); value.Exists() && value.Type != gjson.True {
		return true
	}
	if root.Get("request_kind").Str == "prewarm" || collectCodexTurnEvidence(root.Get("client_metadata"), nil, root).RequestKind == "prewarm" {
		return true
	}
	if root.Get("previous_response_id").Str != "" || root.Get("conversation").Exists() {
		return false
	}
	input := root.Get("input")
	if !input.Exists() {
		return !allowOmittedInput
	}
	return (input.IsArray() && !input.Get("0").Exists()) || (input.Type == gjson.String && strings.TrimSpace(input.Str) == "")
}

func (s *OpenAIGatewayService) canBridgeNativeOpenAIWSEdge(ctx context.Context, c *gin.Context, account *Account, hooks *OpenAIWSIngressHooks, raw, admitted []byte) bool {
	return s.nativeOpenAIWSBridgeDenied(ctx, c, account, hooks, raw, admitted) == ""
}

func (s *OpenAIGatewayService) nativeOpenAIWSBridgeBudgetExpired(hooks *OpenAIWSIngressHooks, admitted []byte) bool {
	if hooks == nil || hooks.InitialTurnStartedAt.IsZero() {
		return false
	}
	budget := s.openAIFirstOutputTimeout(gjson.GetBytes(admitted, "reasoning.effort").String())
	return budget > 0 && time.Since(hooks.InitialTurnStartedAt) >= budget
}

func (s *OpenAIGatewayService) nativeOpenAIWSBridgeDenied(ctx context.Context, c *gin.Context, account *Account, hooks *OpenAIWSIngressHooks, raw, admitted []byte) string {
	if ctx.Err() != nil || c == nil || c.Request == nil || IsResponseCommitted(c) || !(&openAIResponseReplayGuard{}).CanReplay(c) {
		return "replay_unsafe"
	}
	if account == nil || !account.IsOpenAIOAuth() || account.IsOpenAIAgentIdentity() {
		return "account_ineligible"
	}
	if c.GetHeader(openAIWSTurnStateHeader) != "" {
		return "continuation"
	}
	// Both the original and final frames must establish a complete root. Never
	// let a normalization pass erase evidence of a prewarm, anchor or tool result.
	for _, body := range [][]byte{raw, admitted} {
		if openAIWSBridgeNonGenerating(body) {
			return "prewarm"
		}
		root := parseRawJSONView(body)
		if root.Get("previous_response_id").Exists() || root.Get("conversation").Exists() || root.Get("client_metadata."+openAIWSTurnStateHeader).Exists() || root.Get("turn_state").Exists() {
			return "continuation"
		}
		if hooks != nil && hooks.SkipInitialEdgeBridge {
			return "retry_or_preconnect"
		}
		if !s.openAIWSHTTPBridgeEnabled() || s.httpUpstream == nil {
			return "bridge_disabled"
		}
		proof := AnalyzeOpenAIContinuationReplayProof(body)
		if proof.HasToolOutput || proof.Calls != 0 || openAIResponsesHasWebSearchHistory(body) {
			return "tool_history"
		}
		if proof.Verdict != OpenAIContinuationProofNoDependency || proof.HasPreviousResponseID || proof.HasConversation || proof.HasItemReference || proof.HasOpaqueState || !ResponsesWSBridgeReplayInputFits(body, ResponsesWSBridgeHistoryLimit) {
			return "unproven_history"
		}
		if root.Get("type").Str != "response.create" || strings.TrimSpace(root.Get("model").Str) == "" || root.Get("stop").Exists() || root.Get("background").Bool() || root.Get("store").Bool() {
			return "protocol_mismatch"
		}
		if stream := root.Get("stream"); stream.Exists() && stream.Type != gjson.True {
			return "protocol_mismatch"
		}
		for _, p := range []string{"usage", "tool_usage", "output", "response.usage", "response.tool_usage", "response.output"} {
			if root.Get(p).Exists() {
				return "execution_evidence"
			}
		}
	}
	if s.nativeOpenAIWSBridgeBudgetExpired(hooks, admitted) {
		return "budget_exhausted"
	}
	return ""
}

// A bridge denial is intentionally conservative. A business-attempt
// exemption requires positive evidence, independent of client metadata.
func openAIWSNonGeneratingPrewarm(body []byte) bool {
	root := parseRawJSONView(body)
	if root.Get("generate").Type != gjson.False {
		return false
	}
	input := root.Get("input")
	return input.IsArray() && !input.Get("0").Exists() && !root.Get("previous_response_id").Exists() &&
		!root.Get("conversation").Exists() && openAIUnambiguousJSONObject(body)
}
