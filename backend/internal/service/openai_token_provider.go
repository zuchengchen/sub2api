package service

import (
	"context"
	"errors"
	"log/slog"
	"math/rand/v2"
	"strings"
	"sync/atomic"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/Wei-Shaw/sub2api/internal/util/logredact"
)

const (
	openAITokenRefreshSkew    = 5 * time.Minute
	openAITokenCacheSkew      = 5 * time.Minute
	openAILockInitialWait     = 20 * time.Millisecond
	openAILockMaxWait         = 120 * time.Millisecond
	openAILockMaxAttempts     = 5
	openAILockJitterRatio     = 0.2
	openAILockWarnThresholdMs = 250
)

// OpenAITokenRuntimeMetrics is a snapshot of refresh and lock contention metrics.
type OpenAITokenRuntimeMetrics struct {
	RefreshRequests    int64
	RefreshSuccess     int64
	RefreshFailure     int64
	LockAcquireFailure int64
	LockContention     int64
	LockWaitSamples    int64
	LockWaitTotalMs    int64
	LockWaitHit        int64
	LockWaitMiss       int64
	LastObservedUnixMs int64
}

type openAITokenRuntimeMetricsStore struct {
	refreshRequests    atomic.Int64
	refreshSuccess     atomic.Int64
	refreshFailure     atomic.Int64
	lockAcquireFailure atomic.Int64
	lockContention     atomic.Int64
	lockWaitSamples    atomic.Int64
	lockWaitTotalMs    atomic.Int64
	lockWaitHit        atomic.Int64
	lockWaitMiss       atomic.Int64
	lastObservedUnixMs atomic.Int64
}

func (m *openAITokenRuntimeMetricsStore) snapshot() OpenAITokenRuntimeMetrics {
	if m == nil {
		return OpenAITokenRuntimeMetrics{}
	}
	return OpenAITokenRuntimeMetrics{
		RefreshRequests:    m.refreshRequests.Load(),
		RefreshSuccess:     m.refreshSuccess.Load(),
		RefreshFailure:     m.refreshFailure.Load(),
		LockAcquireFailure: m.lockAcquireFailure.Load(),
		LockContention:     m.lockContention.Load(),
		LockWaitSamples:    m.lockWaitSamples.Load(),
		LockWaitTotalMs:    m.lockWaitTotalMs.Load(),
		LockWaitHit:        m.lockWaitHit.Load(),
		LockWaitMiss:       m.lockWaitMiss.Load(),
		LastObservedUnixMs: m.lastObservedUnixMs.Load(),
	}
}

func (m *openAITokenRuntimeMetricsStore) touchNow() {
	if m == nil {
		return
	}
	m.lastObservedUnixMs.Store(time.Now().UnixMilli())
}

// OpenAITokenCache token cache interface.
type OpenAITokenCache = TokenCache

type openAICachedInferenceAccountReader interface {
	GetOpenAICachedInferenceAccount(context.Context, int64) (*Account, error)
}

// OpenAITokenProvider manages access_token for OpenAI OAuth accounts.
type OpenAITokenProvider struct {
	accountRepo        AccountRepository
	tokenCache         OpenAITokenCache
	openAIOAuthService *OpenAIOAuthService
	runtimeBlocker     AccountRuntimeBlocker
	metrics            *openAITokenRuntimeMetricsStore
	refreshAPI         *OAuthRefreshAPI
	executor           OAuthRefreshExecutor
	refreshPolicy      ProviderRefreshPolicy
}

func NewOpenAITokenProvider(
	accountRepo AccountRepository,
	tokenCache OpenAITokenCache,
	openAIOAuthService *OpenAIOAuthService,
) *OpenAITokenProvider {
	return &OpenAITokenProvider{
		accountRepo:        accountRepo,
		tokenCache:         tokenCache,
		openAIOAuthService: openAIOAuthService,
		metrics:            &openAITokenRuntimeMetricsStore{},
		refreshPolicy:      OpenAIProviderRefreshPolicy(),
	}
}

