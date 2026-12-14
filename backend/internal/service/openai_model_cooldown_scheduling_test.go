package service

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestOpenAIModelCooldownUsesOnlyOutboundModel(t *testing.T) {
	svc := &OpenAIGatewayService{cfg: newSchedulerTestOpenAIWSV2Config()}
	svc.cfg.Gateway.OpenAIWS.ModeRouterV2Enabled = true
	for _, tc := range []struct {
		name, requested, target, other string
		oauth, passthrough, compact    bool
		wsMode                         string
	}{
		{name: "one account mapping", requested: "public", target: "upstream", other: "different"},
		{name: "Codex spelling", requested: "openai/gpt-5.4", target: "gpt-5.4", other: "gpt-5.3", oauth: true},
		{name: "HTTP passthrough", requested: "public", target: "public", other: "upstream", passthrough: true},
		{name: "compact", requested: "public", target: "short", other: "upstream", compact: true},
		{name: "compact passthrough", requested: "public", target: "short", other: "upstream", compact: true, passthrough: true},
		{name: "native WS", requested: "public", target: "upstream", other: "public", passthrough: true, wsMode: OpenAIWSIngressModeCtxPool},
		{name: "WS HTTP bridge", requested: "public", target: "upstream", other: "public", passthrough: true, wsMode: OpenAIWSIngressModeHTTPBridge},
		{name: "WS passthrough", requested: "public", target: "public", other: "upstream", wsMode: OpenAIWSIngressModePassthrough},
	} {
		t.Run(tc.name, func(t *testing.T) {
			account := &Account{
				ID: 1, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Status: StatusActive, Schedulable: true,
				Credentials: map[string]any{
					"model_mapping":         map[string]any{"public": "upstream", "upstream": "different"},
					"compact_model_mapping": map[string]any{"public": "short"},
				},
				Extra: map[string]any{"openai_passthrough": tc.passthrough, "openai_apikey_responses_websockets_v2_mode": tc.wsMode},
			}
			if tc.oauth {
				account.Type = AccountTypeOAuth
			}
			transport := OpenAIUpstreamTransportAny
			if tc.wsMode != "" {
				transport = OpenAIUpstreamTransportResponsesWebsocketV2Ingress
			}
			ctx := svc.withOpenAISchedulingModel(t.Context(), tc.requested, transport, "", tc.compact)
			now := time.Now()
			setAccountModelRateLimitSnapshot(account, tc.other, now.Add(time.Hour), string(OpenAIModelUnavailableReason), now)
			require.True(t, account.IsSchedulableForModelWithContext(ctx, tc.requested))
			require.Zero(t, account.GetModelRateLimitRemainingTimeWithContext(ctx, tc.requested))
			setAccountModelRateLimitSnapshot(account, tc.target, now.Add(time.Minute), string(OpenAIModelUnavailableReason), now)
			require.False(t, account.IsSchedulableForModelWithContext(ctx, tc.requested))
			remaining := account.GetModelRateLimitRemainingTimeWithContext(ctx, tc.requested)
			require.Positive(t, remaining)
			require.LessOrEqual(t, remaining, time.Minute)
			setAccountModelRateLimitSnapshot(account, tc.target, now.Add(-time.Second), string(OpenAIModelUnavailableReason), now)
			require.True(t, account.IsSchedulableForModelWithContext(ctx, tc.requested))
		})
	}
}

func TestOpenAIModelCooldownKeepsChannelAndLegacyScopesSeparate(t *testing.T) {
	account := &Account{Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Status: StatusActive, Schedulable: true,
		Credentials: map[string]any{
			"model_mapping":         map[string]any{"channel": "upstream"},
			"compact_model_mapping": map[string]any{"channel": "compact"},
		}}
	now := time.Now()
	setAccountModelRateLimitSnapshot(account, "upstream", now.Add(time.Hour), string(OpenAIModelUnavailableReason), now)
	gateway := &OpenAIGatewayService{}
	native := gateway.withOpenAISchedulingModel(WithOpenAIForwardModel(t.Context(), "channel", false), "public", OpenAIUpstreamTransportAny, "", true)
	legacy := WithOpenAIForwardModel(t.Context(), "channel", true)
	require.False(t, account.IsSchedulableForModelWithContext(native, "public"))
	require.True(t, account.IsSchedulableForModelWithContext(legacy, "channel"))
	setAccountModelRateLimitSnapshot(account, "upstream", now.Add(time.Hour), "custom_rule", now)
	require.False(t, account.IsSchedulableForModelWithContext(legacy, "channel"), "existing account rules retain their original mapping")
}

