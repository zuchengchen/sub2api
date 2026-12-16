package handler

import (
	"context"
	"strconv"

	"github.com/Wei-Shaw/sub2api/internal/handler/dto"
	"github.com/Wei-Shaw/sub2api/internal/pkg/response"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
)

// KeyRebindOption previews only the selected, bindable group's public model
// names. Never perform an upstream probe or disclose account IDs or mappings.
func (h *GatewayHandler) KeyRebindOption(c *gin.Context) {
	subject, ok := middleware.GetAuthSubjectFromContext(c)
	if !ok {
		response.Unauthorized(c, "User not authenticated")
		return
	}
	keyID, err := strconv.ParseInt(c.Param("id"), 10, 64)
	groupID, groupErr := strconv.ParseInt(c.Param("group_id"), 10, 64)
	if err != nil || groupErr != nil || keyID <= 0 || groupID <= 0 {
		response.BadRequest(c, "Invalid key or group ID")
		return
	}
	ctx := c.Request.Context()
	target, err := h.apiKeyService.KeyRebindTarget(ctx, keyID, subject.UserID, groupID)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	models := h.keyRebindModels(ctx, target)
	rate := target.Group.RateMultiplier
	if target.UserRate != nil {
		rate = *target.UserRate
	}
	modelRates := make(map[string]float64)
	for _, model := range models {
		if effective := service.ApplyLunaMinRateMultiplier(model, rate); effective != rate {
			modelRates[model] = effective
		}
	}
	c.Header("Cache-Control", "no-store")
	response.Success(c, gin.H{
		"from_group_id":        target.FromGroupID,
		"group":                dto.GroupFromService(target.Group).Localized(c.GetHeader("Accept-Language")),
		"user_rate_multiplier": target.UserRate,
		"models":               models,
		"model_rate_overrides": modelRates,
	})
}

func (h *GatewayHandler) keyRebindModels(ctx context.Context, target *service.KeyRebindTarget) []string {
	group := target.Group
	var models []string
	if group.Platform == service.PlatformComposite {
		models = h.compositeAvailableModels(ctx, &group.ID, "", true)
	} else {
		models = h.gatewayService.GetAvailableModels(ctx, &group.ID, group.Platform)
	}
	if !service.IsMultiProtocolAPIKeyProvider(group.Platform) && (len(models) == 0 || group.ModelAllowlistEnabled()) {
		models = modelListingSource(group.Platform, models, defaultModelIDsForPlatform(group.Platform))
	}
	if group.Platform == service.PlatformAnthropic {
		models = h.gatewayService.ExpandAnthropicLongContextModels(ctx, group, models)
	}
	models = group.EffectiveModelAllowlist().FilterForListing(service.FilterUserAccessibleModels(target.User, models))
	if models == nil {
		return []string{}
	}
	return models
}
