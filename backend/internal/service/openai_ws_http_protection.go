package service

import (
	"context"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

// This proof only gates the new early HTTP decisions. The ordinary transport
// fallback still applies its own replay, ownership and upstream deadline rules.
// Only a positive decision crosses normalization, never the original payload.
type openAIWSHTTPRootKey struct{}

func openAIWSHTTPRoot(body []byte, proof OpenAIContinuationReplayProof) bool {
	if proof.Verdict != OpenAIContinuationProofNoDependency || proof.HasPreviousResponseID ||
		proof.HasConversation || proof.HasOpaqueState || proof.HasItemReference || proof.HasToolOutput ||
		proof.HasCodexExecNotification || proof.ToolContextUnproven || proof.Calls != 0 || proof.Outputs != 0 ||
		len(body) > ResponsesWSBridgeHistoryLimit || !ResponsesWSBridgeReplayInputFits(body, ResponsesWSBridgeHistoryLimit) {
		return false
	}
	// The existing replay proof already excludes invalid or duplicate
	// JSON. Inspect the envelope in one pass rather than rescanning a
	// potentially large input once per optional field.
	valid, model, input := true, false, false
	parseRawJSONView(body).ForEach(func(k, v gjson.Result) bool {
		switch k.Str {
		case "model":
			model = strings.TrimSpace(v.Str) != ""
		case "input":
			input = (v.IsArray() && v.Get("0").Exists()) || (v.Type == gjson.String && strings.TrimSpace(v.Str) != "")
		case "generate":
			valid = v.Type == gjson.True
		case "request_kind":
			valid = v.Str != "prewarm"
		case "client_metadata":
			valid = v.IsObject() && !v.Get(openAIWSTurnStateHeader).Exists() &&
				collectCodexTurnEvidence(v, nil, gjson.Result{}).RequestKind != "prewarm"
		case "store", "background":
			valid = v.Type == gjson.False
		case "type":
			valid = v.Str == "response.create"
		case "stream":
			valid = v.Type == gjson.True || v.Type == gjson.False
		case "previous_response_id", "conversation", "turn_state", "stop", "usage", "tool_usage", "output", "response":
			valid = false
		}
		return valid
	})
	return valid && model && input && !openAIResponsesHasWebSearchHistory(body)
}

func openAIWSHTTPFresh(ctx context.Context, c *gin.Context, account *Account, attempt int, body []byte) bool {
	if attempt != 1 || ctx.Err() != nil || c == nil || c.Request == nil || account == nil ||
		!account.IsOpenAIOAuth() || account.IsOpenAIAgentIdentity() || ctx.Value(openAIWSHTTPRootKey{}) != true ||
		c.GetHeader(openAIWSTurnStateHeader) != "" || IsResponseCommitted(c) || openAIStreamClientOutputStarted(c, false) ||
		(c.Writer != nil && c.Writer.Written()) || !(&openAIResponseReplayGuard{}).CanReplay(c) {
		return false
	}
	if b, _ := ctx.Value(openAIRecoveryKey{}).(*OpenAIRecoveryBudget); b != nil {
		b.mu.Lock()
		fresh := b.sends == 0 && b.retries == 0 && b.failure == nil && (b.client == nil || b.client.Err() == nil)
		b.mu.Unlock()
		if !fresh {
			return false
		}
	}
	return openAIWSHTTPRoot(body, AnalyzeOpenAIContinuationReplayProof(body))
}
