package service

import "context"

// composite 账号池 per-attempt 渠道策略薄包装。
//
// 背景（审查 BUG B）：channelLookupPlatform 的作用域取 ForcePlatform >
// ResolvedTargetPlatform（composite 分组）> 分组平台。池请求在选号前 ctx 没有
// resolved 平台，调度阶段 checkChannelPricingRestriction / 渠道映射按 composite
// 分组跨全部具体平台行匹配，渠道映射与定价限制被绕过。
//
// 修复方式：handler 在账号选定后构造 attempt 局部 ctx
//（WithResolvedTargetPlatform(originalCtx, account.Platform)，仅供该 attempt 的
// 渠道/计费/forward），再用本文件的入口做平台作用域策略检查。这里只复用既有
// 语义、不新增渠道服务行为：
//   - CompositePoolAttemptChannelRestricted 与调度阶段同一组合检查：
//     checkChannelPricingRestriction（requested/channel_mapped/response 计费基准）
//     + BillingModelSource=upstream 时的逐账号 upstream 模型检查，仅作用域换为
//     选中平台。
//   - CompositePoolAttemptChannelMapping 返回平台作用域的渠道映射，供
//     per-attempt 派生 channel-mapped body 与 usage 字段。
//
// 全部为纯读 + lazy cache 加载：不扣费、不写计数、不改任何持久状态。

// compositePoolDeniedPlatformsKey 携带一次请求内的 deniedPlatforms 列表。
// 与收缩候选池不同：候选池保持 immutable，selector 在 list/sticky 门上按本列表
// 过滤，sticky 账号因 denied 暂时排除时按 excluded 语义提前返回、不清粘性绑定。
type compositePoolDeniedPlatformsKey struct{}

// WithCompositePoolDeniedPlatforms 在 ctx 上写入 deniedPlatforms 副本（去重升序）。
// 空列表不改写 ctx。请求局部、不落任何持久状态。
func WithCompositePoolDeniedPlatforms(ctx context.Context, platforms []string) context.Context {
	normalized := normalizeCompositeCandidatePlatforms(platforms)
	if ctx == nil || len(normalized) == 0 {
		return ctx
	}
	return context.WithValue(ctx, compositePoolDeniedPlatformsKey{}, normalized)
}

// CompositePoolDeniedPlatformsFromContext 返回当前请求的 deniedPlatforms 快照
// （副本）；未携带时返回 nil。导出供 handler 断言与诊断。
func CompositePoolDeniedPlatformsFromContext(ctx context.Context) []string {
	if ctx == nil {
		return nil
	}
	platforms, ok := ctx.Value(compositePoolDeniedPlatformsKey{}).([]string)
	if !ok {
		return nil
	}
	out := make([]string, len(platforms))
	copy(out, platforms)
	return out
}

// compositePoolPlatformDenied 报告平台是否被本次请求的策略 deny 暂时排除。
func compositePoolPlatformDenied(ctx context.Context, platform string) bool {
	if ctx == nil || platform == "" {
		return false
	}
	for _, denied := range CompositePoolDeniedPlatformsFromContext(ctx) {
		if denied == platform {
			return true
		}
	}
	return false
}

// checkCompositePoolChannelPricingRestriction 在账号池选号前按实际候选平台判断请求是否
// 被整池渠道限制：仅当全部未被策略 deny 的候选平台都限制该模型时才在调度入口拦截，
// 避免非池内平台的渠道映射行跨平台误杀池请求。
func checkCompositePoolChannelPricingRestriction(ctx context.Context, restrictedOn func(context.Context) bool) bool {
	checked := 0
	for _, platform := range CompositeCandidatePlatformsFromContext(ctx) {
		if compositePoolPlatformDenied(ctx, platform) {
			continue
		}
		checked++
		if !restrictedOn(WithResolvedTargetPlatform(ctx, platform)) {
			return false
		}
	}
	return checked > 0
}

// Pool ownership is decided using the public name. Once a candidate platform
// is known, apply its channel mapping before checking account eligibility,
// cooldowns and upstream prices. Keep one immutable snapshot per selection.
type compositePoolModelsKey struct{}
type compositePoolModels struct {
	group      int64
	requested  string
	byPlatform map[string]openAIForwardModel
}

func compositePoolForwardModel(ctx context.Context, platform, requested string, requireCompact bool, mapping ChannelMappingResult) (openAIForwardModel, bool) {
	changed, model := mapping.OpenAITextBodyMapping(platform, requested)
	if !changed || model == "" || model == requested {
		return openAIForwardModel{}, false
	}
	forward, ok := openAIForwardModelFromContext(ctx)
	if !ok {
		forward.useCompactModelMapping = requireCompact
	}
	forward.model = model
	return forward, true
}

