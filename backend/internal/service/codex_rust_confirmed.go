package service

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/Wei-Shaw/sub2api/internal/pkg/codextransport"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

// A deliberately conservative lower bound, not a success-rate denominator.
// These count final application writes only. They cannot prove remote receipt.
// The labels are fixed and no request, identity, or output is retained.
type CodexConfirmed struct {
	HTTPUnary     uint64 `json:"http_unary"`
	HTTPSSE       uint64 `json:"http_sse"`
	HTTPViaWS     uint64 `json:"http_via_ws"`
	WSContextPool uint64 `json:"ws_ctx_pool"`
	WSPassthrough uint64 `json:"ws_passthrough"`
}

var confirmedCodex struct {
	unary, sse, viaWS, pool, passthrough atomic.Uint64
}

func SnapshotCodexConfirmed() CodexConfirmed {
	return CodexConfirmed{
		HTTPUnary:     confirmedCodex.unary.Load(),
		HTTPSSE:       confirmedCodex.sse.Load(),
		HTTPViaWS:     confirmedCodex.viaWS.Load(),
		WSContextPool: confirmedCodex.pool.Load(),
		WSPassthrough: confirmedCodex.passthrough.Load(),
	}
}

// Look only at one small, complete response. Never reconstruct text from
// deltas or decode a large terminal to improve the observation count.
func confirmedCodexText(data []byte, event bool, responseID string) bool {
	if len(data) == 0 || len(data) > 16<<10 || !openAIUnambiguousJSONObject(data) {
		return false
	}
	root := parseRawJSONView(data)
	if event {
		if root.Get("type").Str != "response.completed" || root.Get("error").Type != gjson.Null {
			return false
		}
		root = root.Get("response")
	}
	id := root.Get("id").Str
	if strings.TrimSpace(id) == "" || responseID != "" && responseID != id ||
		root.Get("status").Str != "completed" || root.Get("error").Type != gjson.Null ||
		root.Get("incomplete_details").Type != gjson.Null {
		return false
	}
	tokens := root.Get("usage.output_tokens")
	output := root.Get("output")
	count, err := strconv.ParseUint(tokens.Raw, 10, 64)
	if tokens.Type != gjson.Number || err != nil || count == 0 || !output.IsArray() {
		return false
	}
	// Ignore calls, prewarms, reasoning-only results, and incomplete items.
	text := false
	valid := true
	output.ForEach(func(_, item gjson.Result) bool {
		switch item.Get("type").Str {
		case "reasoning":
			return true
		case "message":
			content := item.Get("content")
			if item.Get("role").Str != "assistant" || item.Get("status").Str != "completed" || !content.IsArray() {
				valid = false
				return false
			}
			content.ForEach(func(_, part gjson.Result) bool {
				valid = part.Get("type").Str == "output_text" && strings.TrimSpace(part.Get("text").Str) != ""
				text = text || valid
				return valid
			})
		default:
			valid = false
		}
		return valid
	})
	return valid && text
}

func confirmedCodexHTTPOrigin(resp *http.Response) bool {
	return codextransport.IsResponse(resp) && resp.StatusCode == http.StatusOK &&
		resp.Request.Method == http.MethodPost && resp.Request.URL != nil &&
		resp.Request.URL.Hostname() == "chatgpt.com" && resp.Request.URL.Path == "/backend-api/codex/responses"
}

func confirmedCodexClient(c *gin.Context) bool {
	return c != nil && c.Request != nil && c.Request.Context().Err() == nil && c.Writer != nil &&
		!c.IsAborted() && len(c.Errors) == 0 && c.Writer.Status() == http.StatusOK && c.Writer.Size() > 0
}

func markConfirmedCodexUnary(c *gin.Context, resp *http.Response, body []byte) {
	if confirmedCodexHTTPOrigin(resp) && confirmedCodexClient(c) && c.Writer.Size() == len(body) &&
		confirmedCodexText(body, false, "") {
		confirmedCodex.unary.Add(1)
	}
}

// Track the blank line that dispatches the terminal SSE event. A second
// terminal, suppressed event, read failure, or missing delimiter cannot pass.
type codexSSEConfirmation struct {
	terminal, valid, dispatched bool
	turnError                   bool
	turnComplete                func(int64)
	turnEnd                     int64
}

func (s *codexSSEConfirmation) observe(resp *http.Response, data []byte, event, id string, suppressed bool) {
	eligible := !s.terminal && !suppressed && event == "response.completed"
	s.turnComplete = nil
	if eligible && !s.turnError {
		s.turnComplete = completedCodexTurn(resp, data, id)
	}
	s.valid = eligible && confirmedCodexHTTPOrigin(resp) &&
		confirmedCodexText(data, true, id)
	s.terminal = true
}

func (s *codexSSEConfirmation) finish(c *gin.Context, delivered bool) {
	valid, complete := s.valid, s.turnComplete
	s.valid, s.turnComplete = false, nil
	if !s.dispatched || !delivered || !confirmedCodexClient(c) {
		return
	}
	if complete != nil && s.turnEnd > 0 {
		complete(s.turnEnd)
	}
	if valid {
		confirmedCodex.sse.Add(1)
	}
}

func (l *openAIWSConnLease) rustConfirmedTransport() bool {
	return l != nil && l.conn != nil && rustCodexWS(l.conn.ws)
}

// Only the upstream-to-client relay goroutine touches this state. Business
// writes are acknowledged by the Rust WS on the opposite goroutine. Count
// neither repeated terminal frames nor a turn whose acknowledgement raced.
type codexPassthroughConfirmation struct {
	writes, turns uint64
}

func (s *codexPassthroughConfirmation) terminal(ctx context.Context, writes, turns uint64, delivered bool, data []byte, id string) {
	one := writes == s.writes+1 && turns == s.turns+1
	s.writes, s.turns = writes, turns
	if one && delivered && ctx.Err() == nil && id != "" && confirmedCodexText(data, true, id) {
		confirmedCodex.passthrough.Add(1)
	}
}
