package service

import (
	"context"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

const openAIAstraRouteTarget = openai.GPT63AstraModel

// Keep this redirect separate from catalog and price normalization. Historical
// records, access checks and the client's requested model retain their identity.
func routeOpenAIAstraModel(model string) string {
	switch model {
	case "gpt-6-astra", "gpt-6.2-astra", "gpt-6":
		return openAIAstraRouteTarget
	case "", openAIAstraRouteTarget:
		return model
	}
	// Only recognized aliases (including effort, compact and dated spellings)
	// participate. In particular, a family prefix cannot match a custom model.
	if strings.Contains(model, "6") {
		switch normalizeKnownOpenAICodexModel(model) {
		case "gpt-6-astra", "gpt-6.2-astra":
			return openAIAstraRouteTarget
		}
	}
	return model
}

func routeOpenAIAstraMapping(requested, mapped string) string {
	if routed := routeOpenAIAstraModel(requested); routed != requested {
		return routed
	}
	if requested == mapped {
		return mapped
	}
	return routeOpenAIAstraModel(mapped)
}

func routeOpenAIAccountModel(account *Account, requested, mapped string) string {
	if account == nil || !account.IsOpenAI() {
		return mapped
	}
	return routeOpenAIAstraMapping(requested, mapped)
}

// Retain the legacy identifier through the last account mapping, even if a
// channel or a composite route selected it for a public alias. The forwarder
// needs it for compact retries, policy checks and restoring response models.
func openAITextBodyModel(requested, configured, target string) string {
	if target == openAIAstraRouteTarget {
		if routeOpenAIAstraModel(requested) != requested {
			return requested
		}
		if routeOpenAIAstraModel(configured) != configured {
			return configured
		}
	}
	return target
}

// OpenAITextBodyMapping keeps the effective scheduling and billing model on
// the mapping, while deferring the actual Astra rewrite to the forwarder.
func (m ChannelMappingResult) OpenAITextBodyMapping(platform, requested string) (bool, string) {
	if !m.Mapped || platform != PlatformOpenAI {
		return m.Mapped, m.MappedModel
	}
	model := openAITextBodyModel(requested, m.astraSource, m.MappedModel)
	return model != requested, model
}

// WithAstraSchedulingModel keeps the original redirect available when the
// scheduler checks per-account model cooldowns and channel restrictions.
// A direct request for 6.3 still follows the account's configured mapping.
func (m ChannelMappingResult) WithAstraSchedulingModel(ctx context.Context, platform, requested string) context.Context {
	if platform == PlatformOpenAI && m.MappedModel == openAIAstraRouteTarget {
		if source := openAITextBodyModel(requested, m.astraSource, m.MappedModel); source != m.MappedModel {
			return WithOpenAIForwardModel(ctx, source, false)
		}
	}
	return ctx
}

// RequestBodyModel returns the model to pass to the selected HTTP handler.
func (d CompositeRouteDecision) RequestBodyModel() string {
	if d.TargetPlatform == PlatformOpenAI && d.Route != nil {
		switch d.Endpoint {
		case CompositeRouteEndpointResponses, CompositeRouteEndpointChatCompletions, CompositeRouteEndpointMessages,
			CompositeRouteEndpointCountTokens, CompositeRouteEndpointEmbeddings:
			return openAITextBodyModel(d.PublicModel, d.Route.UpstreamModel, d.UpstreamModel)
		}
	}
	return d.UpstreamModel
}

// Only the addressed model field is changed. Live control frames can also be
// opaque binary data, so an apparent match in malformed JSON is passed through.
func routeOpenAIAstraModelInJSON(payload []byte, modelPath string) ([]byte, error) {
	field := gjson.GetBytes(payload, modelPath)
	if field.Type != gjson.String {
		return payload, nil
	}
	if target := routeOpenAIAstraModel(field.Str); target != field.Str && gjson.ValidBytes(payload) {
		return sjson.SetBytes(payload, modelPath, target)
	}
	return payload, nil
}

// PreserveAstraReasoningEffort makes a legacy suffix explicit before model
// replacement and group effort policy. An explicit client setting always wins.
func PreserveAstraReasoningEffort(body []byte, model, effortPath string) []byte {
	if routeOpenAIAstraModel(model) == model {
		return body
	}
	effort := canonicalReasoningEffortFromModelSuffix(model)
	if effort == "" || explicitRequestedReasoningEffortFromBody(body) != "" {
		return body
	}
	if updated, err := sjson.SetBytes(body, effortPath, effort); err == nil {
		return updated
	}
	return body
}

// The OpenAI-compatible gateway also serves other providers. Honor forced and
// composite targets even when no channel is bound to the group.
func (s *OpenAIGatewayService) openAIAstraRouteEnabled(ctx context.Context, groupID *int64) bool {
	platform := ""
	if ctx != nil {
		if group, _ := ctx.Value(ctxkey.Group).(*Group); group != nil && (groupID == nil || group.ID == *groupID) {
			platform = group.Platform
		}
	}
	if platform == "" && groupID != nil && s.channelService != nil {
		platform = s.channelService.GetGroupPlatform(ctx, *groupID)
	}
	if platform == "" {
		if resolved, ok := ResolvedTargetPlatformFromContext(ctx); ok {
			platform = resolved
		} else {
			platform = PlatformOpenAI
		}
	}
	return channelLookupPlatform(ctx, platform) == PlatformOpenAI
}

func (s *OpenAIGatewayService) resolveOpenAIRequestMapping(ctx context.Context, groupID *int64, model string) ChannelMappingResult {
	mapping := ChannelMappingResult{MappedModel: model}
	if s.channelService != nil && groupID != nil {
		mapping = s.channelService.ResolveChannelMapping(ctx, *groupID, model)
	}
	// A channel can either receive a legacy ID directly or map an alias to it.
	// Route before account selection so the scheduler, forwarding, and billing
	// all see the same model, including requests with no channel configured.
	routed := routeOpenAIAstraMapping(model, mapping.MappedModel)
	if routed != mapping.MappedModel && s.openAIAstraRouteEnabled(ctx, groupID) {
		if mapping.Mapped && routeOpenAIAstraModel(mapping.MappedModel) != mapping.MappedModel {
			mapping.astraSource = mapping.MappedModel
		}
		mapping.MappedModel = routed
		mapping.Mapped = model != routed
	}
	return mapping
}
