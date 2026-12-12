package service

import (
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// Preserve only the provider's usage objects across a hidden rejection and
// its terminal. A nonzero terminal supersedes earlier metering, while a sparse
// terminal must not erase it. An explicit zero remains distinct from absence.
func openAIRetainMissingReasoningUsage(previous, current []byte) []byte {
	if len(previous) == 0 || len(current) == 0 {
		return current
	}
	for _, field := range []string{"usage", "tool_usage"} {
		prior := gjson.GetBytes(previous, "response."+field)
		if !prior.IsObject() {
			prior = gjson.GetBytes(previous, field)
		}
		if !prior.IsObject() {
			continue
		}
		path := "response." + field
		latest := gjson.GetBytes(current, path)
		if !latest.IsObject() {
			if top := gjson.GetBytes(current, field); top.IsObject() || gjson.GetBytes(current, "type").Str != "response.failed" {
				path, latest = field, top
			}
		}
		if latest.IsObject() {
			if field == "usage" {
				before, _ := openAIUsageFromGJSON(prior)
				after, _ := openAIUsageFromGJSON(latest)
				if !openAIUsageHasTokens(&before) || openAIUsageHasTokens(&after) {
					continue
				}
			} else if len(latest.Map()) != 0 || len(prior.Map()) == 0 {
				continue
			}
		}
		if merged, err := sjson.SetRawBytes(current, path, []byte(prior.Raw)); err == nil {
			current = merged
		}
	}
	return current
}

// Some providers put the only diagnosis in a preceding error frame. A
// metering-only failed terminal can settle it but cannot prove a safe retry.
func openAIWSSparseMissingReasoningFailure(eventType string, message []byte) bool {
	if eventType != "response.failed" || len(message) > maxOpenAIErrorNormalizationBytes ||
		!openAIUnambiguousJSONObject(message) || !gjson.GetBytes(message, "response").IsObject() {
		return false
	}
	for _, field := range []string{"error", "response.error", "message", "response.message", "code", "response.code", "detail", "response.detail"} {
		if gjson.GetBytes(message, field).Type != gjson.Null {
			return false
		}
	}
	for _, path := range []string{"status", "status_code", "response.status_code"} {
		status := gjson.GetBytes(message, path)
		if !status.Exists() || status.Type == gjson.Null || (path == "status" && status.Str == "failed") {
			continue
		}
		if status.String() != "400" && status.String() != "404" {
			return false
		}
	}
	status := gjson.GetBytes(message, "response.status")
	return !status.Exists() || status.Str == "failed"
}

// Use a terminal's explicit status if present. Otherwise retain the original
// bare rejection's HTTP status for Ops, independently of client delivery.
func openAIWSMissingReasoningDiagnosis(pending, terminal []byte) []byte {
	if len(pending) > 0 {
		if failure, ok := normalizeOpenAIUpstreamError(terminal); !ok || failure.StatusCode == 0 {
			return pending
		}
	}
	return terminal
}
