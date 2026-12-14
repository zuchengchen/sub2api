package service

import (
	"net/http"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
)

const (
	codexExcludeStreamFields = "x-codex-exclude-stream-fields"
	codexExcludeResponse     = "x-codex-exclude"
)

// Only the caller knows whether it can dispense with delta sequence numbers,
// early reasoning ciphertext or per-item attribution. Forward its exact choices
// (including an explicit empty value) on native Codex Responses transports.
func copyCodexResponseExclusions(c *gin.Context, account *Account, dst http.Header) {
	if !isCodexOAuthAccount(account) || c == nil || c.Request == nil || dst == nil || isOpenAICompatMessagesBridgeContext(c) {
		return
	}
	for name, values := range c.Request.Header {
		if safeCodexResponseExclusions(name, values) {
			for _, value := range values {
				dst.Add(name, value)
			}
		}
	}
}

// Only negotiate exclusions understood by this gateway. In particular a
// caller cannot suppress terminal usage, output or replayable tool results.
func safeCodexResponseExclusions(name string, values []string) bool {
	stream := strings.EqualFold(name, codexExcludeStreamFields)
	if !stream && !strings.EqualFold(name, codexExcludeResponse) {
		return false
	}
	for _, value := range values {
		if value == "" {
			continue
		}
		for field := range strings.SplitSeq(value, ",") {
			switch strings.Trim(field, " \t") {
			case "delta.sequence_number", "reasoning.added.encrypted_content":
				if !stream {
					return false
				}
			case "tools", "usage.attribution":
				if stream {
					return false
				}
			default:
				return false
			}
		}
	}
	return true
}

// Exclusions apply to the entire WebSocket. Length prefixes distinguish
// absence, an empty field, repeated values, and a single comma-separated value.
func codexExclusionKey(values []string) string {
	var key strings.Builder
	for _, value := range values {
		key.WriteString(strconv.Itoa(len(value)))
		key.WriteByte(':')
		key.WriteString(value)
	}
	return key.String()
}
