package service

import (
	"bytes"
	"context"
	"fmt"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/tidwall/gjson"
)

// These published scales start at low. A compatible provider can assign the
// same name to a different model, so matching the spelling alone is unsafe.
func supportsOpenAINoneToLow(account *Account, model string) bool {
	if !account.IsOpenAIOAuthLike() && !isOfficialOpenAICodexAccount(account) {
		return false
	}
	return openai.IsGPT61SolModelSpelling(model) || openai.GPT62ModelID(model) != "" || openai.GPT63ModelID(model) != "" || routeOpenAIAstraModel(model) == openAIAstraRouteTarget
}

// Run only after resolving the target and applying explicit group rules.
// A policy can deny none, map it to another value or forbid even low.
// Never interpret omission, a model suffix or a thinking flag as consent.
func normalizeOpenAIExplicitNone(account *Account, model string, body []byte, maxEffort string) ([]byte, bool, error) {
	if (!bytes.Contains(body, []byte("effort")) && !JSONMayEscapePlainASCII(body)) || !supportsOpenAINoneToLow(account, model) {
		return body, false, nil
	}
	return rewriteReasoningEffortFields(body, model, "", false, func(value string) (string, bool, error) {
		if !strings.EqualFold(value, "none") {
			return value, false, nil
		}
		if NormalizeMaxReasoningEffort(maxEffort) == "minimal" {
			return "", false, &openAIReasoningEffortValidationError{param: "reasoning.effort", message: fmt.Sprintf("%s does not support reasoning effort none and the group limit of minimal prevents using low", model)}
		}
		return "low", true, nil
	})
}

func normalizeOpenAIExplicitNoneFromContext(ctx context.Context, account *Account, model string, body []byte) ([]byte, bool, error) {
	maxEffort, _ := openAIEffortCeilingFromContext(ctx)
	return normalizeOpenAIExplicitNone(account, model, body, maxEffort)
}

func explicitMessagesNone(body []byte) bool {
	field := gjson.GetBytes(body, "output_config.effort")
	return field.Type == gjson.String && strings.EqualFold(strings.TrimSpace(field.Str), "none") && gjson.GetBytes(body, "thinking.type").Str != "disabled"
}

func applyOpenAIMessagesEffortPolicy(ctx context.Context, account *Account, model string, original, converted []byte) ([]byte, bool, error) {
	result, changed, err := ApplyOpenAIReasoningEffortPolicyFromContext(ctx, converted)
	if err != nil || !explicitMessagesNone(original) {
		return result, changed, err
	}
	result, normalized, err := normalizeOpenAIExplicitNoneFromContext(ctx, account, model, result)
	return result, changed || normalized, err
}
