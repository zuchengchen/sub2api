package service

import (
	"context"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/tidwall/gjson"
)

// OpenAIQuotaCooldownExtraKey identifies a provider-confirmed quota deadline.
// The regular rate-limit fields remain the durable scheduling gates.
const OpenAIQuotaCooldownExtraKey = "openai_usage_limit_until"
const OpenAIQuotaProvisionalExtraKey = "openai_usage_limit_provisional"
const OpenAIQuotaRecoveredAtExtraKey = "openai_usage_limit_recovered_at_us"
const OpenAIQuotaExhaustedReason GatewayFailureReason = "usage_limit_reached"
const openAIQuotaRefreshInterval = time.Minute

type openAIQuotaRecoveryRepository interface {
	RecoverOpenAIQuotaCooldown(ctx context.Context, id int64, queryStartedAt, limitedAt time.Time, missing5h, missing7d bool) error
}

type openAIQuotaCooldownRepository interface {
	ClearOpenAIRateLimitIfObserved(ctx context.Context, account *Account, clearOverload bool) (bool, error)
	// expected, when set, is the rate_limited_at generation seen before a quota lookup.
	SetOpenAIQuotaCooldown(ctx context.Context, id int64, until time.Time, provisional bool, expected *time.Time) (bool, error)
}

type openAIQuotaLocalCooldown struct {
	until      time.Time
	observedAt time.Time
}

func openAIQuotaAvailable(limit *OpenAIRateLimit) bool {
	if limit == nil || !limit.Allowed || limit.LimitReached || limit.missingLimitReached ||
		(limit.PrimaryWindow == nil && limit.SecondaryWindow == nil) {
		return false
	}
	for _, window := range []*OpenAIRateLimitWindow{limit.PrimaryWindow, limit.SecondaryWindow} {
		if window != nil && (window.missingUsedPercent || !(window.UsedPercent >= 0 && window.UsedPercent < 100)) {
			return false
		}
	}
	return true
}

func openAIQuotaSignal(account *Account, status int, body []byte) (openAIUpstreamError, bool) {
	if account == nil || !account.IsOpenAIOAuth() || status != http.StatusTooManyRequests {
		return openAIUpstreamError{}, false
	}
	return openAIExplicitQuotaRejection(body)
}

// The provider error can distinguish exhausted quota from transient 429s
// without making a compatible API key eligible for OAuth cooldown writes.
func openAIExplicitQuotaRejection(body []byte) (openAIUpstreamError, bool) {
	e, ok := normalizeOpenAIUpstreamError(body)
	return e, ok && (e.StatusCode == 0 || e.StatusCode == http.StatusTooManyRequests) &&
		(e.Code == string(OpenAIQuotaExhaustedReason) || e.Type == string(OpenAIQuotaExhaustedReason)) &&
		!isOpenAIImageRateLimitError(http.StatusTooManyRequests, body) && !isOpenAIRequestScopedCapacityShed("", body)
}

func openAIQuotaDeadline(e openAIUpstreamError, headers http.Header, now time.Time) (time.Time, bool) {
	until, _, _ := openAICodexExhaustedResetAt(ParseCodexRateLimitHeaders(headers), now)
	// Only accept future reset values representable as a provider Unix timestamp.
	const maxUnix = 253402300799 // 9999-12-31
	absolute, _ := strconv.ParseInt(gjson.GetBytes(e.ErrorBody, "error.resets_at").String(), 10, 64)
	if absolute <= now.Unix() || absolute > maxUnix {
		relative, _ := strconv.ParseInt(gjson.GetBytes(e.ErrorBody, "error.resets_in_seconds").String(), 10, 64)
		if relative > 0 && relative <= maxUnix-now.Unix() {
			absolute = now.Unix() + relative
		}
	}
	if absolute > now.Unix() && absolute <= maxUnix && absolute > until.Unix() {
		until = time.Unix(absolute, 0)
	}
	if retry := parseRetryAfterResetTime(headers, now); retry != nil && retry.After(until) {
		until = *retry
	}
	if until.After(now) {
		return until, true
	}
	return time.Unix(now.Unix()+int64(openAIQuotaRefreshInterval/time.Second), 0), false
}

func persistedOpenAIQuotaDeadline(a *Account, now time.Time) time.Time {
	if a == nil || a.RateLimitResetAt == nil || !a.RateLimitResetAt.After(now) {
		return time.Time{}
	}
	if sec, ok := resolveAccountExtraNumber(a.Extra, OpenAIQuotaCooldownExtraKey); ok && int64(sec) > now.Unix() {
		return time.Unix(int64(sec), 0)
	}
	return time.Time{}
}

