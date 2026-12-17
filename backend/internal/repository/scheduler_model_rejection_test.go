//go:build unit

package repository

import (
	"context"
	"errors"
	"strconv"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func setSingleRejectionLoader(t *testing.T, cache *schedulerCache, load func(context.Context, int64) (*service.Account, error)) {
	t.Helper()
	cache.setModelRejectionLoader(func(ctx context.Context, ids []int64) ([]service.Account, error) {
		require.Len(t, ids, 1)
		a, err := load(ctx, ids[0])
		if err != nil {
			return nil, err
		}
		return []service.Account{*a}, nil
	})
}

func modelRejectionAccount(at time.Time, credential string, blocked ...string) service.Account {
	a := service.Account{
		ID: 78149, Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth,
		Status: service.StatusActive, Schedulable: true, UpdatedAt: at,
		Credentials: map[string]any{"access_token": credential},
		Extra:       map[string]any{},
	}
	if len(blocked) > 0 {
		limits := make(map[string]any, len(blocked))
		for _, model := range blocked {
			limits[model] = map[string]any{
				"reason":              string(service.OpenAIModelUnavailableReason),
				"rate_limited_at":     at.Format(time.RFC3339Nano),
				"rate_limit_reset_at": at.Add(30 * time.Minute).Format(time.RFC3339Nano),
			}
		}
		a.Extra["model_rate_limits"] = limits
	}
	return a
}

func modelRejectionBuckets() []service.SchedulerBucket {
	return []service.SchedulerBucket{
		{GroupID: 27, Platform: service.PlatformOpenAI, Mode: service.SchedulerModeSingle},
		{GroupID: 27, Platform: service.PlatformOpenAI, Mode: service.SchedulerModeForced},
	}
}

func seedModelRejectionViews(t *testing.T, cache *schedulerCache, a service.Account) {
	t.Helper()
	for _, bucket := range modelRejectionBuckets() {
		token, err := cache.CaptureBucketWriteToken(t.Context(), bucket)
		require.NoError(t, err)
		require.NoError(t, cache.SetSnapshot(t.Context(), bucket, token, []service.Account{a}))
	}
	requireModelRejectionViews(t, cache, a)
}

func requireModelRejectionViews(t *testing.T, cache *schedulerCache, expected service.Account) {
	t.Helper()
	check := func(view string, account *service.Account) {
		t.Helper()
		require.NotNil(t, account, view)
		require.Equal(t, expected.ID, account.ID, view)
		require.Equal(t, expected.Extra["model_rate_limits"], account.Extra["model_rate_limits"], view)
		for _, model := range []string{"gpt-5.2", "gpt-5.3", "gpt-5.6-sol"} {
			require.Equal(t, expected.IsSchedulableForModel(model), account.IsSchedulableForModel(model), "%s %s", view, model)
		}
	}
	full, err := cache.GetAccount(t.Context(), expected.ID)
	require.NoError(t, err)
	check("full", full)
	require.Equal(t, expected.Credentials, full.Credentials)
	raw, err := cache.rdb.Get(t.Context(), schedulerAccountMetaKey(strconv.FormatInt(expected.ID, 10))).Result()
	require.NoError(t, err)
	meta, err := decodeCachedAccount(raw)
	require.NoError(t, err)
	check("metadata", meta)
	require.NotContains(t, meta.Credentials, "access_token")
	for _, bucket := range modelRejectionBuckets() {
		snapshot, hit, err := cache.GetSnapshot(t.Context(), bucket)
		require.NoError(t, err)
		require.True(t, hit)
		require.Len(t, snapshot, 1)
		check(bucket.String(), snapshot[0])
	}
}

// Acquire a valid bucket token before the intervening commit. The bucket
// lifecycle does not change when another writer refreshes just one account.
func delayedModelRejectionWrite(t *testing.T, cache *schedulerCache, writer string, a service.Account) func() error {
	t.Helper()
	if writer == "SetAccount" {
		return func() error { return cache.SetAccount(t.Context(), &a) }
	}
	require.Equal(t, "SetSnapshot", writer)
	bucket := modelRejectionBuckets()[0]
	token, err := cache.CaptureBucketWriteToken(t.Context(), bucket)
	require.NoError(t, err)
	return func() error {
		return cache.SetSnapshot(t.Context(), bucket, token, []service.Account{a})
	}
}

// A worker reads before a commit and publishes after it. Equal Astra versions
// and transaction start times cannot determine the order of SQL commits.
func TestOpenAIModelRejectionDelayedPublication(t *testing.T) {
	for _, writer := range []string{"SetSnapshot", "SetAccount"} {
		for _, direction := range []string{"reject", "clear"} {
			for _, order := range []string{"normal", "equal", "inverted"} {
				t.Run(writer+"/"+direction+"/"+order, func(t *testing.T) {
					cache := newSchedulerCacheUnit(t)
					now := time.Now().UTC().Truncate(time.Second).Add(-time.Minute)
					old := now
					switch order {
					case "normal":
						old = now.Add(-time.Second)
					case "inverted":
						old = now.Add(time.Second)
					}
					stale := modelRejectionAccount(old, "same")
					fresh := modelRejectionAccount(now, "same", "gpt-5.2")
					if direction == "clear" {
						stale = modelRejectionAccount(old, "same", "gpt-5.2")
						fresh = modelRejectionAccount(now, "same")
					}
					require.Equal(t, direction == "clear", fresh.IsSchedulableForModel("gpt-5.2"))
					require.True(t, fresh.IsSchedulableForModel("gpt-5.6-sol"))
					seedModelRejectionViews(t, cache, stale)
					publish := delayedModelRejectionWrite(t, cache, writer, stale)
					load := func(_ context.Context, id int64) (*service.Account, error) {
						require.Equal(t, fresh.ID, id)
						return &fresh, nil
					}
					setSingleRejectionLoader(t, cache, load)
					require.NoError(t, cache.refreshOpenAIQuotaSnapshot(t.Context(), fresh.ID, load))
					requireModelRejectionViews(t, cache, fresh)
					require.NoError(t, publish())
					requireModelRejectionViews(t, cache, fresh)
				})
			}
		}
	}
}

// The committed row may differ from both the cached and incoming versions.
// Keeping either version, or merging their cooldowns, can restore a denial
// cleared on reauthorization or drop a newly denied model.
func TestOpenAIModelRejectionConflictUsesCommittedAccount(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second).Add(-time.Minute)
	for _, writer := range []string{"SetAccount", "SetSnapshot"} {
		for _, tc := range []struct {
			name                        string
			cached, incoming, committed service.Account
		}{
			{
				name:      "credentials_rotated",
				cached:    modelRejectionAccount(now, "old", "gpt-5.2"),
				incoming:  modelRejectionAccount(now, "old"),
				committed: modelRejectionAccount(now, "new"),
			},
			{
				name:      "old_credential_rejected",
				cached:    modelRejectionAccount(now, "new"),
				incoming:  modelRejectionAccount(now, "old", "gpt-5.2"),
				committed: modelRejectionAccount(now, "new"),
			},
			{
				name:      "different_rejections",
				cached:    modelRejectionAccount(now, "same", "gpt-5.2"),
				incoming:  modelRejectionAccount(now, "same", "gpt-5.3"),
				committed: modelRejectionAccount(now, "same", "gpt-5.2", "gpt-5.3"),
			},
			{
				name:      "clear_one",
				cached:    modelRejectionAccount(now, "same", "gpt-5.2", "gpt-5.3"),
				incoming:  modelRejectionAccount(now, "same", "gpt-5.2"),
				committed: modelRejectionAccount(now, "same", "gpt-5.3"),
			},
		} {
			t.Run(writer+"/"+tc.name, func(t *testing.T) {
				cache := newSchedulerCacheUnit(t)
				seedModelRejectionViews(t, cache, tc.cached)
				loads := 0
				setSingleRejectionLoader(t, cache, func(_ context.Context, id int64) (*service.Account, error) {
					require.Equal(t, tc.committed.ID, id)
					loads++
					return &tc.committed, nil
				})
				publish := delayedModelRejectionWrite(t, cache, writer, tc.incoming)
				require.NoError(t, publish())
				require.Positive(t, loads)
				requireModelRejectionViews(t, cache, tc.committed)
			})
		}
	}
}

