package service

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
)

const (
	openAINearLimitThresholdPercent          = 95.0
	defaultOpenAINearLimitMaxConcurrency     = 20
	defaultOpenAINearLimit429ProbeBackoffSec = 2
	defaultOpenAINearLimitTTFTThresholdMS    = 15000
	defaultOpenAINearLimitTTFTBackoffSec     = 30
	defaultOpenAIStreamFirstTokenTimeoutSec  = 60
	openAINearLimitProbeLeaseGrace           = 30 * time.Second
)

type openAINearLimitRuntimeState struct {
	backoffUntil    time.Time
	probeLeaseUntil time.Time
	reason          string
	yieldOnce       bool
}

type openAINearLimitCandidate struct {
	account     *Account
	usedPercent float64
	resetAt     time.Time
	window      string
}

type skipOpenAINearLimitKey struct{}

// WithSkipOpenAINearLimitAccounts skips chaining additional near-limit accounts
// for this request, including when a continuation needs a fallback.
func WithSkipOpenAINearLimitAccounts(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, skipOpenAINearLimitKey{}, true)
}

func skipOpenAINearLimitAccounts(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(skipOpenAINearLimitKey{}).(bool)
	return v
}

var (
	openAINearLimitMu    sync.Mutex
	openAINearLimitState = map[int64]*openAINearLimitRuntimeState{}
)

func openAINearLimitMaxConcurrency(cfg *config.Config) int {
	if cfg != nil && cfg.Gateway.OpenAINearLimitMaxConcurrency > 0 {
		return cfg.Gateway.OpenAINearLimitMaxConcurrency
	}
	return defaultOpenAINearLimitMaxConcurrency
}

func openAINearLimit429ProbeBackoff(cfg *config.Config) time.Duration {
	seconds := defaultOpenAINearLimit429ProbeBackoffSec
	if cfg != nil && cfg.Gateway.OpenAINearLimit429ProbeBackoffSeconds > 0 {
		seconds = cfg.Gateway.OpenAINearLimit429ProbeBackoffSeconds
	}
	return time.Duration(seconds) * time.Second
}

func openAINearLimitTTFTThreshold(cfg *config.Config) time.Duration {
	ms := defaultOpenAINearLimitTTFTThresholdMS
	if cfg != nil && cfg.Gateway.OpenAINearLimitTTFTThresholdMS > 0 {
		ms = cfg.Gateway.OpenAINearLimitTTFTThresholdMS
	}
	return time.Duration(ms) * time.Millisecond
}

func openAINearLimitTTFTBackoff(cfg *config.Config) time.Duration {
	seconds := defaultOpenAINearLimitTTFTBackoffSec
	if cfg != nil && cfg.Gateway.OpenAINearLimitTTFTBackoffSeconds > 0 {
		seconds = cfg.Gateway.OpenAINearLimitTTFTBackoffSeconds
	}
	return time.Duration(seconds) * time.Second
}

func streamFirstTokenTimeout(cfg *config.Config) time.Duration {
	if cfg == nil {
		return time.Duration(defaultOpenAIStreamFirstTokenTimeoutSec) * time.Second
	}
	if cfg.Gateway.StreamFirstTokenTimeout <= 0 {
		return 0
	}
	return time.Duration(cfg.Gateway.StreamFirstTokenTimeout) * time.Second
}

func openAINearLimitProbeLease(cfg *config.Config) time.Duration {
	timeout := streamFirstTokenTimeout(cfg)
	if timeout <= 0 {
		timeout = time.Duration(defaultOpenAIStreamFirstTokenTimeoutSec) * time.Second
	}
	return timeout + openAINearLimitProbeLeaseGrace
}

func effectiveOpenAIAccountConcurrency(account *Account, cfg *config.Config) int {
	if account == nil {
		return openAINearLimitMaxConcurrency(cfg)
	}
	capLimit := openAINearLimitMaxConcurrency(cfg)
	effective := account.Concurrency
	if effective <= 0 || effective > capLimit {
		return capLimit
	}
	return effective
}

func classifyOpenAINearLimitCandidate(account *Account, now time.Time) (openAINearLimitCandidate, bool) {
	if account == nil || !account.IsOpenAI() {
		return openAINearLimitCandidate{}, false
	}
	if !openAINearLimitSnapshotFresh(account.Extra, now) {
		return openAINearLimitCandidate{}, false
	}

	best, ok := openAINearLimitWindowHit(account.Extra, "5h", now)
	if seven, sevenOK := openAINearLimitWindowHit(account.Extra, "7d", now); sevenOK {
		if !ok || openAINearLimitHigherPriority(seven, best) {
			best = seven
			ok = true
		}
	}
	if !ok {
		return openAINearLimitCandidate{}, false
	}
	best.account = account
	return best, true
}

func openAINearLimitSnapshotFresh(extra map[string]any, now time.Time) bool {
	if len(extra) == 0 {
		return false
	}
	raw, ok := extra["codex_usage_updated_at"]
	if !ok || raw == nil {
		return false
	}
	updatedAt, err := parseTime(fmt.Sprint(raw))
	if err != nil {
		return false
	}
	if updatedAt.IsZero() {
		return false
	}
	return !updatedAt.After(now) && now.Sub(updatedAt) <= openAICodexAutoPauseStaleAfter
}

