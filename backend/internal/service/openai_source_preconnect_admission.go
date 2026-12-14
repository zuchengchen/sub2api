package service

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
)

// CodexSourcePreconnectAccount checks the complete group membership. A pool
// with one currently available account can still have a different session owner.
func (s *OpenAIGatewayService) CodexSourcePreconnectAccount(ctx context.Context, group *Group, model string) *Account {
	if s == nil || s.cfg == nil || !s.cfg.Gateway.OpenAIWS.SourcePreconnectEnabled || s.cfg.RunMode != config.RunModeStandard ||
		s.schedulerSnapshot == nil || s.schedulerSnapshot.groupRepo == nil || s.accountRepo == nil ||
		!IsGroupContextValid(group) || !group.IsActive() || group.Platform != PlatformOpenAI || group.ModelRoutingEnabled ||
		group.ForceOpenAIFast || group.ForceOpenAIUltrafast || model == "" || openAICompositePoolActive(ctx) ||
		(group.ModelAllowlistEnabled() && !group.EffectiveModelAllowlist().Allows(model)) || ctx.Err() != nil {
		return nil
	}
	// An unrecognized, aliased or image-only target must wait for the
	// original frame and full routing decision.
	if canonical, known := normalizeKnownCodexModel(model); !known || canonical != model || isOpenAIImageGenerationModel(model) {
		return nil
	}
	ids, err := s.schedulerSnapshot.groupRepo.GetAccountIDsByGroupIDs(ctx, []int64{group.ID})
	if err != nil || len(ids) != 1 || ids[0] <= 0 {
		return nil
	}
	ctx = context.WithValue(ctx, ctxkey.Group, group)
	if s.channelService != nil {
		if _, err := s.channelService.GetChannelForGroup(ctx, group.ID); err != nil {
			return nil
		}
	}
	mapping, restricted := s.ResolveChannelMappingAndRestrict(ctx, &group.ID, model)
	if restricted || mapping.Mapped || mapping.MappedModel != model || s.checkChannelPricingRestriction(ctx, &group.ID, model) {
		return nil
	}
	ctx = s.withOpenAISchedulingModel(ctx, model, OpenAIUpstreamTransportResponsesWebsocketV2Ingress, OpenAIEndpointCapabilityChatCompletions, false)
	ctx = s.withOpenAIQuotaAutoPauseContext(ctx)
	ctx, _ = s.WithOpenAIRequestPricingContext(ctx, &group.ID)
	if group.ProfitControlEnabled && !gatewayProfitControlGateActive(ctx) {
		return nil
	}
	snapshot, err := s.schedulerSnapshot.GetAccount(ctx, ids[0])
	if err != nil || snapshot == nil || snapshot.ID != ids[0] || !s.codexSourceAccountAdmitted(ctx, group, snapshot, model) {
		return nil
	}
	current, err := s.accountRepo.GetByID(ctx, ids[0])
	if err != nil || !sameOpenAIOAuthOwner(snapshot, current) || snapshot.Concurrency != current.Concurrency ||
		valueOrZero(snapshot.ProxyID) != valueOrZero(current.ProxyID) || resolveAccountProxyURL(snapshot) != resolveAccountProxyURL(current) ||
		!s.codexSourceAccountAdmitted(ctx, group, current, model) || ctx.Err() != nil {
		return nil
	}
	return current
}

