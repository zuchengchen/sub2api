package service

import (
	"bytes"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// repairOpenAIMissingReasoningItem works on the rejected outbound request.
// The caller must establish the rejection, the same credential and conversation
// owner, no prior work or delivery, and the retry budget. A local history proof
// cannot establish any of those conditions.
func repairOpenAIMissingReasoningItem(body []byte, rejectedID string, source []byte) ([]byte, bool, error) {
	target := openAIMissingReasoningTarget(body, rejectedID, true)
	if target < 0 {
		return nil, false, nil
	}
	// OAuth may move the item when it prepends instructions. Match its ID
	// and ciphertext on both sides of that transformation. An omitted store
	// can become false, but a dropped anchor must never authorize a replay.
	if !bytes.Equal(source, body) {
		before := openAIMissingReasoningTarget(source, rejectedID, false)
		if before < 0 || gjson.GetBytes(source, fmt.Sprintf("input.%d.encrypted_content", before)).Str !=
			gjson.GetBytes(body, fmt.Sprintf("input.%d.encrypted_content", target)).Str {
			return nil, false, nil
		}
	}
	// Delete only the optional ID. Keep ciphertext, text, opaque extensions,
	// tool pairs, numeric precision and field order byte-for-byte.
	repaired, err := sjson.DeleteBytes(body, fmt.Sprintf("input.%d.id", target))
	if err != nil {
		return nil, false, fmt.Errorf("remove rejected reasoning item ID: %w", err)
	}
	if len(repaired) >= len(body) || !gjson.ValidBytes(repaired) || gjson.GetBytes(repaired, fmt.Sprintf("input.%d.id", target)).Exists() {
		return nil, false, nil
	}
	return repaired, true, nil
}

func openAIMissingReasoningTarget(body []byte, rejectedID string, wire bool) int {
	if !strings.HasPrefix(rejectedID, "rs_") || len(rejectedID) <= len("rs_") || len(rejectedID) > openAIContinuationProofMaxID {
		return -1
	}

	// This proof also bounds JSON depth, size and item count, rejects duplicate
	// keys and IDs, and checks tool order, kind and identity. Named standalone
	// outputs can be valid delegation inputs but do not prove a complete pair.
	proof := analyzeOpenAIContinuationReplayProof(body, true)
	if !openAIContinuationProofPermitsReplay(proof) || proof.HasPreviousResponseID || proof.HasConversation ||
		proof.HasItemReference || proof.Calls != proof.Outputs || (proof.HasToolOutput && !proof.ToolOutputContextCovered) {
		return -1
	}
	root := responsesCacheDiagnosticObject(parseRawJSONView(body))
	if ((wire || root["store"].Exists()) && root["store"].Type != gjson.False) || !root["input"].IsArray() ||
		(root["type"].Exists() && root["type"].Str != "response.create") ||
		(root["generate"].Exists() && root["generate"].Type != gjson.True) ||
		(root["background"].Exists() && root["background"].Type != gjson.False) {
		return -1
	}
	// Reject explicit anchors even when empty. Never turn a delta, wrapped
	// request or server-side prompt into a fresh conversation.
	for _, field := range []string{"previous_response_id", "conversation", "conversation_id", "response_id", "previous_item_id",
		"response", "prompt", "messages", "input_delta", "delta", "incremental", "continuation_token"} {
		if _, present := root[field]; present {
			return -1
		}
	}

	target := openAIMissingReasoningInputTarget(root["input"], rejectedID)
	if target < 0 || openAIMissingReasoningIDCount(parseRawJSONView(body), rejectedID) != 1 {
		return -1
	}
	return target
}

// The same-owner proof has already established the item and tool schemas.
// It also permits some histories that are insufficient for this repair, such
// as a tool-only request, hosted results or an opaque but unfinished item.
func openAIMissingReasoningInputTarget(input gjson.Result, rejectedID string) int {
	target := -1
	hasUserText := false
	for index, item := range input.Array() {
		fields := responsesCacheDiagnosticObject(item)
		if fields == nil {
			return -1
		}
		kind := fields["type"].Str
		if openAIContinuationProofToolDirection(kind) != 0 {
			continue
		}
		// A passive item carrying call data has conflicting identities.
		if fields["call_id"].Exists() || fields["arguments"].Exists() || fields["output"].Exists() {
			return -1
		}
		switch kind {
		case "", "message":
			if fields["role"].Str == "user" && openAIMissingReasoningHasUserText(fields["content"]) {
				hasUserText = true
			}
		case "reasoning":
			if fields["role"].Exists() || !responsesStatelessCacheInlineReasoning(item, fields) ||
				!openAIMissingReasoningContentComplete(fields["content"]) ||
				(fields["status"].Exists() && fields["status"].Str != "completed") ||
				(fields["encrypted_content"].Exists() && strings.TrimSpace(fields["encrypted_content"].Str) == "") {
				return -1
			}
			if fields["id"].Str == rejectedID {
				if target >= 0 || !keepOpenAIReasoningReplayID(rejectedID, fields["encrypted_content"].Str, fields["status"].Value()) {
					return -1
				}
				target = index
			}
		case "additional_tools", "configuration_update":
			// Complete inline declarations were checked by the proof.
		default:
			return -1
		}
	}
	if !hasUserText {
		return -1
	}
	return target
}

func openAIMissingReasoningHasUserText(content gjson.Result) bool {
	if content.Type == gjson.String {
		return strings.TrimSpace(content.Str) != ""
	}
	hasText := false
	content.ForEach(func(_, part gjson.Result) bool {
		hasText = part.Get("type").Str == "input_text" && strings.TrimSpace(part.Get("text").Str) != ""
		return !hasText
	})
	return hasText
}

func openAIMissingReasoningContentComplete(content gjson.Result) bool {
	if content.Type == gjson.Null {
		return true
	}
	if !content.IsArray() {
		return false
	}
	valid := true
	content.ForEach(func(_, part gjson.Result) bool {
		valid = part.Get("type").Str == "reasoning_text" && part.Get("text").Type == gjson.String
		return valid
	})
	return valid
}

// Unknown extensions can also point to the removed ID. Check complete decoded
// values, including escaped strings, without interpreting JSON embedded in text.
func openAIMissingReasoningIDCount(value gjson.Result, id string) int {
	if value.Type != gjson.JSON {
		if value.Type == gjson.String && value.Str == id {
			return 1
		}
		return 0
	}
	count := 0
	value.ForEach(func(key, child gjson.Result) bool {
		if key.Str == id {
			count++
		}
		count += openAIMissingReasoningIDCount(child, id)
		return count <= 1
	})
	return count
}

const openAIMissingReasoningSourceKey = "openai_missing_reasoning_source"

type openAIMissingReasoningSource struct {
	body          []byte
	owner         openAIOAuthOwner
	userID, keyID int64
}

// SetOpenAIResponsesReplaySource retains a read-only view before any handler
// transformations. Never use a compatibility projection to prove completeness.
func SetOpenAIResponsesReplaySource(c *gin.Context, body []byte) {
	c.Set(openAIMissingReasoningSourceKey, &openAIMissingReasoningSource{body: body})
}

// Bind once per inbound request, before normalization and account failover.
func (s *OpenAIGatewayService) bindMissingReasoningSource(c *gin.Context, account *Account, body []byte) {
	if s == nil || s.cfg == nil || !s.cfg.Gateway.OpenAIMissingReasoningRecoveryEnabled || c == nil ||
		c.Request == nil || c.Request.Method != http.MethodPost || isOpenAIResponsesCompactPath(c) {
		return
	}
	value, _ := c.Get(openAIMissingReasoningSourceKey)
	source, _ := value.(*openAIMissingReasoningSource)
	if source == nil {
		source = &openAIMissingReasoningSource{body: body}
		c.Set(openAIMissingReasoningSourceKey, source)
	}
	if source.owner.accountID != 0 || len(source.body) == 0 {
		return
	}
	source.owner = openAIOAuthOwnerForAccount(account)
	source.userID, source.keyID = openAIResponseDownstreamOwner(c)
	if source.owner.accountID <= 0 || source.userID <= 0 || source.keyID <= 0 {
		source.body = nil
	}
}

// Only POST Responses readers opt in. A transport retry must stay inside the
// existing account and token loop. Native WS and protocol adapters never opt in.
func (s *OpenAIGatewayService) openAIResponsesRetryState(c *gin.Context, account *Account, body []byte) *openAIResponsesRejectedFieldRetryState {
	state := openAIResponsesRejectedFieldRetryStateForRequest(c, body)
	if c == nil {
		return state
	}
	value, _ := c.Get(openAIMissingReasoningSourceKey)
	source, _ := value.(*openAIMissingReasoningSource)
	if source != nil && len(source.body) > 0 && source.owner.accountID > 0 && source.owner == openAIOAuthOwnerForAccount(account) {
		state.missingReasoningSource = func() []byte {
			userID, keyID := openAIResponseDownstreamOwner(c)
			if userID != source.userID || keyID != source.keyID || source.owner != openAIOAuthOwnerForAccount(account) ||
				c.GetBool("openai_ws_auto_incremental_attempted") || c.GetBool("openai_ws_auto_incremental_replay") ||
				s.openAICodexTurnStateHasDifferentOwner(c, account, strings.TrimSpace(c.GetHeader(openAICodexTurnStateHeader))) ||
				s.openAICodexTurnStateHasDifferentOwner(c, account, strings.TrimSpace(gjson.GetBytes(source.body, "client_metadata."+openAICodexTurnStateHeader).Str)) {
				return nil
			}
			return source.body
		}
	}
	return state
}

func (state *openAIResponsesRejectedFieldRetryState) checkMissingReasoningOwner(account *Account, resp *http.Response) {
	if state.missingReasoningSource == nil {
		return
	}
	// A plugin's input or an unattached response cannot identify the
	// credential that actually received the rejected request.
	attempt, tracked := openAIInferenceHTTPAttempt(resp)
	if !tracked || !sameOpenAIOAuthOwner(account, attempt.account) || resp.Request.Context().Value(openAIModelUnverifiedResponseKey{}) != nil {
		state.missingReasoningSource = nil
	}
}

func (state *openAIResponsesRejectedFieldRetryState) repairMissingReasoning(c *gin.Context, body, payload []byte, id string) []byte {
	if state == nil || state.missingReasoningSource == nil || c == nil || c.Writer == nil || c.Writer.Written() ||
		IsResponseCommitted(c) || openAIStreamClientOutputStarted(c, false) {
		return nil
	}
	var guard openAIResponseReplayGuard
	guard.Observe(payload, "response.failed")
	upstream, ok := normalizeOpenAIUpstreamError(payload)
	if !ok || !guard.CanRepairMissingReasoning(c) {
		return nil
	}
	if match := openAIMissingReasoningParamPattern.FindStringSubmatch(upstream.Param); len(match) == 2 && match[1] != "" {
		index, err := strconv.Atoi(match[1])
		if err != nil || gjson.GetBytes(body, fmt.Sprintf("input.%d.id", index)).Str != id {
			return nil
		}
	}
	next, changed, err := repairOpenAIMissingReasoningItem(body, id, state.missingReasoningSource())
	if err != nil || !changed || !guard.CanRepairMissingReasoning(c) || c.Writer.Written() || IsResponseCommitted(c) || !state.allow(next, true) {
		return nil
	}
	return next
}