func openAINearLimitWindowHit(extra map[string]any, window string, now time.Time) (openAINearLimitCandidate, bool) {
	used := readOpenAIQuotaUsedPercent(extra, window)
	if used < openAINearLimitThresholdPercent {
		return openAINearLimitCandidate{}, false
	}
	if openAIQuotaWindowReset(extra, window, now) {
		return openAINearLimitCandidate{}, false
	}
	resetAt := openAINearLimitResetAt(extra, window, now)
	return openAINearLimitCandidate{usedPercent: used, resetAt: resetAt, window: window}, true
}

func openAINearLimitResetAt(extra map[string]any, window string, now time.Time) time.Time {
	if raw, ok := extra["codex_"+window+"_reset_at"]; ok && raw != nil {
		if resetAt, err := parseTime(fmt.Sprint(raw)); err == nil {
			return resetAt
		}
	}
	resetAfter := parseExtraInt(extra["codex_"+window+"_reset_after_seconds"])
	if resetAfter > 0 {
		base := now
		if updatedRaw, ok := extra["codex_usage_updated_at"]; ok {
			if updatedAt, err := parseTime(fmt.Sprint(updatedRaw)); err == nil {
				base = updatedAt
			}
		}
		return base.Add(time.Duration(resetAfter) * time.Second)
	}
	return time.Time{}
}

func openAINearLimitHigherPriority(a, b openAINearLimitCandidate) bool {
	if a.usedPercent != b.usedPercent {
		return a.usedPercent > b.usedPercent
	}
	if !a.resetAt.Equal(b.resetAt) {
		if a.resetAt.IsZero() {
			return false
		}
		if b.resetAt.IsZero() {
			return true
		}
		return a.resetAt.Before(b.resetAt)
	}
	aPri, bPri := 0, 0
	if a.account != nil {
		aPri = a.account.Priority
	}
	if b.account != nil {
		bPri = b.account.Priority
	}
	if aPri != bPri {
		return aPri < bPri
	}
	var aID, bID int64
	if a.account != nil {
		aID = a.account.ID
	}
	if b.account != nil {
		bID = b.account.ID
	}
	return aID < bID
}

// Keep the longer backoff when concurrent requests finish out of order.
// A quick response must not clear another request's 429, timeout or lease.
func recordOpenAINearLimitBackoff(account *Account, duration time.Duration, reason string) {
	now := time.Now()
	if _, ok := classifyOpenAINearLimitCandidate(account, now); !ok {
		return
	}
	openAINearLimitMu.Lock()
	defer openAINearLimitMu.Unlock()
	st := openAINearLimitState[account.ID]
	if st == nil {
		st = &openAINearLimitRuntimeState{}
		openAINearLimitState[account.ID] = st
	}
	if until := now.Add(duration); until.After(st.backoffUntil) {
		st.backoffUntil = until
		st.reason = reason
	}
}

// MarkOpenAINearLimit429 records a short in-process backoff, not a DB cooldown.
func MarkOpenAINearLimit429(account *Account) {
	markOpenAINearLimit429WithConfig(account, nil)
}

func markOpenAINearLimit429WithConfig(account *Account, cfg *config.Config) {
	recordOpenAINearLimitBackoff(account, openAINearLimit429ProbeBackoff(cfg), "429")
}

func MarkOpenAINearLimitFirstTokenTimeout(account *Account) {
	recordOpenAINearLimitBackoff(account, openAINearLimitTTFTBackoff(nil), "first_token_timeout")
}

func updateOpenAINearLimitTTFTState(account *Account, firstToken time.Duration, cfg *config.Config) {
	if firstToken > openAINearLimitTTFTThreshold(cfg) {
		recordOpenAINearLimitBackoff(account, openAINearLimitTTFTBackoff(cfg), "ttft")
	}
}

func canClaimOpenAINearLimitPreference(accountID int64, now time.Time) bool {
	openAINearLimitMu.Lock()
	defer openAINearLimitMu.Unlock()
	st := openAINearLimitState[accountID]
	return st == nil || (!now.Before(st.backoffUntil) && !now.Before(st.probeLeaseUntil))
}

// Give the ordinary scheduler the next comparable opportunity after a bonus.
// This prevents a serial stream of new sessions monopolizing one account.
func yieldOpenAINearLimitPreference(accountID int64) bool {
	openAINearLimitMu.Lock()
	defer openAINearLimitMu.Unlock()
	if st := openAINearLimitState[accountID]; st != nil && st.yieldOnce {
		st.yieldOnce = false
		return true
	}
	return false
}

func claimOpenAINearLimitPreference(accountID int64, lease time.Duration) func() {
	openAINearLimitMu.Lock()
	defer openAINearLimitMu.Unlock()
	now := time.Now()
	st := openAINearLimitState[accountID]
	if st == nil {
		st = &openAINearLimitRuntimeState{}
		openAINearLimitState[accountID] = st
	}
	if now.Before(st.probeLeaseUntil) || now.Before(st.backoffUntil) || st.yieldOnce {
		return nil
	}
	until := now.Add(lease)
	st.probeLeaseUntil = until
	return func() {
		openAINearLimitMu.Lock()
		defer openAINearLimitMu.Unlock()
		// An expired probe must not release the lease of its successor.
		if st.probeLeaseUntil == until {
			st.probeLeaseUntil = time.Time{}
			st.yieldOnce = true
		}
	}
}

func logOpenAINearLimitPrioritized(cand openAINearLimitCandidate) {
	if cand.account == nil {
		return
	}
	slog.Info("openai_near_limit_prioritized",
		"account_id", cand.account.ID,
		"window", cand.window,
		"used_percent", cand.usedPercent,
		"reset_at", cand.resetAt,
		"result", "slot_acquired",
	)
}