func (s *RateLimitService) openAIQuotaDeadlineForAccount(a *Account) time.Time {
	if a == nil || !a.IsOpenAIOAuth() {
		return time.Time{}
	}
	now := time.Now()
	until := persistedOpenAIQuotaDeadline(a, now)
	if s == nil {
		return until
	}
	recoveredAt, _ := resolveAccountExtraNumber(a.Extra, OpenAIQuotaRecoveredAtExtraKey)
	for {
		value, ok := s.openAIQuotaUntil.Load(a.ID)
		if !ok {
			return until
		}
		local := value.(openAIQuotaLocalCooldown)
		if !local.until.After(now) || int64(recoveredAt) > local.observedAt.UnixMicro() {
			if s.openAIQuotaUntil.CompareAndDelete(a.ID, local) {
				return until
			}
			continue
		}
		if local.until.After(until) {
			return local.until
		}
		return until
	}
}

func (s *RateLimitService) extendLocalOpenAIQuota(id int64, until, observedAt time.Time) {
	rejection := openAIQuotaLocalCooldown{until: until, observedAt: observedAt}
	for {
		old, loaded := s.openAIQuotaUntil.LoadOrStore(id, rejection)
		if !loaded {
			return
		}
		current := old.(openAIQuotaLocalCooldown)
		next := rejection
		if current.until.After(next.until) {
			next.until = current.until
		}
		if current.observedAt.After(next.observedAt) {
			next.observedAt = current.observedAt
		}
		if s.openAIQuotaUntil.CompareAndSwap(id, current, next) {
			return
		}
	}
}

func (s *RateLimitService) handleOpenAIQuotaExhausted(ctx context.Context, a *Account, e openAIUpstreamError, headers http.Header) {
	ctx, cancel := openAIAccountStateContext(ctx)
	defer cancel()
	observedAt := time.Now()
	until, known := openAIQuotaDeadline(e, headers, observedAt)
	current := s.openAIQuotaDeadlineForAccount(a)
	s.extendLocalOpenAIQuota(a.ID, until, observedAt)
	s.cancelOpenAI429RecoveryProbe(a.ID)
	if s.accountRepo == nil {
		return
	}
	var err error
	var updated bool
	if repo, ok := s.accountRepo.(openAIQuotaCooldownRepository); ok {
		updated, err = repo.SetOpenAIQuotaCooldown(ctx, a.ID, until, !known, nil)
	} else {
		if current.After(until) {
			until = current
		}
		err = s.accountRepo.SetRateLimited(ctx, a.ID, until)
	}
	if err != nil {
		slog.Error("openai_quota_cooldown_write_failed", "account_id", a.ID, "cooldown_until", until, "error", err)
		return
	}
	persistOpenAI429PlanType(ctx, s.accountRepo, a, e.ErrorBody)
	s.persistOpenAICodexSnapshot(ctx, a, headers)
	notifyOpenAIAutoReset(a.ID)
	if updated && !known && s.openAIQuotaUsage != nil {
		// Only the writer that installed a provisional deadline launches a read,
		// including when concurrent rejections arrive on different replicas.
		go s.refreshOpenAIQuotaDeadline(a.ID, until)
	}
}

func (s *RateLimitService) refreshOpenAIQuotaDeadline(id int64, provisional time.Time) {
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	repo, ok := s.accountRepo.(openAIQuotaCooldownRepository)
	if !ok {
		return
	}
	account, err := s.accountRepo.GetByID(ctx, id)
	if err != nil || account == nil || account.RateLimitedAt == nil ||
		account.Extra[OpenAIQuotaProvisionalExtraKey] != true || !persistedOpenAIQuotaDeadline(account, time.Now()).Equal(provisional) {
		return
	}
	usage, err := s.openAIQuotaUsage(ctx, id)
	if err != nil || usage == nil || usage.freePlanObserved || usage.RateLimit == nil {
		return
	}
	now := time.Now()
	snapshot := codexUsageSnapshotFromQuota(usage, now)
	if until, _, exhausted := openAICodexExhaustedResetAt(snapshot, now); exhausted {
		if until.After(provisional) {
			updated, err := repo.SetOpenAIQuotaCooldown(ctx, id, until, false, account.RateLimitedAt)
			if err != nil {
				slog.Error("openai_quota_refresh_write_failed", "account_id", id, "error", err)
			} else if updated {
				observedAt := *account.RateLimitedAt
				if usage.QueryStartedAt > 0 {
					observedAt = time.UnixMicro(usage.QueryStartedAt)
				}
				s.extendLocalOpenAIQuota(id, until, observedAt)
			}
		}
		return
	}
	if openAIQuotaAvailable(usage.RateLimit) {
		if _, ok := s.accountRepo.(openAIQuotaRecoveryRepository); ok {
			// Keep the same observation ordering and replica invalidation as a
			// regular quota refresh when the short provisional lookup succeeds.
			quota := &OpenAIQuotaService{accountRepo: s.accountRepo}
			if err := quota.saveQuotaSnapshot(ctx, id, usage.usageSnapshotUpdates(), usage); err != nil {
				slog.Warn("openai_quota_recovery_write_failed", "account_id", id, "error", err)
			}
			return
		}
		if !account.RateLimitResetAt.Equal(provisional) {
			return
		}
		cleared, err := repo.ClearOpenAIRateLimitIfObserved(ctx, account, false)
		if err == nil && cleared {
			if value, ok := s.openAIQuotaUntil.Load(id); ok {
				local := value.(openAIQuotaLocalCooldown)
				if local.until.Equal(provisional) && (usage.QueryStartedAt == 0 || local.observedAt.UnixMicro() <= usage.QueryStartedAt) {
					s.openAIQuotaUntil.CompareAndDelete(id, local)
				}
			}
		}
	}
}