func TestOpenAIModelCooldownFollowsEndpointMapping(t *testing.T) {
	account := &Account{Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Status: StatusActive, Schedulable: true,
		Extra:       map[string]any{"openai_passthrough": true},
		Credentials: map[string]any{"model_mapping": map[string]any{"public": "target", "image": "gpt-image-2.5"}}}
	now := time.Now()
	setAccountModelRateLimitSnapshot(account, "target", now.Add(time.Hour), string(OpenAIModelUnavailableReason), now)
	setAccountModelRateLimitSnapshot(account, "gpt-image-2.5-sunburst", now.Add(time.Hour), string(OpenAIModelUnavailableReason), now)
	svc := &OpenAIGatewayService{}
	for _, capability := range []OpenAIEndpointCapability{OpenAIEndpointCapabilityChatCompletions, OpenAIEndpointCapabilityEmbeddings, OpenAIEndpointCapabilityAlphaSearch} {
		ctx := svc.withOpenAISchedulingModel(t.Context(), "public", OpenAIUpstreamTransportAny, capability, false)
		require.False(t, account.IsSchedulableForModelWithContext(ctx, "public"))
	}
	responses := svc.withOpenAISchedulingModel(WithOpenAIForwardModel(t.Context(), "public", false), "public", OpenAIUpstreamTransportAny, OpenAIEndpointCapabilityChatCompletions, false)
	require.True(t, account.IsSchedulableForModelWithContext(responses, "public"))
	require.False(t, account.IsSchedulableForModelWithContext(WithOpenAIImagesEndpoint(t.Context()), "image"))
}

func TestOpenAIModelCooldownSkipsStickyAccountBeforeSlotAcquisition(t *testing.T) {
	for _, tc := range []struct {
		name, advanced, weighted string
		batch                    bool
	}{
		{name: "legacy", advanced: "false"},
		{name: "legacy load batch", advanced: "false", batch: true},
		{name: "advanced", advanced: "true", weighted: "false"},
		{name: "weighted", advanced: "true", weighted: "true"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Cleanup(resetOpenAIAdvancedSchedulerSettingCacheForTest)
			groupID := int64(851)
			primary := Account{ID: 85101, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Status: StatusActive,
				Schedulable: true, Concurrency: 1, GroupIDs: []int64{groupID},
				Credentials: map[string]any{"model_mapping": map[string]any{"public": "upstream", "second-alias": "upstream", "upstream": "different"}}}
			backup := Account{ID: 85102, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Status: StatusActive,
				Schedulable: true, Concurrency: 1, Priority: 20, GroupIDs: []int64{groupID}}
			now := time.Now()
			setAccountModelRateLimitSnapshot(&primary, "upstream", now.Add(time.Hour), string(OpenAIModelUnavailableReason), now)
			cfg := newSchedulerTestOpenAIWSV2Config()
			cfg.Gateway.Scheduling.LoadBatchEnabled = tc.batch
			cfg.Gateway.OpenAIWS.LBTopK = 1
			var acquired []int64
			svc := &OpenAIGatewayService{
				cfg: cfg, accountRepo: schedulerTestOpenAIAccountRepo{accounts: []Account{primary, backup}},
				cache:              &schedulerTestGatewayCache{sessionBindings: map[string]int64{"openai:sticky": primary.ID}},
				rateLimitService:   newOpenAIAdvancedSchedulerRateLimitService(tc.advanced, tc.weighted),
				concurrencyService: NewConcurrencyService(schedulerTestConcurrencyCache{acquiredIDs: &acquired}),
			}
			ctx := context.Background()
			store := svc.getOpenAIWSStateStore()
			require.NoError(t, store.BindResponseAccount(ctx, groupID, "resp_cooling", primary.ID, time.Hour))
			selection, decision, err := svc.SelectAccountWithScheduler(ctx, &groupID, "resp_cooling", "sticky", "public", nil, OpenAIUpstreamTransportAny, false)
			require.NoError(t, err)
			require.NotNil(t, selection)
			require.Equal(t, backup.ID, selection.Account.ID)
			require.Equal(t, []int64{backup.ID}, acquired)
			if tc.advanced == "true" {
				require.Equal(t, 1, decision.CandidateCount)
			}
			selection.ReleaseFunc()

			// A retry that excludes the backup cannot reintroduce the cooled
			// model through its other alias, a sticky preference or a wait plan.
			selection, _, err = svc.SelectAccountWithScheduler(ctx, &groupID, "resp_cooling", "sticky", "second-alias", map[int64]struct{}{backup.ID: {}}, OpenAIUpstreamTransportAny, false)
			require.Error(t, err)
			require.Nil(t, selection)
			require.Equal(t, []int64{backup.ID}, acquired)
			selection, err = svc.SelectAccountByPreviousResponseID(ctx, &groupID, "resp_cooling", "upstream", nil, false)
			require.NoError(t, err)
			require.NotNil(t, selection, "other target on the same response chain remains available")
			require.Equal(t, primary.ID, selection.Account.ID)
			selection.ReleaseFunc()
		})
	}
}

