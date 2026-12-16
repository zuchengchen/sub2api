package service

import (
	"net/http"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/tidwall/gjson"
)

type openAIToolEndpoint uint8

const (
	openAIToolImage openAIToolEndpoint = iota
	openAIToolSearch
	openAIToolEmbedding
)

// These endpoints share the inference budget and have different result formats.
// Classification must not enable a retry that the tool did not already allow.
func (s *OpenAIGatewayService) newOpenAIToolFailoverError(
	account *Account, resp *http.Response, body []byte, message string, shouldDisable bool, endpoint openAIToolEndpoint,
) (*UpstreamFailoverError, *OpsOverloadBilling) {
	poolRetry := !shouldDisable && account.IsPoolMode() && account.IsPoolModeRetryableStatus(resp.StatusCode)
	oauth429 := account.IsOpenAIOAuthLike() && resp.StatusCode == http.StatusTooManyRequests
	failure := s.newOpenAIAccountFailoverError(account, resp.StatusCode, resp.Header, body, message, shouldDisable, poolRetry)
	if !oauth429 && !poolRetry {
		failure.RetryableOnSameAccount = false
	}
	// Preserve the legacy header-free response on unclassified errors.
	if !oauth429 && failure.Reason == "" && !failure.RequestScopedTransient && failure.UpstreamRetryAfter == 0 {
		failure.ResponseHeaders = nil
	}
	overloaded := failure.IsOpenAICapacityShed()
	if !overloaded && failure.StatusCode != http.StatusTooManyRequests {
		return failure, nil
	}
	evidence := newOpenAIOverloadBilling(account)
	evidence.overloaded = overloaded
	evidence.observeUsage(body, "response.failed")
	evidence.observeOutput(body, "response.failed")
	switch endpoint {
	case openAIToolImage:
		evidence.effectiveOutput = evidence.effectiveOutput || extractOpenAIImagesBillableCountFromJSONBytes(body) > 0
	case openAIToolSearch:
		if gjson.ValidBytes(body) {
			// Standalone alpha responses use a string and a list of search results.
			evidence.effectiveOutput = evidence.effectiveOutput || strings.TrimSpace(gjson.GetBytes(body, "output").Str) != "" ||
				len(gjson.GetBytes(body, "results").Array()) > 0
		}
	case openAIToolEmbedding:
		if gjson.ValidBytes(body) {
			// Embeddings may report only the token total, or return a
			// base64-encoded vector instead of an array of numbers.
			if usage := gjson.GetBytes(body, "usage"); openai.UsageValid(usage) && usage.Get("total_tokens").Int() > 0 {
				evidence.source = "upstream"
			}
			gjson.GetBytes(body, "data").ForEach(func(_, item gjson.Result) bool {
				v := item.Get("embedding")
				if v.IsArray() && v.Get("0").Exists() || strings.TrimSpace(v.Str) != "" {
					evidence.effectiveOutput = true
				}
				return !evidence.effectiveOutput
			})
		}
	}
	// Only successful tool calls are billed here. An error that also
	// proves execution must never replay or claim a new usage submission.
	if evidence.source == "upstream" || evidence.effectiveOutput {
		failure.RetryableOnSameAccount = false
		failure.NextAccountAction = NextAccountStop
		evidence.terminal = "upstream_failure"
	}
	diagnostic := evidence.diagnostic(false)
	if diagnostic != nil && evidence.terminal != "" {
		diagnostic.ReviewRequired = true
	}
	return failure, diagnostic
}