// Another worker publishes a second rejection after the conflict reader has
// read SQL, but before that reader can publish its first result to Redis.
func TestOpenAIModelRejectionChangedDuringConflictRead(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second).Add(-time.Minute)
	for _, writer := range []string{"SetAccount", "SetSnapshot"} {
		t.Run(writer, func(t *testing.T) {
			cache := newSchedulerCacheUnit(t)
			first := modelRejectionAccount(now, "same", "gpt-5.2")
			latest := modelRejectionAccount(now, "same", "gpt-5.2", "gpt-5.3")
			seedModelRejectionViews(t, cache, first)
			loads := 0
			setSingleRejectionLoader(t, cache, func(ctx context.Context, id int64) (*service.Account, error) {
				require.Equal(t, latest.ID, id)
				loads++
				if loads == 1 {
					require.NoError(t, cache.refreshOpenAIQuotaSnapshot(ctx, id, func(context.Context, int64) (*service.Account, error) {
						return &latest, nil
					}))
					return &first, nil
				}
				return &latest, nil
			})
			publish := delayedModelRejectionWrite(t, cache, writer, modelRejectionAccount(now, "same"))
			require.NoError(t, publish())
			require.GreaterOrEqual(t, loads, 2, "conflicting publication requires another committed SQL read")
			requireModelRejectionViews(t, cache, latest)
		})
	}
}

