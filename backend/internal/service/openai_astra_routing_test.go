//go:build unit

package service

import (
	"context"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestOpenAIAstraRoutingNoChannel(t *testing.T) {
	svc := &OpenAIGatewayService{}
	ctx := context.Background()
	for _, old := range []string{
		"gpt-6-astra", "gpt-6", "gpt-6.2-astra", "openai/GPT_6_ASTRA",
		"gpt-6-astra-high", "gpt-6.2-astra-max", "gpt-6-astra-openai-compact",
		"gpt-6.2-astra-2026-11-21",
	} {
		m, restricted := svc.ResolveChannelMappingAndRestrict(ctx, nil, old)
		require.False(t, restricted)
		require.True(t, m.Mapped, old)
		require.Equal(t, "gpt-6.3-astra", m.MappedModel, old)
		require.Equal(t, m, svc.ResolveChannelMapping(ctx, 123, old))
		u := m.ToUsageFields(old, m.MappedModel)
		require.Equal(t, old, u.OriginalModel)
		require.Equal(t, old+"→gpt-6.3-astra", u.ModelMappingChain)
	}
	for _, keep := range []string{
		"", "gpt-6.3-astra", "gpt-6.2-sol", "gpt-6-sol", "gpt-6-luna", "gpt-6.1-terra",
		"gpt-6.2-astra-preview", "gpt-6-astra-special", "gpt-6.2-astral", "gpt-6.4-astra", "team-gpt-6-astra",
	} {
		m, _ := svc.ResolveChannelMappingAndRestrict(ctx, nil, keep)
		require.Equal(t, ChannelMappingResult{MappedModel: keep}, m)
	}
	require.Equal(t, "gpt-6-astra", normalizeKnownOpenAICodexModel("gpt-6"))
	require.Equal(t, "gpt-6.2-astra", normalizeKnownOpenAICodexModel("gpt-6.2-astra"))
}

func TestOpenAIAstraRoutingChannelAndBilling(t *testing.T) {
	gid := int64(13)
	ctx := context.Background()
	for _, source := range []string{BillingModelSourceChannelMapped, BillingModelSourceUpstream, BillingModelSourceRequested} {
		ch := Channel{
			ID: 8, Status: StatusActive, GroupIDs: []int64{gid}, RestrictModels: true,
			BillingModelSource: source,
			ModelPricing:       []ChannelModelPricing{{Platform: PlatformOpenAI, Models: []string{"gpt-6.3-astra"}}},
			ModelMapping: map[string]map[string]string{PlatformOpenAI: {
				"gpt-6-astra": "another-model", "public": "gpt-6.2-astra", "other": "gpt-6.2-sol",
			}},
		}
		svc := &OpenAIGatewayService{channelService: newTestChannelService(makeStandardRepo(ch, map[int64]string{gid: PlatformOpenAI}))}
		for _, model := range []string{"gpt-6-astra", "gpt-6.2-astra", "public"} {
			m := svc.ResolveChannelMapping(ctx, gid, model)
			want := ChannelMappingResult{Mapped: true, MappedModel: "gpt-6.3-astra", ChannelID: 8, BillingModelSource: source}
			rewrite, bodyModel := m.OpenAITextBodyMapping(PlatformOpenAI, model)
			if model == "public" {
				want.astraSource = "gpt-6.2-astra"
				require.True(t, rewrite)
				require.Equal(t, "gpt-6.2-astra", bodyModel)
			} else {
				require.False(t, rewrite)
				require.Equal(t, model, bodyModel)
			}
			require.Equal(t, want, m)
			primary, _, sent := inflightBillingModelCandidates(ctx, svc.inflightEstimateDeps(), &APIKey{GroupID: &gid}, model)
			require.Equal(t, "gpt-6.3-astra", sent)
			if source == BillingModelSourceRequested {
				require.Equal(t, model, primary[0])
			} else {
				require.Equal(t, sent, primary[0])
			}
			require.Equal(t, source == BillingModelSourceRequested, svc.checkChannelPricingRestriction(ctx, &gid, model))
		}
		require.Equal(t, "gpt-6.2-sol", svc.ResolveChannelMapping(ctx, gid, "other").MappedModel)
	}
}

func TestOpenAIAstraRoutingPlatformScope(t *testing.T) {
	const old = "gpt-6-astra"
	group := &Group{ID: 4, Platform: PlatformComposite}
	ctx := context.WithValue(context.Background(), ctxkey.Group, group)
	svc := &OpenAIGatewayService{}
	require.Equal(t, old, svc.ResolveChannelMapping(WithResolvedTargetPlatform(ctx, PlatformGrok), group.ID, old).MappedModel)
	require.Equal(t, old, svc.ResolveChannelMapping(context.WithValue(ctx, ctxkey.ForcePlatform, PlatformDeepseek), group.ID, old).MappedModel)
	require.Equal(t, "gpt-6.3-astra", svc.ResolveChannelMapping(WithResolvedTargetPlatform(ctx, PlatformOpenAI), group.ID, old).MappedModel)
	require.Equal(t, old, resolveOpenAIForwardModel(&Account{Platform: PlatformGrok}, old, ""))
	resolver := NewCompositeRouteResolver(&compositeRouteRepoStub{routes: []CompositeModelRoute{{
		ID: 1, GroupID: group.ID, Enabled: true, PublicModel: old, TargetPlatform: PlatformOpenAI, UpstreamModel: "gpt-5.4",
		Endpoint: CompositeRouteEndpointAny, MatchType: CompositeRouteMatchExact,
	}}})
	decision, err := resolver.Resolve(ctx, group.ID, old, CompositeRouteEndpointResponses)
	require.NoError(t, err)
	require.Equal(t, old, decision.PublicModel)
	require.Equal(t, "gpt-6.3-astra", decision.UpstreamModel)
	require.Equal(t, old, decision.RequestBodyModel())
}

func TestOpenAIAstraRoutingAccountAndCompact(t *testing.T) {
	cfg := &config.Config{}
	cfg.Gateway.OpenAICompactModel = "gpt-5.4"
	svc := &OpenAIGatewayService{cfg: cfg}
	for _, passthrough := range []bool{false, true} {
		account := &Account{Platform: PlatformOpenAI, Type: AccountTypeAPIKey,
			Extra: map[string]any{"openai_passthrough": passthrough},
			Credentials: map[string]any{
				"model_mapping":         map[string]any{"gpt-6-astra": "other", "alias": "gpt-6.2-astra"},
				"compact_model_mapping": map[string]any{"gpt-6.2-astra": "other", "compact": "gpt-6-astra"},
			},
		}
		for _, model := range []string{"gpt-6-astra", "gpt-6.2-astra"} {
			for _, compact := range []bool{false, true} {
				require.Equal(t, "gpt-6.3-astra", resolveOpenAIAccountUpstreamModelForRequest(account, model, compact))
				_, sent := resolveOpenAIForwardMappedModels(account, model, compact)
				require.Equal(t, "gpt-6.3-astra", sent)
			}
			require.Equal(t, "gpt-6.3-astra", svc.resolveOpenAICompactFallbackModel(account, model))
		}
		require.Equal(t, "gpt-6.3-astra", svc.resolveOpenAICompactFallbackModel(account, "compact"))
		require.Equal(t, "gpt-5.4", svc.resolveOpenAICompactFallbackModel(account, "gpt-6.3-astra"))
		require.Equal(t, "gpt-5.4", svc.resolveOpenAICompactFallbackModel(account, "gpt-6.2-sol"))
		if !passthrough {
			require.Equal(t, "gpt-6.3-astra", resolveOpenAIAccountUpstreamModelForRequest(account, "alias", false))
		}
	}
}

func TestOpenAIAstraRoutingPricing(t *testing.T) {
	static := NewBillingService(&config.Config{}, nil)
	price, err := static.GetModelPricing("gpt-6.3-astra")
	require.NoError(t, err)
	require.InDelta(t, 8e-6, price.InputPricePerToken, 1e-12)
	require.InDelta(t, 40e-6, price.OutputPricePerToken, 1e-12)
	require.InDelta(t, 0.4e-6, price.CacheReadPricePerToken, 1e-12)
	require.NotNil(t, price.CacheCreation12hPricePerToken)
	require.InDelta(t, 20e-6, *price.CacheCreation12hPricePerToken, 1e-12)
	original, err := static.GetModelPricing("gpt-6-astra")
	require.NoError(t, err)
	require.InDelta(t, 10e-6, original.InputPricePerToken, 1e-12)
	catalog := &PricingService{pricingData: map[string]*LiteLLMModelPricing{
		"gpt-6.2-astra": {InputCostPerToken: 15e-6},
	}}
	require.InDelta(t, 8e-6, catalog.matchOpenAIModel("gpt-6.3-astra").InputCostPerToken, 1e-12)
	catalog.pricingData["gpt-6.3-astra"] = &LiteLLMModelPricing{InputCostPerToken: 17e-6}
	require.InDelta(t, 17e-6, catalog.matchOpenAIModel("gpt-6.3-astra").InputCostPerToken, 1e-12)
}

func TestOpenAIAstraRoutingEffortPolicy(t *testing.T) {
	body := []byte(`{"model":"gpt-6.2-astra-max","input":"gpt-6-astra"}`)
	mapped := PreserveAstraReasoningEffort(body, "gpt-6.2-astra-max", "reasoning.effort")
	require.Equal(t, "max", gjson.GetBytes(mapped, "reasoning.effort").String())
	require.False(t, gjson.GetBytes(body, "reasoning.effort").Exists())
	limited, err := applyOpenAIWSReasoningEffortPolicy(body, &OpenAIWSIngressHooks{MaxReasoningEffort: "high"})
	require.NoError(t, err)
	require.Equal(t, "high", gjson.GetBytes(limited, "reasoning.effort").String())
	require.Equal(t, limited, PreserveAstraReasoningEffort(limited, "gpt-6.2-astra-max", "reasoning.effort"))
	ctx := WithOpenAIReasoningEffortPolicyForMessages(context.Background(),
		[]byte(`{"model":"gpt-6-astra","thinking":{"type":"disabled"}}`), "",
		[]ReasoningEffortMapping{{From: "none", To: "low", MatchType: "exact", Model: "gpt-6-astra"}}, "")
	updated, changed, err := ApplyOpenAIReasoningEffortPolicyFromContext(ctx,
		[]byte(`{"model":"gpt-6.3-astra","reasoning":{"effort":"none"}}`))
	require.NoError(t, err)
	require.True(t, changed)
	require.Equal(t, "low", gjson.GetBytes(updated, "reasoning.effort").String())
}
