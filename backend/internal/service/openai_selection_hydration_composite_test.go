//go:build unit

package service

import (
	"context"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	"github.com/stretchr/testify/require"
)

type compositeSelectionReader struct {
	*compositePoolTestRepo
	ids []int64
}

func (r *compositeSelectionReader) HasCommittedOpenAISchedulingRead(context.Context) bool {
	return true
}

func (r *compositeSelectionReader) GetOpenAIAccountForScheduling(ctx context.Context, id int64) (*Account, error) {
	r.ids = append(r.ids, id)
	return r.GetByID(ctx, id)
}

type compositeSelectionCache struct {
	selectionHydrationCache
}

func (c *compositeSelectionCache) GetSnapshot(_ context.Context, bucket SchedulerBucket) ([]*Account, bool, error) {
	for _, a := range c.accounts {
		if a.Platform == bucket.Platform && a.matchesSchedulingGroup(&bucket.GroupID) {
			return []*Account{a}, true, nil
		}
	}
	return nil, true, nil
}

func TestOpenAISelectionMixedPoolHydratesByWinner(t *testing.T) {
	const model = "my-model"
	for _, winner := range []string{PlatformOpenAI, PlatformDeepseek} {
		t.Run(winner, func(t *testing.T) {
			group := &Group{ID: 58, Platform: PlatformOpenAI, Hydrated: true, Status: StatusActive}
			ctx := context.WithValue(t.Context(), ctxkey.Group, group)
			ctx = WithCompositeCandidatePlatforms(ctx, []string{PlatformDeepseek, PlatformOpenAI})
			cfg := &config.Config{RunMode: config.RunModeStandard}
			cfg.Gateway.Scheduling.LoadBatchEnabled = false

			accounts := func(key string, concurrency int) []Account {
				out := []Account{
					compositePoolTestAccount(88034, PlatformDeepseek, group.ID, 5, map[string]any{model: "deepseek-chat"}),
					compositePoolTestAccount(88035, PlatformOpenAI, group.ID, 5, map[string]any{model: "gpt-4o"}),
				}
				for i := range out {
					if out[i].Platform == winner {
						out[i].Priority = 0
					}
					out[i].Credentials["api_key"] = key
					out[i].Concurrency = concurrency
				}
				return out
			}
			current := accounts("synthetic-current", 3)
			stale := accounts("synthetic-stale", 1)
			repo := &compositeSelectionReader{compositePoolTestRepo: &compositePoolTestRepo{accounts: current}}
			cache := &compositeSelectionCache{}
			cache.accounts = map[int64]*Account{stale[0].ID: &stale[0], stale[1].ID: &stale[1]}
			var grants, releases []int64
			slots := schedulerTestConcurrencyCache{acquiredIDs: &grants, releasedIDs: &releases}
			svc := &OpenAIGatewayService{
				cfg: cfg, accountRepo: repo, concurrencyService: NewConcurrencyService(slots),
				schedulerSnapshot: NewSchedulerSnapshotService(cache, nil, repo, nil, cfg),
			}

			result, err := svc.SelectAccountWithLoadAwareness(ctx, &group.ID, "", model, nil)
			require.NoError(t, err)
			require.NotNil(t, result)
			require.True(t, result.Acquired)
			require.NotNil(t, result.ReleaseFunc)
			result.ReleaseFunc()
			require.ElementsMatch(t, []int64{current[0].ID, current[1].ID}, repo.ids, "both candidates must be rechecked")
			require.NotNil(t, result.Account)
			require.Equal(t, winner, result.Account.Platform)
			require.Equal(t, []int64{result.Account.ID}, grants)
			require.Equal(t, grants, releases)
			if winner == PlatformOpenAI {
				require.Same(t, &current[1], result.Account, "the other candidate must not invalidate the winner's committed read")
				require.Equal(t, "synthetic-current", result.Account.Credentials["api_key"])
				require.Equal(t, 3, result.Account.Concurrency)
				require.Equal(t, 2, cache.reads, "only the initial refresh of each candidate reads Redis")
			} else {
				require.Same(t, &stale[0], result.Account, "DeepSeek retains its normal snapshot hydration")
				require.Greater(t, cache.reads, 2, "the OpenAI candidate cannot grant its proof to the DeepSeek winner")
			}
		})
	}
}