func (s *OpenAIGatewayService) codexSourceAccountAdmitted(ctx context.Context, group *Group, account *Account, model string) bool {
	if !canRecoverOpenAIOAuth(account) || openAIInferenceAccountDisabled(account) ||
		strings.TrimSpace(account.GetOpenAIAccessToken()) == "" || strings.TrimSpace(account.GetChatGPTAccountID()) == "" ||
		strings.TrimSpace(account.GetChatGPTUserID()) == "" || account.Concurrency <= 0 ||
		!account.matchesSchedulingGroup(&group.ID) || group.RequirePrivacySet && !account.IsPrivacySet() ||
		(s.pluginManager != nil && s.pluginManager.ShouldRouteOpenAIOAuth(account)) || s.openAICookieWSModeConfigured() ||
		s.getOpenAIWSProtocolResolver().Resolve(account).Transport != OpenAIUpstreamTransportResponsesWebsocketV2 ||
		validateRetiredOpenAIRequestModel(account, model, false, "") != nil ||
		account.GetMappedModel(model) != model || ResolveOpenAIAccountUpstreamModelForRequest(account, model, false) != model {
		return false
	}
	if account.ProxyID != nil && (account.Proxy == nil || *account.ProxyID != account.Proxy.ID || !account.Proxy.IsActive() || account.Proxy.IsExpired(time.Now())) {
		return false
	}
	// The normal scheduler can enqueue credit resets and persist a threshold
	// pause. A speculative connection must do neither.
	if ResolveOpenAIAutoResetCreditConfig(account).Enabled {
		return false
	}
	if s.settingService != nil && EvaluateAccountSchedulingThreshold(account, s.settingService.GetAccountSchedulingThresholds(ctx), time.Now()).ShouldPause {
		return false
	}
	return isOpenAICompatibleAccountEligibleForRequest(ctx, account, PlatformOpenAI, model, false, OpenAIEndpointCapabilityChatCompletions) &&
		account.SupportsOpenAIEndpointCapability(OpenAIEndpointCapabilityResponses) &&
		!s.isOpenAIAccountRequestRuntimeBlockedWithContext(ctx, account, model, false) &&
		!s.isOpenAIProxyStreamQuarantined(ctx, account) && !openAINearLimitBackedOff(account) &&
		(!s.needsUpstreamChannelRestrictionCheck(ctx, &group.ID) || !s.isUpstreamModelRestrictedByChannel(ctx, group.ID, account, model, false))
}

// TryCodexSourcePreconnectSlots never joins a wait queue. An unconfirmed
// grant (including a degraded key counter) cannot authorize an early dial.
func (s *ConcurrencyService) TryCodexSourcePreconnectSlots(ctx context.Context, key *APIKey, account *Account) func() {
	if s == nil || s.cache == nil || key == nil || key.ID <= 0 || key.UserID <= 0 || key.User == nil ||
		key.UserID != key.User.ID || key.User.Concurrency <= 0 || key.Concurrency < 0 ||
		account == nil || account.ID <= 0 || account.Concurrency <= 0 || ctx.Err() != nil {
		return nil
	}
	cache, ok := s.cache.(APIKeyConcurrencyCache)
	if !ok {
		return nil
	}
	users, err := s.GetUsersLoadBatch(ctx, []UserWithConcurrency{{ID: key.UserID, MaxConcurrency: key.User.Concurrency}})
	if err != nil || users[key.UserID] == nil || users[key.UserID].WaitingCount != 0 {
		return nil
	}
	if waiting, err := s.GetAccountWaitingCount(ctx, account.ID); err != nil || waiting != 0 {
		return nil
	}
	user, err := s.AcquireUserSlot(ctx, key.UserID, key.User.Concurrency)
	if err != nil || user == nil || !user.Acquired {
		return nil
	}
	keyID, requestID := key.ID, generateRequestID()
	// AcquireAPIKeySlot normally fails open on a cache error. Probe the
	// backing counter directly to preserve that behavior only for real turns.
	if key.Concurrency > 0 {
		ok, err = cache.AcquireAPIKeySlot(ctx, keyID, key.Concurrency, requestID)
	} else {
		err = cache.TrackAPIKeySlot(ctx, keyID, requestID)
	}
	releaseKey := func() {
		bg, cancel := context.WithTimeout(context.Background(), apiKeySlotTrackTimeout)
		defer cancel()
		_ = cache.ReleaseAPIKeySlot(bg, keyID, requestID)
	}
	if err != nil || !ok {
		if err != nil {
			releaseKey()
		}
		user.ReleaseFunc()
		return nil
	}
	slot, err := s.AcquireAccountSlot(ctx, account.ID, account.Concurrency)
	if err != nil || slot == nil || !slot.Acquired {
		releaseKey()
		user.ReleaseFunc()
		return nil
	}
	release := sync.OnceFunc(func() {
		slot.ReleaseFunc()
		releaseKey()
		user.ReleaseFunc()
	})
	stop := context.AfterFunc(ctx, release)
	return func() { stop(); release() }
}
