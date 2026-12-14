package service

import (
	"context"
	"errors"
	"math"
	"time"

	"github.com/redis/go-redis/v9"
)

// CodexSourceBillingEligible receives a freshly loaded API key with its user
// and group. Inspect both persistent and cached usage without warming caches,
// resetting windows, incrementing RPM or reserving any part of a turn.
func (s *BillingCacheService) CodexSourceBillingEligible(ctx context.Context, key *APIKey, subscription *UserSubscription) bool {
	if s == nil || key == nil || key.User == nil || key.Group == nil || key.GroupID == nil ||
		key.UserID != key.User.ID || *key.GroupID != key.Group.ID || !key.IsActive() || !key.User.IsActive() ||
		!key.Group.IsActive() || key.IsQuotaExhausted() || key.IsExpired() || ctx.Err() != nil {
		return false
	}
	if breaker := s.circuitBreaker; breaker != nil {
		breaker.mu.Lock()
		closed := breaker.state == billingCircuitClosed
		breaker.mu.Unlock()
		if !closed {
			return false
		}
	}
	u, g := key.User, key.Group
	if g.IsSubscriptionType() {
		if !s.codexSourceSubscriptionAvailable(ctx, u.ID, g, subscription) {
			return false
		}
	} else {
		if !u.CanBindGroup(g.ID, g.IsExclusive) {
			// Key lookups preload the user row but not allowed-group edges.
			if s.userRepo == nil {
				return false
			}
			current, err := s.userRepo.GetByID(ctx, u.ID)
			if err != nil || current == nil || current.ID != u.ID || !current.IsActive() || !current.CanBindGroup(g.ID, g.IsExclusive) {
				return false
			}
		}
		if !s.codexSourceBalanceAvailable(ctx, u) || !s.codexSourcePlatformAvailable(ctx, u.ID) {
			return false
		}
	}
	if key.HasRateLimits() {
		if !codexSourceKeyWindowsAvailable(key) {
			return false
		}
		if s.cache != nil {
			data, err := s.cache.GetAPIKeyRateLimit(ctx, key.ID)
			if err == nil && data != nil {
				copy := *key
				w5, w1, w7 := time.Unix(data.Window5h, 0), time.Unix(data.Window1d, 0), time.Unix(data.Window7d, 0)
				copy.Window5hStart, copy.Window1dStart, copy.Window7dStart = &w5, &w1, &w7
				copy.Usage5h, copy.Usage1d, copy.Usage7d = data.Usage5h, data.Usage1d, data.Usage7d
				if !codexSourceKeyWindowsAvailable(&copy) {
					return false
				}
			} else if !errors.Is(err, redis.Nil) {
				return false
			}
		}
	}
	if s.userGroupRateRepo == nil {
		return false
	}
	override, err := s.userGroupRateRepo.GetRPMOverrideByUserAndGroup(ctx, u.ID, g.ID)
	if err != nil {
		return false
	}
	groupLimit := g.RPMLimit
	if override != nil {
		groupLimit = *override
	}
	if s.userRPMCache == nil && (groupLimit > 0 || u.RPMLimit > 0) {
		return false
	}
	if groupLimit > 0 {
		if used, err := s.userRPMCache.GetUserGroupRPM(ctx, u.ID, g.ID); err != nil || used >= groupLimit {
			return false
		}
	}
	if u.RPMLimit > 0 {
		if used, err := s.userRPMCache.GetUserRPM(ctx, u.ID); err != nil || used >= u.RPMLimit {
			return false
		}
	}
	return ctx.Err() == nil
}

func codexSourceKeyWindowsAvailable(k *APIKey) bool {
	return (k.RateLimit5h <= 0 || k.EffectiveUsage5h() < k.RateLimit5h) &&
		(k.RateLimit1d <= 0 || k.EffectiveUsage1d() < k.RateLimit1d) &&
		(k.RateLimit7d <= 0 || k.EffectiveUsage7d() < k.RateLimit7d)
}

func (s *BillingCacheService) codexSourceBalanceAvailable(ctx context.Context, u *User) bool {
	eligible := func(balance float64) bool {
		return !math.IsNaN(balance) && !math.IsInf(balance, 0) && !s.balanceBelowEligibilityThreshold(balance)
	}
	if !eligible(u.Balance) {
		return false
	}
	if s.cache == nil {
		return true
	}
	balance, err := s.cache.GetUserBalance(ctx, u.ID)
	return errors.Is(err, redis.Nil) || err == nil && eligible(balance)
}

func (s *BillingCacheService) codexSourceSubscriptionAvailable(ctx context.Context, uid int64, g *Group, sub *UserSubscription) bool {
	if sub == nil || !sub.IsActive() || sub.UserID != uid || sub.GroupID != g.ID || s.subRepo == nil {
		return false
	}
	within := func(day, week, month float64) bool {
		return (!g.HasDailyLimit() || day < *g.DailyLimitUSD) && (!g.HasWeeklyLimit() || week < *g.WeeklyLimitUSD) &&
			(!g.HasMonthlyLimit() || month < *g.MonthlyLimitUSD)
	}
	current, err := s.subRepo.GetActiveByUserIDAndGroupID(ctx, uid, g.ID)
	if err != nil || current == nil || current.ID != sub.ID || current.UserID != uid || current.GroupID != g.ID ||
		!current.IsActive() || !within(current.DailyUsageUSD, current.WeeklyUsageUSD, current.MonthlyUsageUSD) {
		return false
	}
	if s.cache == nil {
		return true
	}
	data, err := s.cache.GetSubscriptionCache(ctx, uid, g.ID)
	return errors.Is(err, redis.Nil) || err == nil && data != nil && data.Status == SubscriptionStatusActive &&
		time.Now().Before(data.ExpiresAt) && within(data.DailyUsage, data.WeeklyUsage, data.MonthlyUsage)
}

// Conservative on a window boundary: normal first-frame admission owns resets.
func (s *BillingCacheService) codexSourcePlatformAvailable(ctx context.Context, uid int64) bool {
	if s.userPlatformQuotaRepo == nil {
		return true
	}
	current, err := s.userPlatformQuotaRepo.GetByUserPlatform(ctx, uid, PlatformOpenAI)
	if err != nil {
		return false
	}
	within := func(usage float64, limit *float64) bool { return limit == nil || usage < *limit }
	if current != nil && (!within(current.DailyUsageUSD, current.DailyLimitUSD) ||
		!within(current.WeeklyUsageUSD, current.WeeklyLimitUSD) || !within(current.MonthlyUsageUSD, current.MonthlyLimitUSD)) {
		return false
	}
	if s.cache == nil {
		return true
	}
	cached, hit, err := s.cache.GetUserPlatformQuotaCache(ctx, uid, PlatformOpenAI)
	if err != nil {
		return false
	}
	return !hit || cached != nil && cached.SchemaVersion == UserPlatformQuotaCacheSchemaV1 &&
		within(cached.DailyUsageUSD, cached.DailyLimitUSD) && within(cached.WeeklyUsageUSD, cached.WeeklyLimitUSD) &&
		within(cached.MonthlyUsageUSD, cached.MonthlyLimitUSD)
}