func withCompositePoolSchedulingModels(ctx context.Context, groupID *int64, requested string, requireCompact bool, resolve func(context.Context, int64, string) ChannelMappingResult) context.Context {
	if groupID == nil || requested == "" || !openAICompositePoolActive(ctx) {
		return ctx
	}
	if existing, ok := ctx.Value(compositePoolModelsKey{}).(*compositePoolModels); ok && existing.group == *groupID && existing.requested == requested {
		return ctx
	}
	models := &compositePoolModels{group: *groupID, requested: requested, byPlatform: make(map[string]openAIForwardModel)}
	for _, platform := range CompositeCandidatePlatformsFromContext(ctx) {
		if compositePoolPlatformDenied(ctx, platform) {
			continue
		}
		mapping := resolve(WithResolvedTargetPlatform(ctx, platform), *groupID, requested)
		if forward, changed := compositePoolForwardModel(ctx, platform, requested, requireCompact, mapping); changed {
			models.byPlatform[platform] = forward
		}
	}
	return context.WithValue(ctx, compositePoolModelsKey{}, models)
}

func compositePoolAccountModel(ctx context.Context, account *Account, requested string) (openAIForwardModel, bool) {
	if ctx == nil || account == nil {
		return openAIForwardModel{}, false
	}
	models, ok := ctx.Value(compositePoolModelsKey{}).(*compositePoolModels)
	if !ok || models.requested != requested || !account.IsOpenAICompatible() {
		return openAIForwardModel{}, false
	}
	forward, changed := models.byPlatform[account.Platform]
	return forward, changed
}

// WithCompositePoolAttemptModelMode carries the endpoint's mapping rules into
// the policy recheck, including per-account WebSocket passthrough.
func (s *OpenAIGatewayService) WithCompositePoolAttemptModelMode(ctx context.Context, model string, transport OpenAIUpstreamTransport, capability OpenAIEndpointCapability) context.Context {
	return s.withOpenAISchedulingModel(ctx, model, transport, capability, false)
}

func (s *OpenAIGatewayService) CompositePoolAttemptChannelRestriction(ctx context.Context, groupID *int64, account *Account, requestedModel string, requireCompact bool) (platformRestricted bool, accountRestricted bool) {
	mapping := s.CompositePoolAttemptChannelMapping(ctx, groupID, requestedModel)
	return s.CompositePoolAttemptChannelRestrictionForMapping(ctx, groupID, account, requestedModel, requireCompact, mapping)
}

// CompositePoolAttemptChannelRestrictionForMapping checks the exact mapping
// used by this attempt. A rejected account target never excludes its siblings.
func (s *OpenAIGatewayService) CompositePoolAttemptChannelRestrictionForMapping(ctx context.Context, groupID *int64, account *Account, requestedModel string, requireCompact bool, mapping ChannelMappingResult) (platformRestricted bool, accountRestricted bool) {
	if s == nil || groupID == nil || account == nil || requestedModel == "" {
		return false, false
	}
	billingModel := billingModelForRestriction(mapping.BillingModelSource, requestedModel, mapping.MappedModel)
	if billingModel != "" && s.IsModelRestricted(ctx, *groupID, billingModel) {
		return true, false
	}
	forward, changed := compositePoolForwardModel(ctx, account.Platform, requestedModel, requireCompact, mapping)
	effective := requestedModel
	if changed {
		effective = forward.model
		ctx = context.WithValue(ctx, openAIForwardModelContextKey{}, forward)
		if account.IsOpenAICompatible() && (!supportsOpenAIRequestModel(account, effective, forward.useCompactModelMapping) ||
			account.isModelRateLimitedWithContext(ctx, effective)) {
			return false, true
		}
	} else if _, ok := openAIForwardModelFromContext(ctx); !ok && requireCompact {
		ctx = WithOpenAIForwardModel(ctx, requestedModel, true)
	}
	target := openAIModelCooldownTarget(ctx, account, effective)
	if changed && account.IsOpenAICompatible() && s.isOpenAIAccountTargetRuntimeBlocked(account, target) {
		return false, true
	}
	if mapping.BillingModelSource == BillingModelSourceUpstream && target != "" && s.IsModelRestricted(ctx, *groupID, target) {
		return false, true
	}
	return false, false
}

// CompositePoolAttemptChannelRestricted 报告选中账号平台作用域下该模型是否被
// 渠道定价限制拒绝。ctx 必须是带 ResolvedTargetPlatform=account.Platform 的
// attempt 局部 ctx。语义与调度阶段逐候选检查一致（checkChannelPricingRestriction
// + upstream 计费基准的逐账号检查），不重复检查用户配额或 RPM。
func (s *OpenAIGatewayService) CompositePoolAttemptChannelRestricted(ctx context.Context, groupID *int64, account *Account, requestedModel string, requireCompact bool) bool {
	platformRestricted, accountRestricted := s.CompositePoolAttemptChannelRestriction(ctx, groupID, account, requestedModel, requireCompact)
	return platformRestricted || accountRestricted
}

// CompositePoolAttemptChannelMapping 返回选中账号平台作用域的渠道级模型映射。
// ctx 必须是带 ResolvedTargetPlatform=account.Platform 的 attempt 局部 ctx，
// 保证映射只在该平台的映射行内解析，不跨平台串行。公开请求模型仍由调用方持有，
// 映射结果仅用于该 attempt 的 body 派生 / 计费字段。
func (s *OpenAIGatewayService) CompositePoolAttemptChannelMapping(ctx context.Context, groupID *int64, requestedModel string) ChannelMappingResult {
	if s == nil || groupID == nil {
		return ChannelMappingResult{MappedModel: requestedModel}
	}
	return s.ResolveChannelMapping(ctx, *groupID, requestedModel)
}
