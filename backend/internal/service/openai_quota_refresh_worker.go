package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/google/uuid"
)

const (
	openAIQuotaSnapshotRefreshInterval = 5 * time.Minute
	openAIQuotaRefreshPageSize         = 100
	openAIQuotaRefreshConcurrency      = 4
	openAIQuotaRefreshTimeout          = time.Minute
	openAIQuotaRefreshLockKey          = "jobs:openai-quota-credit-refresh"
	openAIQuotaRefreshLease            = time.Minute
	openAICooldownAuthProbeBudget      = 12
	openAICooldownAuthProbeConcurrency = 2
	openAICooldownAuthProbeTimeout     = 20 * time.Second
	openAICooldownAuthProbeInterval    = 30 * time.Minute
	openAICooldownAuthProbeLockKey     = "jobs:openai-cooldown-auth-probe"
)

type openAIQuotaSnapshotRefresher interface {
	RefreshQuotaSnapshots(ctx context.Context, accountID int64) error
}

type openAICooldownAuthProber interface {
	probeOpenAICooldownAuth(ctx context.Context, accountID int64)
}

func shouldRefreshOpenAIQuotaSnapshots(account *Account, now time.Time) bool {
	return account != nil && account.IsOpenAIOAuth() && account.IsActive() && !account.IsSyntheticUITest() &&
		(!account.AutoPauseOnExpired || account.ExpiresAt == nil || now.Before(*account.ExpiresAt))
}

func shouldProbeOpenAICooldownAuth(account *Account, now time.Time) bool {
	if !shouldRefreshOpenAIQuotaSnapshots(account, now) || account.ID <= 0 || !account.Schedulable ||
		account.RateLimitResetAt == nil || !account.RateLimitResetAt.After(now) ||
		account.IsOpenAIAgentIdentity() || account.IsOpenAIPersonalAccessToken() {
		return false
	}
	accessToken := strings.TrimSpace(account.GetOpenAIAccessToken())
	return accessToken != "" && !strings.HasPrefix(accessToken, "at-")
}

type openAIQuotaRefreshLock interface {
	LeaderLockCache
	RenewLeaderLock(ctx context.Context, key, owner string, ttl time.Duration) (bool, error)
}

// OpenAIQuotaRefreshWorker refreshes quota snapshots and periodically verifies
// authentication for accounts that cannot receive gateway traffic during cooldown.
type OpenAIQuotaRefreshWorker struct {
	pager               OAuthRefreshCandidatePager
	quota               openAIQuotaSnapshotRefresher
	cooldownAuth        openAICooldownAuthProber
	locks               openAIQuotaRefreshLock
	cooldownAuthAfterID int64 // Only accessed by the active scan.
	cancel              context.CancelFunc
	done                chan struct{}
}

func ProvideOpenAIQuotaRefreshWorker(accounts AccountRepository, quota *OpenAIQuotaService, locks LeaderLockCache, gateway *OpenAIGatewayService) (*OpenAIQuotaRefreshWorker, error) {
	pager, ok := accounts.(OAuthRefreshCandidatePager)
	if !ok {
		return nil, errors.New("OpenAI quota refresh requires a paged account repository")
	}
	lease, ok := locks.(openAIQuotaRefreshLock)
	if !ok {
		return nil, errors.New("OpenAI quota refresh requires a renewable leader lock")
	}
	w := &OpenAIQuotaRefreshWorker{pager: pager, quota: quota, locks: lease}
	if gateway != nil {
		w.cooldownAuth = gateway
	}
	return w, nil
}