func TestOpenAIModelRejectionConflictReadFailure(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second).Add(-time.Minute)
	for _, writer := range []string{"SetAccount", "SetSnapshot"} {
		for _, tc := range []struct {
			name string
			err  error
		}{{"timeout", context.DeadlineExceeded}, {"failure", errors.New("committed account read failed")}} {
			t.Run(writer+"/"+tc.name, func(t *testing.T) {
				cache := newSchedulerCacheUnit(t)
				cached := modelRejectionAccount(now, "new", "gpt-5.2")
				seedModelRejectionViews(t, cache, cached)
				loads := 0
				setSingleRejectionLoader(t, cache, func(_ context.Context, id int64) (*service.Account, error) {
					require.Equal(t, cached.ID, id)
					loads++
					return nil, tc.err
				})
				publish := delayedModelRejectionWrite(t, cache, writer, modelRejectionAccount(now, "old"))
				require.Error(t, publish())
				require.Positive(t, loads)
				requireModelRejectionViews(t, cache, cached)
			})
		}
	}
}

func TestOpenAIModelRejectionMatchingStateSkipsRead(t *testing.T) {
	for _, writer := range []string{"SetAccount", "SetSnapshot"} {
		for _, state := range []string{"normal", "unchanged_rejection"} {
			t.Run(writer+"/"+state, func(t *testing.T) {
				cache := newSchedulerCacheUnit(t)
				now := time.Now().UTC().Truncate(time.Second).Add(-time.Minute)
				a := modelRejectionAccount(now, "same")
				if state == "unchanged_rejection" {
					a = modelRejectionAccount(now, "same", "gpt-5.2")
				}
				seedModelRejectionViews(t, cache, a)
				loads := 0
				setSingleRejectionLoader(t, cache, func(context.Context, int64) (*service.Account, error) {
					loads++
					return nil, errors.New("unexpected database read")
				})
				// Change an unrelated field to exercise a real write.
				a.Concurrency = 7
				publish := delayedModelRejectionWrite(t, cache, writer, a)
				require.NoError(t, publish())
				require.Zero(t, loads)
				requireModelRejectionViews(t, cache, a)
				full, err := cache.GetAccount(t.Context(), a.ID)
				require.NoError(t, err)
				require.NotNil(t, full)
				require.Equal(t, a.Concurrency, full.Concurrency)
			})
		}
	}
}

