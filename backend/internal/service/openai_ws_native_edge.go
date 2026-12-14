package service

import (
	"context"

	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

// A native session may recover only before its first frame has ever reached
// upstream. Keep the admitted passthrough frame intact across the transport
// change. In particular, do not re-run mapping, policy or tool aliasing.
type openAIWSPassthroughEdgeBridge struct {
	payload                  []byte
	originalModel            string
	requestedReasoningEffort *string
}

func (*openAIWSPassthroughEdgeBridge) Error() string {
	return "use admitted websocket frame for HTTP recovery"
}

// Keep healthy socket reuse scoped to the authenticated caller and the same
// egress. This digest is local pool state, never a header or a metric label.
func openAIWSOAuthReuseScope(c *gin.Context, account *Account, url, proxy string) string {
	if c == nil || account == nil || !account.IsOpenAIOAuth() || account.IsOpenAIAgentIdentity() {
		return ""
	}
	key := getAPIKeyFromContext(c)
	if key == nil || key.ID <= 0 || key.UserID <= 0 {
		return ""
	}
	return hashOpenAIWSEdgeDialParts(strconv.FormatInt(key.UserID, 10), strconv.FormatInt(key.ID, 10), strconv.FormatInt(getOpenAIGroupIDFromContext(c), 10), url, proxy)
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
		return hook(ctx, info)
	}
}

func openAIWSNativeEdgeBackoffError() *UpstreamFailoverError {
	return &UpstreamFailoverError{StatusCode: http.StatusServiceUnavailable, Reason: OpenAIWSEdgeForbiddenReason, Scope: GatewayFailureScopeRequest}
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
	if !s.openAIWSHTTPBridgeEnabled() || s.httpUpstream == nil || account == nil || !account.IsOpenAIOAuth() || account.IsOpenAIAgentIdentity() ||
		ctx.Err() != nil || c == nil || c.Request == nil || !(&openAIResponseReplayGuard{}).CanReplay(c) || c.GetHeader(openAIWSTurnStateHeader) != "" ||
		(hooks != nil && hooks.SkipInitialEdgeBridge) {
		return false
	}
	if hooks != nil && !hooks.InitialTurnStartedAt.IsZero() {
		if budget := s.openAIFirstOutputTimeout(gjson.GetBytes(admitted, "reasoning.effort").String()); budget > 0 && time.Since(hooks.InitialTurnStartedAt) >= budget {
			return false
		}
	}
	// Both the original and final frames must establish a complete root. Never
	// let a normalization pass erase evidence of a prewarm, anchor or tool result.
	for _, body := range [][]byte{raw, admitted} {
		proof := AnalyzeOpenAIContinuationReplayProof(body)
		if proof.Verdict != OpenAIContinuationProofNoDependency || proof.HasPreviousResponseID || proof.HasConversation || proof.HasItemReference || proof.HasOpaqueState || proof.HasToolOutput || proof.Calls != 0 ||
			openAIResponsesHasWebSearchHistory(body) || !ResponsesWSBridgeReplayInputFits(body, ResponsesWSBridgeHistoryLimit) {
			return false
		}
		root := parseRawJSONView(body)
		if root.Get("type").Str != "response.create" || strings.TrimSpace(root.Get("model").Str) == "" ||
			root.Get("stop").Exists() || root.Get("background").Bool() || root.Get("store").Bool() ||
			root.Get("client_metadata."+openAIWSTurnStateHeader).Exists() || root.Get("turn_state").Exists() ||
			openAIWSBridgeNonGenerating(body) {
			return false
		}
		if stream := root.Get("stream"); stream.Exists() && stream.Type != gjson.True {
			return false
		}
	}
	return true
}