func TestOpenAIModelCooldownPreviousResponseRechecksStaleSnapshot(t *testing.T) {
	groupID := int64(852)
	stale := &Account{ID: 85201, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Status: StatusActive,
		Schedulable: true, Concurrency: 1, GroupIDs: []int64{groupID}}
	fresh := *stale
	now := time.Now()
	setAccountModelRateLimitSnapshot(&fresh, "gpt-5.4", now.Add(time.Hour), string(OpenAIModelUnavailableReason), now)
	cache := &openAISnapshotCacheStub{snapshotAccounts: []*Account{stale}, accountsByID: map[int64]*Account{stale.ID: stale}}
	svc := &OpenAIGatewayService{
		cfg: newSchedulerTestOpenAIWSV2Config(), accountRepo: schedulerTestOpenAIAccountRepo{accounts: []Account{fresh}},
		cache: &schedulerTestGatewayCache{}, schedulerSnapshot: &SchedulerSnapshotService{cache: cache},
	}
	ctx := t.Context()
	require.NoError(t, svc.getOpenAIWSStateStore().BindResponseAccount(ctx, groupID, "resp_stale", stale.ID, time.Hour))
	require.Zero(t, svc.ResolveAccountIDByPreviousResponseIDForScheduler(ctx, &groupID, "resp_stale", "gpt-5.4", nil, "", false))
	require.Equal(t, stale.ID, svc.ResolveAccountIDByPreviousResponseIDForScheduler(ctx, &groupID, "resp_stale", "gpt-5.3", nil, "", false))
}

func TestOpenAIVerifiedCooldownDoesNotLeakFromCanonicalAliasToChannel(t *testing.T) {
	account := &Account{Platform: PlatformOpenAI, Type: AccountTypeOAuth, Status: StatusActive, Schedulable: true}
	const requested = "openai/gpt-5.4"
	const canonical = "gpt-5.4"
	require.NotEqual(t, canonical, account.GetMappedModel(requested))
	require.Equal(t, canonical, canonicalOpenAIAccountSchedulingModel(account, requested))
	channelCtx := WithOpenAIForwardModel(t.Context(), "gpt-5.3", false)
	require.NotEqual(t, canonical, openAIModelCooldownTarget(channelCtx, account, requested))
	now := time.Now()
	setAccountModelRateLimitSnapshot(account, canonical, now.Add(time.Hour), string(OpenAIModelUnavailableReason), now)
	require.False(t, account.IsSchedulableForModelWithContext(t.Context(), requested))
	require.Equal(t, []string{requested, canonical}, account.modelRateLimitKeysForRequest(t.Context(), requested))
	require.True(t, account.IsSchedulableForModelWithContext(channelCtx, requested))
	setAccountModelRateLimitSnapshot(account, canonical, now.Add(time.Hour), "custom_rule", now)
	require.False(t, account.IsSchedulableForModelWithContext(channelCtx, requested), "legacy normalized cooldown remains effective")
}