// SetRefreshAPI injects unified OAuth refresh API and executor.
func (p *OpenAITokenProvider) SetRefreshAPI(api *OAuthRefreshAPI, executor OAuthRefreshExecutor) {
	p.refreshAPI = api
	p.executor = executor
}

// SetRefreshPolicy injects caller-side refresh policy.
func (p *OpenAITokenProvider) SetRefreshPolicy(policy ProviderRefreshPolicy) {
	p.refreshPolicy = policy
}

func (p *OpenAITokenProvider) SetAccountRuntimeBlocker(blocker AccountRuntimeBlocker) {
	p.runtimeBlocker = blocker
}

func (p *OpenAITokenProvider) SnapshotRuntimeMetrics() OpenAITokenRuntimeMetrics {
	if p == nil {
		return OpenAITokenRuntimeMetrics{}
	}
	p.ensureMetrics()
	return p.metrics.snapshot()
}

func (p *OpenAITokenProvider) ensureMetrics() {
	if p != nil && p.metrics == nil {
		p.metrics = &openAITokenRuntimeMetricsStore{}
	}
}

// GetAccessToken returns a valid access_token.
func (p *OpenAITokenProvider) GetAccessToken(ctx context.Context, account *Account) (string, error) {
	return p.getAccessToken(ctx, account, false)
}

