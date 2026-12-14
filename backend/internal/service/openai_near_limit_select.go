package service

import (
	"sync"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
)

// Compare only against the ordinary winner. Pairwise "within five points"
// comparisons are not transitive and cannot be used in a sorting predicate.
const openAINearLimitLoadTolerance = 5 // percentage points

func openAINearLimitIdleSlot(c openAIAccountCandidateScore) bool {
	return c.account != nil && c.account.IsOpenAI() && c.loadKnown && c.loadInfo != nil &&
		c.loadInfo.WaitingCount == 0 && c.loadInfo.LoadRate < 100 &&
		(c.account.Concurrency <= 0 || c.loadInfo.CurrentConcurrency < c.account.Concurrency)
}

// The caller supplies only eligible accounts in the same scheduling tier. This
// is a tie-break for a free slot, never an independent account/queue lookup.
func openAINearLimitPreferredIndex(
	cfg *config.Config,
	winner openAIAccountCandidateScore,
	n int,
	candidateAt func(int) openAIAccountCandidateScore,
) int {
	if n < 2 || !openAINearLimitIdleSlot(winner) {
		return -1
	}
	now := time.Now()
	if _, near := classifyOpenAINearLimitCandidate(winner.account, now); near {
		return -1 // the regular scheduler already selected a near-limit account
	}
	bestIndex := -1
	var best openAINearLimitCandidate
	for i := 0; i < n; i++ {
		c := candidateAt(i)
		if !openAINearLimitIdleSlot(c) || c.account.ID == winner.account.ID ||
			c.account.Priority != winner.account.Priority ||
			c.loadInfo.CurrentConcurrency >= effectiveOpenAIAccountConcurrency(c.account, cfg) ||
			c.errorRate > winner.errorRate || c.hasTTFT != winner.hasTTFT ||
			(c.hasTTFT && (c.ttft > winner.ttft || c.ttft > float64(openAINearLimitTTFTThreshold(cfg).Milliseconds()))) {
			continue
		}
		delta := c.loadInfo.LoadRate - winner.loadInfo.LoadRate
		if delta < -openAINearLimitLoadTolerance || delta > openAINearLimitLoadTolerance {
			continue
		}
		near, ok := classifyOpenAINearLimitCandidate(c.account, now)
		if !ok || near.usedPercent >= 100 || !canClaimOpenAINearLimitPreference(c.account.ID, now) {
			continue
		}
		if bestIndex < 0 || openAINearLimitHigherPriority(near, best) {
			bestIndex, best = i, near
		}
	}
	if bestIndex >= 0 && yieldOpenAINearLimitPreference(best.account.ID) {
		return -1
	}
	return bestIndex
}

func openAINearLimitLoadScore(item accountWithLoad, loads map[int64]*AccountLoadInfo) openAIAccountCandidateScore {
	load := loads[item.account.ID] // synthesized zero load on cache miss is not a measurement
	return openAIAccountCandidateScore{account: item.account, loadInfo: load, loadKnown: load != nil}
}

func moveOpenAINearLimitFirst[T any](order []T, index int) {
	preferred := order[index]
	copy(order[1:index+1], order[:index])
	order[0] = preferred
}

// A 429 or slow first token immediately lowers the account's normal rank too.
// Keep it as a last resort; the actual cooldown/eligibility gates remain in
// charge of exclusion. Never call this on a pinned continuation.
func deferOpenAINearLimitBackoff[T any](order []T, accountOf func(T) *Account) int {
	if len(order) < 2 {
		return len(order)
	}
	openAINearLimitMu.Lock()
	defer openAINearLimitMu.Unlock()
	if len(openAINearLimitState) == 0 {
		return len(order)
	}
	now := time.Now()
	var deferred []T
	for i, item := range order {
		account := accountOf(item)
		if account != nil && account.IsOpenAI() {
			if state := openAINearLimitState[account.ID]; state != nil && now.Before(state.backoffUntil) {
				deferred = append(deferred, item)
				continue
			}
		}
		if len(deferred) > 0 {
			order[i-len(deferred)] = item
		}
	}
	available := len(order) - len(deferred)
	copy(order[available:], deferred)
	if available == 0 {
		return len(order)
	}
	return available
}

func deferOpenAINearLimitAccounts(order []*Account) {
	deferOpenAINearLimitBackoff(order, func(a *Account) *Account { return a })
}

func deferOpenAINearLimitLoads(order []accountWithLoad) int {
	return deferOpenAINearLimitBackoff(order, func(item accountWithLoad) *Account { return item.account })
}

func openAINearLimitSlotLimit(account *Account, preferred bool, cfg *config.Config) int {
	if preferred {
		return effectiveOpenAIAccountConcurrency(account, cfg)
	}
	return account.Concurrency
}

// Commit the preference only after the normal slot and fresh-account checks.
// A competing probe, a new backoff, or a changed quota snapshot cancels the
// bonus and returns the slot before trying the ordinary winner.
func bindOpenAINearLimitProbe(account *Account, result *AcquireResult, cfg *config.Config) bool {
	candidate, ok := classifyOpenAINearLimitCandidate(account, time.Now())
	var releaseLease func()
	if ok && candidate.usedPercent < 100 {
		releaseLease = claimOpenAINearLimitPreference(account.ID, openAINearLimitProbeLease(cfg))
	}
	releaseSlot := result.ReleaseFunc
	if releaseLease == nil {
		if releaseSlot != nil {
			releaseSlot()
		}
		return false
	}
	result.ReleaseFunc = sync.OnceFunc(func() {
		releaseLease()
		if releaseSlot != nil {
			releaseSlot()
		}
	})
	logOpenAINearLimitPrioritized(candidate)
	return true
}

func openAINearLimitBackedOff(account *Account) bool {
	if account == nil || !account.IsOpenAI() {
		return false
	}
	openAINearLimitMu.Lock()
	defer openAINearLimitMu.Unlock()
	state := openAINearLimitState[account.ID]
	return state != nil && time.Now().Before(state.backoffUntil)
}

func gatewayNearLimitPreference(cfg *config.Config, winner accountWithLoad, candidates []accountWithLoad, loads map[int64]*AccountLoadInfo) int {
	return openAINearLimitPreferredIndex(cfg, openAINearLimitLoadScore(winner, loads), len(candidates), func(i int) openAIAccountCandidateScore {
		return openAINearLimitLoadScore(candidates[i], loads)
	})
}
