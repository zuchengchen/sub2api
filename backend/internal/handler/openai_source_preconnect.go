package handler

import (
	"context"
	"crypto/subtle"
	"slices"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/config"
	middleware2 "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
)

// A prewarm declaration is a routing hint, never authority for a response.
// If any precondition is uncertain, wait for the normal first-frame admission.
func (h *OpenAIGatewayHandler) prepareCodexSourcePreconnect(ctx context.Context, c *gin.Context, key *service.APIKey, subject middleware2.AuthSubject) (*service.CodexSourcePreconnection, func(), error) {
	if h.cfg == nil || !h.cfg.Gateway.OpenAIWS.SourcePreconnectEnabled || h.cfg.RunMode != config.RunModeStandard ||
		h.cfg.Gateway.OpenAIWS.MaxIngressConnectionsPerAPIKey <= 0 || h.apiKeyService == nil || h.billingCacheService == nil ||
		h.gatewayService == nil || h.concurrencyHelper == nil || ctx.Err() != nil {
		return nil, nil, nil
	}
	model := h.gatewayService.CodexSourcePreconnectModel(c)
	if !codexSourceKeyAdmitted(c, key, subject, model) {
		return nil, nil, nil
	}
	// Re-read the key, user and group. Middleware has checked IP rules for the
	// original key. Changed rules or identity require ordinary admission.
	current, err := h.apiKeyService.GetByID(ctx, key.ID)
	if err != nil || !codexSourceKeyAdmitted(c, current, subject, model) ||
		current.ID != key.ID || current.Group.ID != key.Group.ID || current.Group.SubscriptionType != key.Group.SubscriptionType ||
		subtle.ConstantTimeCompare([]byte(current.Key), []byte(key.Key)) != 1 ||
		!slices.Equal(current.IPWhitelist, key.IPWhitelist) || !slices.Equal(current.IPBlacklist, key.IPBlacklist) ||
		h.findBlockedCyberSessionForAPIKey(c, current, nil) != "" {
		return nil, nil, nil
	}
	subscription, _ := middleware2.GetSubscriptionFromContext(c)
	if !h.billingCacheService.CodexSourceBillingEligible(ctx, current, subscription) {
		return nil, nil, nil
	}
	account := h.gatewayService.CodexSourcePreconnectAccount(ctx, current.Group, model)
	if account == nil || !apiKeyCanAccessAccountModels(c, key, account, false, model) ||
		!apiKeyCanAccessAccountModels(c, current, account, false, model) {
		return nil, nil, nil
	}
	release := h.concurrencyHelper.concurrencyService.TryCodexSourcePreconnectSlots(ctx, current, account)
	if release == nil {
		return nil, nil, nil
	}
	handedOff := false
	defer func() {
		if !handedOff {
			release()
		}
	}()
	if ctx.Err() != nil {
		return nil, nil, nil
	}
	pre, err := h.gatewayService.PreconnectCodexSourceWebSocket(ctx, c, account, model)
	if err != nil || pre == nil {
		if pre != nil {
			pre.Close()
		}
		return nil, nil, err
	}
	handedOff = true
	return pre, release, nil
}

func codexSourceKeyAdmitted(c *gin.Context, key *service.APIKey, subject middleware2.AuthSubject, model string) bool {
	if model == "" || model != strings.TrimSpace(model) || key == nil || key.ID <= 0 || key.Key == "" ||
		subject.UserID <= 0 || key.UserID != subject.UserID || key.User == nil || key.User.ID != subject.UserID ||
		!key.IsActive() || !key.User.IsActive() || key.IsExpired() || key.IsQuotaExhausted() ||
		subject.Concurrency <= 0 || subject.Concurrency != key.User.Concurrency ||
		!service.IsGroupContextValid(key.Group) || key.GroupID == nil || *key.GroupID != key.Group.ID ||
		!key.Group.IsActive() || key.Group.Platform != service.PlatformOpenAI ||
		openAICompatibleRequestPlatform(c.Request.Context(), key) != service.PlatformOpenAI ||
		key.Group.ModelRoutingEnabled || key.Group.ForceOpenAIFast || key.Group.ForceOpenAIUltrafast {
		return false
	}
	candidates := []string{model}
	return rejectedOpenAIGroupClaudeModel(key, candidates) == "" &&
		blockedModelAllowlistCandidate(key.Group, candidates) == "" && apiKeyCanAccessModels(c, key, model)
}
