//go:build unit

package service

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
)

func TestAPIKeyGroupInvalidationFencesConcurrentFill(t *testing.T) {
	for _, source := range []string{"database", "negative", "redis"} {
		t.Run(source, func(t *testing.T) {
			const raw = "synthetic-key"
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			oldGroup, newGroup := int64(19), int64(42)
			paused := make(chan struct{})
			resume := make(chan struct{})
			block := func() {
				close(paused)
				select {
				case <-resume:
				case <-ctx.Done():
				}
			}
			var old atomic.Bool
			old.Store(true)
			lookup := func(id *int64) *APIKey {
				return &APIKey{ID: 1, Status: StatusActive, User: &User{ID: 2}, UserID: 2, GroupID: id}
			}
			cache := &authCacheStub{}
			repo := &authRepoStub{getByKeyForAuth: func(context.Context, string) (*APIKey, error) {
				if source != "redis" && old.CompareAndSwap(true, false) {
					block()
					if source == "negative" {
						return nil, ErrAPIKeyNotFound
					}
					return lookup(&oldGroup), nil
				}
				return lookup(&newGroup), nil
			}}
			svc := NewAPIKeyService(repo, nil, nil, nil, nil, cache, &config.Config{APIKeyAuth: config.APIKeyAuthCacheConfig{
				L1Size: 1000, L1TTLSeconds: 60, L2TTLSeconds: 60, NegativeTTLSeconds: 30, Singleflight: true,
			}})
			t.Cleanup(svc.authCacheL1.Close)
			t.Cleanup(svc.authNegativeCacheL1.Close)
			cache.getAuthCache = func(ctx context.Context, hash string) (*APIKeyAuthCacheEntry, error) {
				if source == "redis" && old.CompareAndSwap(true, false) {
					stale := svc.snapshotFromAPIKey(ctx, lookup(&oldGroup))
					block()
					return &APIKeyAuthCacheEntry{Snapshot: stale}, nil
				}
				return nil, nil
			}
			type result struct {
				k   *APIKey
				err error
			}
			read := func() <-chan result {
				ch := make(chan result, 1)
				go func() { k, err := svc.GetByKey(ctx, raw); ch <- result{k, err} }()
				return ch
			}
			check := func(ch <-chan result) {
				t.Helper()
				select {
				case got := <-ch:
					require.NoError(t, got.err)
					require.NotNil(t, got.k)
					require.Equal(t, &newGroup, got.k.GroupID)
				case <-ctx.Done():
					t.Fatal("lookup waited for a previous generation")
				}
			}
			stale := read()
			select {
			case <-paused:
			case <-ctx.Done():
				t.Fatal("lookup did not pause")
			}
			svc.InvalidateAuthCacheByKey(ctx, raw)
			check(read())
			close(resume)
			check(stale)
			svc.authCacheL1.Wait()
			svc.authNegativeCacheL1.Wait()
			check(read())
			require.Len(t, cache.setAuthKeys, 1)
		})
	}
}

type staleAuthRevisionCache struct {
	authCacheStub
	readFailure bool
	writes      int
}

func (c *staleAuthRevisionCache) GetAuthCacheForFill(context.Context, string) (*APIKeyAuthCacheEntry, string, error) {
	if c.readFailure {
		return nil, "", errors.New("cache unavailable")
	}
	return nil, "1", nil
}
func (c *staleAuthRevisionCache) SetAuthCacheIfCurrent(_ context.Context, _ string, _ *APIKeyAuthCacheEntry, _ time.Duration, rev string) (bool, error) {
	c.writes++
	return rev == "2", nil
}

func TestAPIKeyGroupRedisRevisionConflict(t *testing.T) {
	for _, fail := range []bool{false, true} {
		cache := &staleAuthRevisionCache{readFailure: fail}
		var hits int64
		repo := &authRepoStub{getByKeyForAuth: func(context.Context, string) (*APIKey, error) {
			hits++
			group := hits
			return &APIKey{ID: 1, User: &User{ID: 3}, UserID: 3, GroupID: &group}, nil
		}}
		svc := NewAPIKeyService(repo, nil, nil, nil, nil, cache, &config.Config{APIKeyAuth: config.APIKeyAuthCacheConfig{
			L1Size: 1000, L1TTLSeconds: 60, L2TTLSeconds: 60, Singleflight: true,
		}})
		t.Cleanup(svc.authCacheL1.Close)
		got, err := svc.GetByKey(t.Context(), "synthetic-revision")
		require.NoError(t, err)
		want := int64(2)
		if fail {
			want = 1
		}
		require.Equal(t, want, hits)
		require.Equal(t, &want, got.GroupID)
		require.Equal(t, int(want)-1, cache.writes)
		require.Empty(t, cache.setAuthKeys)
		svc.authCacheL1.Wait()
		_, hit := svc.authCacheL1.Get(svc.authCacheKey("synthetic-revision"))
		require.False(t, hit)
	}
}
