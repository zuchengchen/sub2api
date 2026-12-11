package repository

import (
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

func newTotpCacheForTest(t *testing.T) (service.TotpCache, *miniredis.Miniredis) {
	t.Helper()
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	return NewTotpCache(client), server
}

func TestTotpVerifyResultPreservesLegacyCounterAndLockExpiry(t *testing.T) {
	cache, server := newTotpCacheForTest(t)
	const key = "totp:attempts:42"
	const ttl = 15 * time.Minute
	require.NoError(t, server.Set(key, "3"))
	server.SetTTL(key, time.Minute)

	for _, want := range []int{4, 5} {
		server.FastForward(10 * time.Second)
		locked, err := cache.RecordVerifyResult(t.Context(), 42, false, 5, ttl)
		require.NoError(t, err)
		require.False(t, locked, "the fifth failure still gets the invalid-code response")
		count, err := cache.GetVerifyAttempts(t.Context(), 42)
		require.NoError(t, err)
		require.Equal(t, want, count)
		require.Equal(t, ttl, server.TTL(key))
	}

	server.FastForward(2 * time.Minute)
	for _, valid := range []bool{true, false} {
		locked, err := cache.RecordVerifyResult(t.Context(), 42, valid, 5, ttl)
		require.NoError(t, err)
		require.True(t, locked)
		require.Equal(t, 13*time.Minute, server.TTL(key))
	}
	server.FastForward(13 * time.Minute)
	locked, err := cache.RecordVerifyResult(t.Context(), 42, true, 5, ttl)
	require.NoError(t, err)
	require.False(t, locked)
	require.False(t, server.Exists(key))
}

func TestTotpVerifyResultConcurrentCompletionsRespectTheLock(t *testing.T) {
	cache, server := newTotpCacheForTest(t)
	const key = "totp:attempts:42"
	const workers = 16
	const ttl = 15 * time.Minute
	run := func(valid bool) int {
		t.Helper()
		type result struct {
			locked bool
			err    error
		}
		start := make(chan struct{})
		results := make(chan result, workers)
		for range workers {
			go func() {
				<-start
				locked, err := cache.RecordVerifyResult(t.Context(), 42, valid, 5, ttl)
				results <- result{locked, err}
			}()
		}
		close(start)
		lockedCount := 0
		for range workers {
			outcome := <-results
			require.NoError(t, outcome.err)
			if outcome.locked {
				lockedCount++
			}
		}
		return lockedCount
	}

	require.NoError(t, server.Set(key, "4"))
	require.Zero(t, run(true))
	require.False(t, server.Exists(key), "valid concurrent checks clear the partial counter")
	require.Equal(t, workers-5, run(false))
	count, err := cache.GetVerifyAttempts(t.Context(), 42)
	require.NoError(t, err)
	require.Equal(t, 5, count)
	require.Equal(t, workers, run(true), "late valid checks cannot clear a new lock")
	count, err = cache.GetVerifyAttempts(t.Context(), 42)
	require.NoError(t, err)
	require.Equal(t, 5, count)
}

func TestTotpLoginSessionConsumedOnceAcrossConcurrentRequests(t *testing.T) {
	cache, server := newTotpCacheForTest(t)
	session := &service.TotpLoginSession{UserID: 42}
	const token = "test-temporary-session"
	require.NoError(t, cache.SetLoginSession(t.Context(), token, session, time.Minute))
	start := make(chan struct{})
	results := make(chan error, 2)
	for range 2 {
		go func() {
			<-start
			results <- cache.DeleteLoginSession(t.Context(), token)
		}()
	}
	close(start)
	successes := 0
	for range 2 {
		if err := <-results; err == nil {
			successes++
		} else {
			require.ErrorIs(t, err, service.ErrInvalidTotpLoginSession)
		}
	}
	require.Equal(t, 1, successes)
	stored, err := cache.GetLoginSession(t.Context(), token)
	require.NoError(t, err)
	require.Nil(t, stored)

	require.NoError(t, cache.SetLoginSession(t.Context(), token, session, time.Minute))
	server.FastForward(time.Minute)
	require.ErrorIs(t, cache.DeleteLoginSession(t.Context(), token), service.ErrInvalidTotpLoginSession)
}