// Start is called after the server initializes its OpenAI OAuth plugin routes.
func (w *OpenAIQuotaRefreshWorker) Start(enableCooldownAuth bool) {
	if w.cancel != nil {
		return
	}
	if !enableCooldownAuth {
		w.cooldownAuth = nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	w.cancel = cancel
	w.done = make(chan struct{})
	go func() {
		defer close(w.done)
		ticker := time.NewTicker(openAIQuotaSnapshotRefreshInterval)
		defer ticker.Stop()
		for ctx.Err() == nil {
			if err := w.run(ctx); err != nil && ctx.Err() == nil {
				slog.Warn("openai_quota_refresh_scan_failed", "error", err)
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
}

func (w *OpenAIQuotaRefreshWorker) Stop() {
	if w.cancel == nil {
		return
	}
	w.cancel()
	<-w.done
}

func (w *OpenAIQuotaRefreshWorker) run(ctx context.Context) error {
	owner := uuid.NewString()
	locked, err := w.locks.TryAcquireLeaderLock(ctx, openAIQuotaRefreshLockKey, owner, openAIQuotaRefreshLease)
	if err != nil || !locked {
		return err
	}
	defer func() {
		releaseCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = w.locks.ReleaseLeaderLock(releaseCtx, openAIQuotaRefreshLockKey, owner)
	}()

	// The slot outlives a short scan, so a peer whose ticker started later
	// cannot repeat it. The renewable run lock also covers scans spanning slots.
	slotKey := fmt.Sprintf("%s:%d", openAIQuotaRefreshLockKey, time.Now().Truncate(openAIQuotaSnapshotRefreshInterval).Unix())
	locked, err = w.locks.TryAcquireLeaderLock(ctx, slotKey, owner, openAIQuotaSnapshotRefreshInterval)
	if err != nil || !locked {
		return err
	}

	scanCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- w.refreshAll(scanCtx) }()
	ticker := time.NewTicker(openAIQuotaRefreshLease / 3)
	defer ticker.Stop()
	for {
		select {
		case err := <-done:
			return err
		case <-ctx.Done():
			cancel()
			<-done
			return ctx.Err()
		case <-ticker.C:
			renewCtx, stop := context.WithTimeout(ctx, 3*time.Second)
			ok, err := w.locks.RenewLeaderLock(renewCtx, openAIQuotaRefreshLockKey, owner, openAIQuotaRefreshLease)
			stop()
			if err != nil || !ok {
				cancel()
				<-done
				return errors.New("lost OpenAI quota refresh lease")
			}
		}
	}
}

func (w *OpenAIQuotaRefreshWorker) refreshAll(ctx context.Context) error {
	ids := make(chan int64)
	var workers sync.WaitGroup
	for range openAIQuotaRefreshConcurrency {
		workers.Go(func() {
			for id := range ids {
				if ctx.Err() != nil {
					return
				}
				callCtx, cancel := context.WithTimeout(ctx, openAIQuotaRefreshTimeout)
				err := w.quota.RefreshQuotaSnapshots(callCtx, id)
				cancel()
				if err != nil && ctx.Err() == nil {
					slog.Warn("openai_quota_refresh_account_failed", "account_id", id, "error_code", infraerrors.Reason(err))
				}
			}
		})
	}
	var probeIDs chan int64
	if w.cooldownAuth != nil {
		probeIDs = make(chan int64, openAICooldownAuthProbeBudget)
		for range openAICooldownAuthProbeConcurrency {
			workers.Go(func() {
				for id := range probeIDs {
					if ctx.Err() != nil {
						return
					}
					w.probeCooldownAuth(ctx, id)
				}
			})
		}
	}
	defer func() {
		close(ids)
		if probeIDs != nil {
			close(probeIDs)
		}
		workers.Wait()
	}()

	probeAfterID := w.cooldownAuthAfterID
	probeBudget := openAICooldownAuthProbeBudget
	var probeWrapIDs []int64
	queueProbe := func(id int64) {
		// Buffer size equals the per-scan budget, so probes never hold up quota reads.
		probeIDs <- id
		probeBudget--
		w.cooldownAuthAfterID = id
	}
	options := OAuthRefreshPageOptions{
		Platforms: []string{PlatformOpenAI}, ActiveOnly: true, Limit: openAIQuotaRefreshPageSize,
	}
	for ctx.Err() == nil {
		page, err := w.pager.ListOAuthRefreshCandidatePage(ctx, options)
		if err != nil {
			return err
		}
		if page == nil || (page.HasMore && page.NextAfterID <= options.AfterID) {
			return errors.New("invalid OpenAI quota refresh account page")
		}
		for i := range page.Accounts {
			a := &page.Accounts[i]
			now := time.Now()
			if !shouldRefreshOpenAIQuotaSnapshots(a, now) {
				continue
			}
			if probeIDs != nil && probeBudget > 0 && shouldProbeOpenAICooldownAuth(a, now) {
				if a.ID > probeAfterID {
					queueProbe(a.ID)
				} else if len(probeWrapIDs) < probeBudget {
					probeWrapIDs = append(probeWrapIDs, a.ID)
				}
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case ids <- a.ID:
			}
		}
		if !page.HasMore {
			// Once higher IDs are visited, resume from the start of the same scan.
			for _, id := range probeWrapIDs[:min(len(probeWrapIDs), probeBudget)] {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				queueProbe(id)
			}
			return nil
		}
		options.AfterID = page.NextAfterID
	}
	return ctx.Err()
}

func (w *OpenAIQuotaRefreshWorker) probeCooldownAuth(ctx context.Context, id int64) {
	callCtx, cancel := context.WithTimeout(ctx, openAICooldownAuthProbeTimeout)
	defer cancel()
	key := fmt.Sprintf("%s:%d", openAICooldownAuthProbeLockKey, id)
	claimed, err := w.locks.TryAcquireLeaderLock(callCtx, key, uuid.NewString(), openAICooldownAuthProbeInterval)
	if err != nil && ctx.Err() == nil {
		slog.Warn("openai_cooldown_auth_probe_lock_failed", "account_id", id, "error", err)
	}
	if claimed && err == nil && callCtx.Err() == nil {
		// The lease expires after the interval; it also rate-limits unsuccessful probes.
		w.cooldownAuth.probeOpenAICooldownAuth(callCtx, id)
	}
}
