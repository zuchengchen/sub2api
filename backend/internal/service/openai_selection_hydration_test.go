//go:build unit

package service

import (
	"context"
	"errors"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	"github.com/stretchr/testify/require"
)

type selectionHydrationCache struct {
	snapshotHydrationCache
	reads int
}

func (c *selectionHydrationCache) GetAccount(ctx context.Context, id int64) (*Account, error) {
	c.reads++
	return c.snapshotHydrationCache.GetAccount(ctx, id)
}

type selectionCommittedRepo struct {
	*schedulingReaderStub
	committed bool
}

func (r *selectionCommittedRepo) HasCommittedOpenAISchedulingRead(context.Context) bool {
	return r.committed
}

type selectionSlotHook struct {
	schedulerTestConcurrencyCache
	afterGrant func()
}

func (c *selectionSlotHook) AcquireAccountSlot(ctx context.Context, id int64, limit int, requestID string) (bool, error) {
	ok, err := c.schedulerTestConcurrencyCache.AcquireAccountSlot(ctx, id, limit, requestID)
	if ok && c.afterGrant != nil {
		c.afterGrant()
	}
	return ok, err
}

func TestOpenAISelectionUsesCommittedAccount(t *testing.T) {
	for _, tc := range []struct {
		name                               string
		noBatch, sticky, wait, loadFailure bool
	}{
		{name: "batch"},
		{name: "batch_sticky", sticky: true},
		{name: "sticky_wait", sticky: true, wait: true},
		{name: "load_failure", loadFailure: true},
		{name: "ordinary", noBatch: true},
		{name: "ordinary_sticky", noBatch: true, sticky: true},
		{name: "ordinary_wait", noBatch: true, wait: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			group := &Group{ID: 42, Platform: PlatformOpenAI, Hydrated: true, Status: StatusActive}
			ctx := context.WithValue(t.Context(), ctxkey.Group, group)
			cfg := &config.Config{RunMode: config.RunModeStandard}
			cfg.Gateway.Scheduling.LoadBatchEnabled = !tc.noBatch
			cfg.Gateway.Scheduling.StickySessionMaxWaiting = 2
			cached := Account{ID: 88031, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Status: StatusActive, Schedulable: true,
				GroupIDs: []int64{group.ID}, Concurrency: 1, Credentials: map[string]any{"access_token": "synthetic-stale"}}
			current := cached
			current.Credentials = map[string]any{"access_token": "synthetic-current"}
			current.Concurrency = 3
			cache := &selectionHydrationCache{snapshotHydrationCache: snapshotHydrationCache{
				snapshot: []*Account{&cached}, accounts: map[int64]*Account{cached.ID: &cached},
			}}
			repo := &selectionCommittedRepo{schedulingReaderStub: &schedulingReaderStub{result: &current}, committed: true}
			var releases []int64
			slots := schedulerTestConcurrencyCache{releasedIDs: &releases, acquireResults: map[int64]bool{cached.ID: !tc.wait}}
			if tc.loadFailure {
				slots.loadBatchErr = errors.New("load unavailable")
			}
			sticky := &schedulerTestGatewayCache{}
			if tc.sticky {
				sticky.sessionBindings = map[string]int64{"openai:session": cached.ID}
			}
			svc := &OpenAIGatewayService{cfg: cfg, accountRepo: repo, cache: sticky, concurrencyService: NewConcurrencyService(slots),
				schedulerSnapshot: NewSchedulerSnapshotService(cache, nil, repo, nil, cfg)}
			result, err := svc.SelectAccountWithLoadAwareness(ctx, &group.ID, "session", "gpt-5.4", nil)
			require.NoError(t, err)
			require.NotNil(t, result)
			require.Same(t, &current, result.Account, "a complete DB read must not be overwritten by a stale account")
			require.Equal(t, "synthetic-current", result.Account.GetOpenAIAccessToken())
			require.Equal(t, []int64{current.ID}, repo.ids)
			require.Equal(t, 1, cache.reads, "only the initial candidate refresh reads Redis")
			require.Equal(t, tc.sticky, result.stickySessionHit)
			require.Equal(t, !tc.wait, result.Acquired)
			if tc.wait {
				require.NotNil(t, result.WaitPlan)
				require.Equal(t, current.Concurrency, result.WaitPlan.MaxConcurrency)
				require.Empty(t, releases)
			} else {
				require.NotNil(t, result.ReleaseFunc)
				result.ReleaseFunc()
				require.Equal(t, []int64{current.ID}, releases)
			}
		})
	}
}

func TestOpenAISelectionCompleteReadRequiresProof(t *testing.T) {
	group := &Group{ID: 57, Platform: PlatformOpenAI, Hydrated: true, Status: StatusActive}
	ctx := context.WithValue(t.Context(), ctxkey.Group, group)
	cfg := &config.Config{RunMode: config.RunModeStandard}
	cfg.Gateway.Scheduling.LoadBatchEnabled = true
	old := Account{ID: 88033, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Status: StatusActive, Schedulable: true, GroupIDs: []int64{group.ID}, Concurrency: 1}
	db := old
	cache := &selectionHydrationCache{snapshotHydrationCache: snapshotHydrationCache{snapshot: []*Account{&old}, accounts: map[int64]*Account{old.ID: &old}}}
	repo := &selectionCommittedRepo{schedulingReaderStub: &schedulingReaderStub{result: &db}}
	var grants, releases []int64
	slots := &selectionSlotHook{schedulerTestConcurrencyCache: schedulerTestConcurrencyCache{acquiredIDs: &grants, releasedIDs: &releases}}
	svc := &OpenAIGatewayService{cfg: cfg, accountRepo: repo, concurrencyService: NewConcurrencyService(slots), schedulerSnapshot: NewSchedulerSnapshotService(cache, nil, repo, nil, cfg)}
	pick := func(ctx context.Context) (*AccountSelectionResult, error) {
		return svc.SelectAccountWithLoadAwareness(ctx, &group.ID, "", "gpt-5.4", nil)
	}
	result, err := pick(ctx)
	require.NoError(t, err)
	require.Same(t, &old, result.Account, "noncommitted readers retain hydration")
	require.Equal(t, 2, cache.reads)
	result.ReleaseFunc()
	repo.committed = true
	db.GroupIDs = nil
	result, err = pick(ctx)
	require.Error(t, err)
	require.Nil(t, result, "unbinding a group does not need to change updated_at")
	require.Len(t, grants, 1)
	db.GroupIDs = []int64{group.ID}
	repo.err = errors.New("database unavailable")
	result, err = pick(ctx)
	require.Error(t, err)
	require.Nil(t, result)
	require.Len(t, grants, 1)
	repo.err = nil
	// Cancellation or an invalid group after admission must release the
	// newly acquired slot once and cannot result in a wait plan.
	canceled, cancel := context.WithCancel(ctx)
	defer cancel()
	slots.afterGrant = cancel
	result, err = pick(canceled)
	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, result)
	require.Len(t, grants, 2)
	require.Equal(t, grants, releases)
	slots.afterGrant = func() { db.GroupIDs = nil }
	result, err = pick(ctx)
	require.ErrorIs(t, err, ErrNoAvailableAccounts)
	require.Nil(t, result)
	require.Len(t, grants, 3)
	require.Equal(t, grants, releases)
}