func TestOpenAIModelRejectionMissingProjections(t *testing.T) {
	for _, missing := range []string{"full", "meta", "both", "corrupt"} {
		t.Run(missing, func(t *testing.T) {
			cache := newSchedulerCacheUnit(t)
			now := time.Now().UTC().Truncate(time.Second).Add(-time.Minute)
			fresh := modelRejectionAccount(now, "same", "gpt-5.2")
			seedModelRejectionViews(t, cache, fresh)
			stale := modelRejectionAccount(now, "same")
			id := strconv.FormatInt(fresh.ID, 10)
			switch missing {
			case "full":
				require.NoError(t, cache.rdb.Del(t.Context(), schedulerAccountKey(id)).Err())
			case "meta":
				require.NoError(t, cache.rdb.Del(t.Context(), schedulerAccountMetaKey(id)).Err())
			case "both":
				require.NoError(t, cache.rdb.Del(t.Context(), schedulerAccountKey(id), schedulerAccountMetaKey(id)).Err())
			case "corrupt":
				require.NoError(t, cache.rdb.MSet(t.Context(), schedulerAccountKey(id), "{", schedulerAccountMetaKey(id), "{").Err())
			}
			setSingleRejectionLoader(t, cache, func(context.Context, int64) (*service.Account, error) {
				return &fresh, nil
			})
			require.NoError(t, cache.SetAccount(t.Context(), &stale))
			requireModelRejectionViews(t, cache, fresh)
		})
	}
}

func TestOpenAIModelRejectionColdSnapshotLoadsInBatches(t *testing.T) {
	cache := newSchedulerCacheUnit(t)
	now := time.Now().UTC().Truncate(time.Second).Add(-time.Minute)
	a := modelRejectionAccount(now, "one")
	b := modelRejectionAccount(now, "two", "gpt-5.2")
	b.ID++
	freshA := modelRejectionAccount(now, "one", "gpt-5.2")
	freshB := modelRejectionAccount(now, "two")
	freshB.ID = b.ID
	reads := 0
	cache.setModelRejectionLoader(func(ctx context.Context, ids []int64) ([]service.Account, error) {
		reads++
		require.ElementsMatch(t, []int64{a.ID, b.ID}, ids)
		return []service.Account{freshB, freshA}, nil
	})
	bucket := modelRejectionBuckets()[0]
	token, err := cache.CaptureBucketWriteToken(t.Context(), bucket)
	require.NoError(t, err)
	require.NoError(t, cache.SetSnapshot(t.Context(), bucket, token, []service.Account{a, b}))
	require.Equal(t, 1, reads)
	snapshot, hit, err := cache.GetSnapshot(t.Context(), bucket)
	require.NoError(t, err)
	require.True(t, hit)
	require.Len(t, snapshot, 2)
	for i, expected := range []service.Account{freshA, freshB} {
		require.Equal(t, expected.ID, snapshot[i].ID)
		require.Equal(t, expected.Extra["model_rate_limits"], snapshot[i].Extra["model_rate_limits"])
		full, err := cache.GetAccount(t.Context(), expected.ID)
		require.NoError(t, err)
		require.NotNil(t, full)
		require.Equal(t, expected.Credentials, full.Credentials)
		require.Equal(t, expected.Extra["model_rate_limits"], full.Extra["model_rate_limits"])
	}
}

func TestOpenAIModelRejectionRepeatedConflictIsBounded(t *testing.T) {
	cache := newSchedulerCacheUnit(t)
	now := time.Now().UTC().Truncate(time.Second).Add(-time.Minute)
	latest := modelRejectionAccount(now, "same", "gpt-5.2")
	seedModelRejectionViews(t, cache, latest)
	stale := modelRejectionAccount(now.Add(-time.Second), "same", "gpt-5.2")
	require.Error(t, cache.SetAccount(t.Context(), &stale), "conflicting changes require a reader")
	requireModelRejectionViews(t, cache, latest)
	loads := 0
	setSingleRejectionLoader(t, cache, func(ctx context.Context, id int64) (*service.Account, error) {
		loads++
		latest = modelRejectionAccount(now.Add(time.Duration(loads)*time.Second), "same", "gpt-5.2")
		require.NoError(t, cache.refreshOpenAIQuotaSnapshot(ctx, id, func(context.Context, int64) (*service.Account, error) {
			return &latest, nil
		}))
		return &stale, nil
	})
	require.Error(t, cache.SetAccount(t.Context(), &stale))
	require.Equal(t, 3, loads)
	requireModelRejectionViews(t, cache, latest)
}