func (s *OpenAIGatewayService) quotaCooldownFailure(a *Account) *UpstreamFailoverError {
	if s == nil {
		return nil
	}
	if until := s.rateLimitService.openAIQuotaDeadlineForAccount(a); !until.IsZero() {
		return &UpstreamFailoverError{StatusCode: http.StatusTooManyRequests, Reason: OpenAIQuotaExhaustedReason,
			Scope: GatewayFailureScopeAccount, QuotaResetAt: until, QuotaAccountID: a.ID}
	}
	return nil
}

// The attempt has not been sent, so a self-contained request may try a
// different account. There is no upstream HTTP status or account penalty.
func openAIModelCooldownFailure(a *Account, upstreamModel string) *UpstreamFailoverError {
	upstreamModel = strings.TrimSpace(upstreamModel)
	if a.modelRateLimitReason(upstreamModel) != string(OpenAIModelUnavailableReason) || !a.isRateLimitActiveForKey(upstreamModel) {
		return nil
	}
	return &UpstreamFailoverError{
		Scope:             GatewayFailureScopeRequest,
		Reason:            OpenAIModelUnavailableReason,
		ClientStatusCode:  http.StatusBadRequest,
		ClientMessage:     OpenAIModelUnavailableClientMessage,
		NextAccountAction: NextAccountRetry,
	}
}

// Long-lived sockets can retain an account snapshot from before another replica
// disabled the account or saw a quota or model error. The final upstream model
// belongs to this socket's route. Only the client model belongs in a retry.
func (s *OpenAIGatewayService) quotaFailureForWSTurn(ctx context.Context, a *Account, payload []byte, originalModel, upstreamModel string) error {
	if !a.IsOpenAICompatible() {
		return nil
	}
	unavailable := a.Status == AccountStatusInactive || a.IsOpenAIFreePlan()
	modelState := a
	if !unavailable {
		var latest *Account
		var err error
		if s.schedulerSnapshot != nil {
			latest, err = s.schedulerSnapshot.GetAccount(ctx, a.ID)
		} else if repo := s.modelUnavailableAccountRepository(); repo != nil {
			latest, err = repo.GetByID(ctx, a.ID)
		}
		if err == nil && latest != nil && latest.ID == a.ID {
			// A just-selected account can be fresher than the shared cache.
			// Older snapshots also must not undo an explicit model reset.
			if !latest.UpdatedAt.Before(a.UpdatedAt) {
				modelState = latest
			}
			unavailable = latest.Status == AccountStatusInactive || latest.IsOpenAIFreePlan()
			recoveredAt, _ := resolveAccountExtraNumber(latest.Extra, OpenAIQuotaRecoveredAtExtraKey)
			if persistedOpenAIQuotaDeadline(a, time.Now()).IsZero() ||
				!persistedOpenAIQuotaDeadline(latest, time.Now()).IsZero() ||
				(a.RateLimitedAt != nil && int64(recoveredAt) > a.RateLimitedAt.UnixMicro()) {
				a = latest
			}
		}
	}
	var failure *UpstreamFailoverError
	if unavailable {
		failure = &UpstreamFailoverError{
			StatusCode:        http.StatusServiceUnavailable,
			Scope:             GatewayFailureScopeAccount,
			Reason:            OpenAIUpstreamAccessStateReason,
			NextAccountAction: NextAccountRetry,
		}
	} else if a.IsOpenAIOAuthLike() {
		failure = s.quotaCooldownFailure(a)
	}
	if failure == nil {
		failure = openAIModelCooldownFailure(modelState, upstreamModel)
	}
	if failure == nil {
		return nil
	}
	retry := openAIWSIndependentRetryPayload(payload, originalModel)
	if len(retry) == 0 && IsOpenAIModelUnavailableFailover(failure) {
		failure.NextAccountAction = NextAccountStop
	}
	return newOpenAIWSCurrentTurnFailoverError(failure, retry)
}

// captureQuotaClear invalidates only the local deadline observed before an
// explicit administrative reset. Token refresh and ordinary successful turns
// never use this path.
func captureOpenAIQuotaClear(blocker AccountRuntimeBlocker, id int64) func() {
	gw, ok := blocker.(*OpenAIGatewayService)
	if !ok || gw == nil || gw.rateLimitService == nil {
		return func() {}
	}
	state := &gw.rateLimitService.openAIQuotaUntil
	observed, present := state.Load(id)
	return func() {
		if present {
			state.CompareAndDelete(id, observed)
		}
	}
}