func (p *OpenAITokenProvider) getAccessToken(ctx context.Context, account *Account, inference bool) (string, error) {
	p.ensureMetrics()
	if account == nil {
		return "", errors.New("account is nil")
	}
	if account.Platform != PlatformOpenAI || account.Type != AccountTypeOAuth {
		return "", errors.New("not an openai oauth account")
	}
	if inference && openAIInferenceAccountDisabled(account) {
		return "", withOpenAICredentialFailureAccount(errOpenAIInferenceAccountDisabled, account)
	}
	if p.refreshAPI != nil {
		if _, rejected := p.refreshAPI.openAIFailures.Load(account.ID); rejected {
			if p.accountRepo == nil {
				return "", errors.New("OpenAI OAuth credential state is unavailable")
			}
			latest, err := p.accountRepo.GetByID(ctx, account.ID)
			if err != nil || !sameOpenAIOAuthOwner(account, latest) {
				return "", errors.New("OpenAI OAuth credential state is unavailable")
			}
			if inference && openAIInferenceAccountDisabled(latest) {
				return "", withOpenAICredentialFailureAccount(errOpenAIInferenceAccountDisabled, latest)
			}
			if !latest.IsActive() {
				return "", errors.New("OpenAI OAuth credential state is unavailable")
			}
			if failure := p.refreshAPI.openAIRejectionForAccount(latest); failure != nil {
				if failure.accessVerifiedAt(latest, time.Now()) {
					// Use only the tested database credential. Its refresh token
					// remains rejected, including inside the proactive refresh window.
					return latest.GetOpenAIAccessToken(), nil
				}
				if !inference {
					return "", failure.err
				}
				if failure.matchesInferenceAccount(latest) {
					return "", withOpenAICredentialFailureAccount(failure.err, latest)
				}
			}
			account = latest
			if p.tokenCache != nil {
				_ = p.tokenCache.DeleteAccessToken(ctx, OpenAITokenCacheKey(account))
			}
		}
	}

	cacheKey := OpenAITokenCacheKey(account)

	// 1) Try cache first.
	if p.tokenCache != nil {
		if token, err := p.tokenCache.GetAccessToken(ctx, cacheKey); err == nil && openAICachedAccessTokenMatchesAccount(account, token) {
			if err := p.checkCachedInferenceAccount(ctx, account, inference); err != nil {
				return "", err
			}
			slog.Debug("openai_token_cache_hit", "account_id", account.ID)
			return token, nil
		} else if err != nil {
			slog.Warn("openai_token_cache_get_failed", "account_id", account.ID, "error", err)
		}
	}

	slog.Debug("openai_token_cache_miss", "account_id", account.ID)

	// 2) Refresh if needed (pre-expiry skew).
	expiresAt := openAIAccessTokenExpiresAt(account)
	managedOAuth := !account.IsOpenAIPersonalAccessToken() && !account.IsOpenAIAgentIdentity() && !strings.HasPrefix(strings.TrimSpace(account.GetOpenAIAccessToken()), "at-")
	needsRefresh := managedOAuth && codexAutomaticRefreshReason(account, time.Now()) != ""
	if managedOAuth && strings.TrimSpace(account.GetOpenAIRefreshToken()) == "" {
		if expiresAt != nil && !time.Now().Before(*expiresAt) {
			const reason = "openai access_token expired and refresh_token is missing"
			// 永久故障：缺失 refresh_token 时账号无法自愈，必须立即从调度池剔除，
			// 否则会被反复选中、每次都在 token 阶段直接返回错误，对用户呈现持续 502。
			p.disableAccountMissingRefreshToken(ctx, account, reason)
			return "", errors.New(reason)
		}
		needsRefresh = false
	}
	refreshFailed := false

	if needsRefresh && p.refreshAPI != nil && p.executor != nil {
		p.metrics.refreshRequests.Add(1)
		p.metrics.touchNow()

		result, err := p.refreshAPI.refreshIfNeeded(withOAuthRefreshRequestPath(ctx), account, p.executor, openAITokenRefreshSkew, inference)
		if err != nil {
			var rejection *openai.RefreshTokenError
			if errors.As(err, &rejection) && rejection.Permanent {
				if inference && result != nil {
					return "", withOpenAICredentialFailureAccount(rejection, result.Account)
				}
				return "", rejection
			}
			var stateUnavailable *oauthRefreshStateUnavailableError
			if errors.As(err, &stateUnavailable) || errors.Is(err, errOAuthRefreshAccountStateChanged) || errors.Is(err, errOAuthRefreshAccountRereadFailed) || ctx.Err() != nil {
				return "", errors.New("OpenAI OAuth credential state is unavailable")
			}
			if p.refreshPolicy.OnRefreshError == ProviderRefreshErrorReturn {
				return "", err
			}
			slog.Warn("openai_token_refresh_failed", "account_id", account.ID, "error", logredact.RedactText(err.Error()))
			p.metrics.refreshFailure.Add(1)
			refreshFailed = true
		} else if result == nil {
			return "", errors.New("OpenAI OAuth refresh returned no state")
		} else if !result.LockHeld && !sameOpenAIOAuthOwner(account, result.Account) {
			return "", errors.New("OpenAI OAuth credential owner changed")
		} else if result.LockHeld {
			if p.refreshPolicy.OnLockHeld == ProviderLockHeldWaitForCache {
				p.metrics.lockContention.Add(1)
				p.metrics.touchNow()
				token, waitErr := p.waitForTokenAfterLockRace(ctx, account, cacheKey)
				if waitErr != nil {
					return "", waitErr
				}
				if strings.TrimSpace(token) != "" {
					if err := p.checkCachedInferenceAccount(ctx, account, inference); err != nil {
						return "", err
					}
					slog.Debug("openai_token_cache_hit_after_wait", "account_id", account.ID)
					return token, nil
				}
			}
		} else if result.Refreshed {
			p.metrics.refreshSuccess.Add(1)
			account = result.Account
			expiresAt = openAIAccessTokenExpiresAt(account)
		} else {
			account = result.Account
			expiresAt = openAIAccessTokenExpiresAt(account)
		}
	} else if needsRefresh && p.tokenCache != nil {
		// Backward-compatible test path when refreshAPI is not injected.
		p.metrics.refreshRequests.Add(1)
		p.metrics.touchNow()
		locked, lockErr := p.tokenCache.AcquireRefreshLock(ctx, cacheKey, 30*time.Second)
		if lockErr == nil && locked {
			defer func() { _ = p.tokenCache.ReleaseRefreshLock(ctx, cacheKey) }()
		} else if lockErr != nil {
			p.metrics.lockAcquireFailure.Add(1)
			p.metrics.touchNow()
			slog.Warn("openai_token_lock_failed", "account_id", account.ID, "error", lockErr)
		} else {
			p.metrics.lockContention.Add(1)
			p.metrics.touchNow()
			token, waitErr := p.waitForTokenAfterLockRace(ctx, account, cacheKey)
			if waitErr != nil {
				return "", waitErr
			}
			if strings.TrimSpace(token) != "" {
				if err := p.checkCachedInferenceAccount(ctx, account, inference); err != nil {
					return "", err
				}
				slog.Debug("openai_token_cache_hit_after_wait", "account_id", account.ID)
				return token, nil
			}
		}
	}

	if inference && openAIInferenceAccountDisabled(account) {
		return "", withOpenAICredentialFailureAccount(errOpenAIInferenceAccountDisabled, account)
	}
	accessToken := account.GetCredential("access_token")
	if strings.TrimSpace(accessToken) == "" {
		return "", errors.New("access_token not found in credentials")
	}

	// 3) Populate cache with TTL.
	if p.tokenCache != nil {
		latestAccount, isStale := p.checkCacheFillVersion(ctx, account, inference)
		if latestAccount != nil && !sameOpenAIOAuthOwner(account, latestAccount) {
			return "", errors.New("OpenAI OAuth credential owner changed")
		}
		if inference && openAIInferenceAccountDisabled(latestAccount) {
			return "", withOpenAICredentialFailureAccount(errOpenAIInferenceAccountDisabled, latestAccount)
		}
		if isStale && latestAccount != nil {
			slog.Debug("openai_token_version_stale_use_latest", "account_id", account.ID)
			accessToken = latestAccount.GetOpenAIAccessToken()
			if strings.TrimSpace(accessToken) == "" {
				return "", errors.New("access_token not found after version check")
			}
		} else {
			ttl := 30 * time.Minute
			if refreshFailed {
				if p.refreshPolicy.FailureTTL > 0 {
					ttl = p.refreshPolicy.FailureTTL
				} else {
					ttl = time.Minute
				}
				slog.Debug("openai_token_cache_short_ttl", "account_id", account.ID, "reason", "refresh_failed")
			} else if expiresAt != nil {
				until := time.Until(*expiresAt)
				switch {
				case until > openAITokenCacheSkew:
					ttl = until - openAITokenCacheSkew
				case until > 0:
					ttl = until
				default:
					ttl = time.Minute
				}
			}
			// No JWT expiry: don't cache beyond the scheduled-refresh boundary.
			if last := account.GetCredentialAsTime("last_refresh"); last != nil && codexAutomaticRefreshReason(account, time.Now()) == "" {
				until := time.Until(last.Add(8 * 24 * time.Hour))
				if until > 0 && until < ttl {
					ttl = until
				}
			}
			if err := p.tokenCache.SetAccessToken(ctx, cacheKey, accessToken, ttl); err != nil {
				slog.Warn("openai_token_cache_set_failed", "account_id", account.ID, "error", err)
			}
		}
	}

	return accessToken, nil
}

