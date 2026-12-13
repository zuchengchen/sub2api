package service

import (
	"bytes"
	"encoding/json"

	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

const pro500BackfillTierMarker = "_sub2api_pro500_default"

func isOpenAIPro500Account(account *Account) bool {
	return account.IsOpenAIOAuthLike() && IsOpenAIPro500PlanType(account.GetCredential("plan_type"))
}

// pro500UltrafastModelID identifies models whose OAuth tier depends on the
// plan or an explicit grant for that exact upstream model.
func pro500UltrafastModelID(model string) string {
	if model == openai.GPT63AstraModel || normalizeKnownOpenAICodexModel(model) == openai.GPT63AstraModel {
		return openai.GPT63AstraModel
	}
	return openai.GPT62ModelID(model)
}

func withPro500UltrafastTier(modelID string, tiers json.RawMessage) json.RawMessage {
	if gjson.GetBytes(tiers, `#(id=="ultrafast")`).Exists() {
		return tiers
	}
	input := bytes.TrimSpace(tiers)
	if len(input) == 0 {
		defaults, err := json.Marshal(configuredCodexServiceTiersForModel(modelID))
		if err != nil {
			return tiers
		}
		input = defaults
	}
	if !gjson.ParseBytes(input).IsArray() || !json.Valid(input) {
		input = []byte("[]")
	}
	updated, err := sjson.SetBytes(input, "-1", configuredCodexServiceTier{
		ID:          OpenAIFastTierUltrafast,
		Name:        "Ultrafast",
		Description: "Lowest latency; increased subscription usage.",
	})
	if err != nil {
		return tiers
	}
	return updated
}

// effectiveOAuthServiceTiers applies the current plan to the synced catalog.
// A marked backfill entry is a local default, so it should disappear on a downgrade.
func effectiveOAuthServiceTiers(account *Account, modelID string, tiers json.RawMessage) json.RawMessage {
	if !account.IsOpenAIOAuthLike() || pro500UltrafastModelID(modelID) == "" {
		return tiers
	}
	if gjson.GetBytes(tiers, `#(_sub2api_pro500_default==true)`).Exists() {
		var entries []json.RawMessage
		if json.Unmarshal(tiers, &entries) == nil {
			retained := entries[:0]
			for _, entry := range entries {
				if gjson.GetBytes(entry, pro500BackfillTierMarker).Type != gjson.True {
					retained = append(retained, entry)
				}
			}
			if filtered, err := json.Marshal(retained); err == nil {
				tiers = filtered
			}
		}
	}
	if isOpenAIPro500Account(account) {
		return withPro500UltrafastTier(modelID, tiers)
	}
	return tiers
}

func hasReportedUltrafast(tiers json.RawMessage) bool {
	for _, tier := range gjson.GetBytes(tiers, `#(id=="ultrafast")#`).Array() {
		if tier.Get(pro500BackfillTierMarker).Type != gjson.True {
			return true
		}
	}
	return false
}
