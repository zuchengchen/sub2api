package service

import "context"

type openAIForwardModelContextKey struct{}

type openAIForwardModel struct {
	model                  string
	useCompactModelMapping bool
	applyAccountMapping    bool
	wsIngressDefaultMode   string
}

// WithOpenAIForwardModel records the model present in the forwarded request
// body after channel mapping and whether the legacy /responses/compact-only
// model mapping applies. Native remote compaction v2 keeps this false, so
// channel restriction checks follow the same model chain used by Forward.
func WithOpenAIForwardModel(ctx context.Context, forwardModel string, useCompactModelMapping bool) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, openAIForwardModelContextKey{}, openAIForwardModel{
		model:                  forwardModel,
		useCompactModelMapping: useCompactModelMapping,
	})
}

func openAIForwardModelFromContext(ctx context.Context) (openAIForwardModel, bool) {
	if ctx == nil {
		return openAIForwardModel{}, false
	}
	forwardModel, ok := ctx.Value(openAIForwardModelContextKey{}).(openAIForwardModel)
	return forwardModel, ok
}

// Eligibility checks may temporarily relax the compact capability gate while
// probing stale snapshots. Keep the actual route stable across these checks.
// A handler-supplied mapping distinguishes native compaction from /compact.
func (s *OpenAIGatewayService) withOpenAISchedulingModel(ctx context.Context, requestedModel string, transport OpenAIUpstreamTransport, capability OpenAIEndpointCapability, requireCompact bool) context.Context {
	if _, ok := openAIForwardModelFromContext(ctx); ok {
		return ctx
	}
	if requireCompact {
		return WithOpenAIForwardModel(ctx, requestedModel, true)
	}
	// Responses handlers already specified their forwarding mode. The
	// compatibility endpoints always map models, even if Responses uses
	// HTTP passthrough. WS has a separate per-account passthrough switch.
	ws := transport == OpenAIUpstreamTransportResponsesWebsocketV2Ingress
	if ws || capability == OpenAIEndpointCapabilityChatCompletions || capability == OpenAIEndpointCapabilityEmbeddings || capability == OpenAIEndpointCapabilityAlphaSearch {
		forward := openAIForwardModel{model: requestedModel, applyAccountMapping: true}
		if ws && s != nil && s.cfg != nil && s.cfg.Gateway.OpenAIWS.ModeRouterV2Enabled {
			forward.wsIngressDefaultMode = normalizeOpenAIWSIngressDefaultMode(s.cfg.Gateway.OpenAIWS.IngressModeDefault)
		}
		return context.WithValue(ctx, openAIForwardModelContextKey{}, forward)
	}
	return ctx
}

func openAIModelCooldownTarget(ctx context.Context, account *Account, requestedModel string) string {
	forward, ok := openAIForwardModelFromContext(ctx)
	if !ok {
		forward.model = requestedModel
	}
	if OpenAIImagesEndpointFromContext(ctx) {
		return resolveOpenAIImageModelAlias(account.GetMappedModel(forward.model))
	}
	if forward.applyAccountMapping {
		if forward.wsIngressDefaultMode != "" && account.ResolveOpenAIResponsesWebSocketV2Mode(forward.wsIngressDefaultMode) == OpenAIWSIngressModePassthrough {
			return routeOpenAIAccountModel(account, forward.model, forward.model)
		}
		return normalizeOpenAIModelForUpstream(account, resolveOpenAIForwardModel(account, forward.model, ""))
	}
	return resolveOpenAIAccountUpstreamModelForRequest(account, forward.model, forward.useCompactModelMapping)
}