// Cache fills must re-read the database even when scheduling just checked this
// account. Inference only needs the same owner, credentials, status and proxy ID
// as a cache hit, including the conditional disable on a free-plan downgrade.
func (p *OpenAITokenProvider) checkCacheFillVersion(ctx context.Context, account *Account, inference bool) (*Account, bool) {
	if reader, ok := p.accountRepo.(openAICachedInferenceAccountReader); inference && ok && account != nil {
		return checkTokenVersionWithReader(ctx, account, reader.GetOpenAICachedInferenceAccount)
	}
	return CheckTokenVersion(ctx, account, p.accountRepo)
}

func (p *OpenAITokenProvider) checkCachedInferenceAccount(ctx context.Context, account *Account, inference bool) error {
	if !inference || p.accountRepo == nil {
		return nil
	}
	// Selection can precede a slot wait. The same bearer may still be
	// cached when a concurrent request has disabled its account.
	readAccount := p.accountRepo.GetByID
	if repo, ok := p.accountRepo.(openAICachedInferenceAccountReader); ok {
		readAccount = repo.GetOpenAICachedInferenceAccount
	}
	current, err := readAccount(ctx, account.ID)
	if err != nil || current == nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errors.New("OpenAI OAuth credential state is unavailable")
	}
	if !sameOpenAIOAuthOwner(account, current) {
		return errors.New("OpenAI OAuth credential owner changed")
	}
	if openAIInferenceAccountDisabled(current) {
		return withOpenAICredentialFailureAccount(errOpenAIInferenceAccountDisabled, current)
	}
	return nil
}