func TestOpenAIModelRejectionColdCacheDeletionDuringRead(t *testing.T) {
	cache := newSchedulerCacheUnit(t)
	old := modelRejectionAccount(time.Now().UTC(), "old", "gpt-5.2")
	loads := 0
	cache.setModelRejectionLoader(func(ctx context.Context, ids []int64) ([]service.Account, error) {
		require.Equal(t, []int64{old.ID}, ids)
		loads++
		if loads == 1 {
			// The committed row was deleted after reading SQL. Both Redis
			// projections are absent before and after the deletion.
			require.NoError(t, cache.DeleteAccount(ctx, old.ID))
			return []service.Account{old}, nil
		}
		return nil, nil
	})
	require.ErrorIs(t, cache.SetAccount(t.Context(), &old), service.ErrAccountNotFound)
	require.Equal(t, 2, loads)
	id := strconv.FormatInt(old.ID, 10)
	count, err := cache.rdb.Exists(t.Context(), schedulerAccountKey(id), schedulerAccountMetaKey(id)).Result()
	require.NoError(t, err)
	require.Zero(t, count)
}

func TestOpenAIModelRejectionRetryOnlyContendedAccount(t *testing.T) {
	cache := newSchedulerCacheUnit(t)
	now := time.Now().UTC().Truncate(time.Second).Add(-time.Minute)
	a := modelRejectionAccount(now, "one")
	b := modelRejectionAccount(now, "two")
	c := modelRejectionAccount(now, "three")
	b.ID++
	c.ID += 2
	require.NoError(t, cache.SetAccount(t.Context(), &c))
	c.Concurrency++
	freshA := modelRejectionAccount(now, "one", "gpt-5.2")
	freshB := modelRejectionAccount(now, "two", "gpt-5.3")
	freshB.ID = b.ID
	loads := 0
	cache.setModelRejectionLoader(func(ctx context.Context, ids []int64) ([]service.Account, error) {
		loads++
		if loads == 1 {
			require.ElementsMatch(t, []int64{a.ID, b.ID}, ids)
			require.NoError(t, cache.refreshOpenAIQuotaSnapshot(ctx, b.ID, func(context.Context, int64) (*service.Account, error) {
				return &freshB, nil
			}))
			return []service.Account{b, freshA}, nil
		}
		require.Equal(t, []int64{b.ID}, ids)
		return []service.Account{freshB}, nil
	})
	ids, err := cache.writeAccountIDs(t.Context(), []service.Account{a, b, c})
	require.NoError(t, err)
	require.Equal(t, []int64{a.ID, b.ID, c.ID}, ids)
	require.Equal(t, 2, loads)
	for _, expected := range []service.Account{freshA, freshB, c} {
		full, err := cache.GetAccount(t.Context(), expected.ID)
		require.NoError(t, err)
		require.NotNil(t, full)
		require.Equal(t, expected.Concurrency, full.Concurrency)
		require.Equal(t, expected.Extra["model_rate_limits"], full.Extra["model_rate_limits"])
	}
}

func TestOpenAIModelRejectionColdQuotaRefreshAfterDelete(t *testing.T) {
	cache := newSchedulerCacheUnit(t)
	old := modelRejectionAccount(time.Now().UTC(), "old", "gpt-5.2")
	loads := 0
	err := cache.refreshOpenAIQuotaSnapshot(t.Context(), old.ID, func(ctx context.Context, id int64) (*service.Account, error) {
		loads++
		if loads == 1 {
			require.NoError(t, cache.DeleteAccount(ctx, id))
			return &old, nil
		}
		return nil, service.ErrAccountNotFound
	})
	require.ErrorIs(t, err, service.ErrAccountNotFound)
	require.Equal(t, 2, loads)
	full, err := cache.GetAccount(t.Context(), old.ID)
	require.NoError(t, err)
	require.Nil(t, full)
}