// disableAccountMissingRefreshToken 在请求路径上发现 OpenAI OAuth 账号
// 凭证已过期且 refresh_token 缺失时，将账号标记为 error 状态。
// 这是一种永久性故障：仅靠后续请求或 TokenRefreshService 不会自愈
// （NeedsRefresh 也会因 refresh_token 为空直接跳过），
// 必须主动剔除以避免账号被持续选中导致用户端反复 502。
// 使用 background context 是因为请求 context 可能很快结束。
func (p *OpenAITokenProvider) disableAccountMissingRefreshToken(ctx context.Context, account *Account, reason string) {
	if p == nil || p.accountRepo == nil || account == nil {
		return
	}
	if isOpenAICodexTicketHarvest(ctx) {
		return
	}
	if p.runtimeBlocker != nil {
		p.runtimeBlocker.BlockAccountScheduling(account, time.Time{}, "missing_refresh_token")
	}
	bgCtx := context.Background()
	if err := p.accountRepo.SetError(bgCtx, account.ID, reason); err != nil {
		slog.Warn("openai_token_provider.set_error_failed",
			"account_id", account.ID,
			"error", err,
		)
		return
	}
	if p.tokenCache != nil {
		cacheKey := OpenAITokenCacheKey(account)
		if err := p.tokenCache.DeleteAccessToken(bgCtx, cacheKey); err != nil {
			slog.Warn("openai_token_provider.cache_delete_failed",
				"account_id", account.ID,
				"error", err,
			)
		}
	}
	slog.Warn("openai_token_provider.account_disabled_missing_refresh_token",
		"account_id", account.ID,
		"reason", reason,
	)
}

func (p *OpenAITokenProvider) waitForTokenAfterLockRace(ctx context.Context, account *Account, cacheKey string) (string, error) {
	wait := openAILockInitialWait
	totalWaitMs := int64(0)
	for i := 0; i < openAILockMaxAttempts; i++ {
		actualWait := jitterLockWait(wait)
		timer := time.NewTimer(actualWait)
		select {
		case <-ctx.Done():
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			return "", ctx.Err()
		case <-timer.C:
		}

		waitMs := actualWait.Milliseconds()
		if waitMs < 0 {
			waitMs = 0
		}
		totalWaitMs += waitMs
		p.metrics.lockWaitSamples.Add(1)
		p.metrics.lockWaitTotalMs.Add(waitMs)
		p.metrics.touchNow()

		token, err := p.tokenCache.GetAccessToken(ctx, cacheKey)
		if err == nil && openAICachedAccessTokenMatchesAccount(account, token) {
			p.metrics.lockWaitHit.Add(1)
			if totalWaitMs >= openAILockWarnThresholdMs {
				slog.Warn("openai_token_lock_wait_high", "wait_ms", totalWaitMs, "attempts", i+1)
			}
			return token, nil
		}

		if wait < openAILockMaxWait {
			wait *= 2
			if wait > openAILockMaxWait {
				wait = openAILockMaxWait
			}
		}
	}

	p.metrics.lockWaitMiss.Add(1)
	if totalWaitMs >= openAILockWarnThresholdMs {
		slog.Warn("openai_token_lock_wait_high", "wait_ms", totalWaitMs, "attempts", openAILockMaxAttempts)
	}
	return "", nil
}

func jitterLockWait(base time.Duration) time.Duration {
	if base <= 0 {
		return 0
	}
	minFactor := 1 - openAILockJitterRatio
	maxFactor := 1 + openAILockJitterRatio
	factor := minFactor + rand.Float64()*(maxFactor-minFactor)
	return time.Duration(float64(base) * factor)
}
