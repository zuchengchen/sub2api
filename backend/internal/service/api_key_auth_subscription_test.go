//go:build unit

package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
)

func TestAPIKeyAuthSubscriptionFencesPositiveAndNegativeCache(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	sessions := make(chan func())
	lost := make(chan struct{}, 1)
	cache := &authInvalidationCacheStub{subscribeFn: func(sub context.Context, _ func(string)) error {
		select {
		case sessions <- func() { NotifyAuthCacheSubscriptionReady(sub) }:
		case <-sub.Done():
			return sub.Err()
		}
		select {
		case <-lost:
			return errors.New("subscription lost")
		case <-sub.Done():
			return sub.Err()
		}
	}}
	nextSession := func() func() {
		t.Helper()
		select {
		case acknowledge := <-sessions:
			return acknowledge
		case <-ctx.Done():
			t.Fatal("subscriber did not start")
			return nil
		}
	}
	group, missing := int64(19), "missing-at-startup"
	repo := &authRepoStub{getByKeyForAuth: func(_ context.Context, key string) (*APIKey, error) {
		if key == missing {
			return nil, ErrAPIKeyNotFound
		}
		id := group
		return &APIKey{ID: 1, Status: StatusActive, User: &User{ID: 2}, UserID: 2, GroupID: &id}, nil
	}}
	svc := NewAPIKeyService(repo, nil, nil, nil, nil, cache, &config.Config{APIKeyAuth: config.APIKeyAuthCacheConfig{
		L1Size: 1000, L1TTLSeconds: 60, NegativeTTLSeconds: 60, Singleflight: true,
	}})
	defer svc.authCacheL1.Close()
	defer svc.authNegativeCacheL1.Close()
	defer svc.StopAuthCacheInvalidationSubscriber()
	read := func(key string) {
		t.Helper()
		got, err := svc.GetByKey(ctx, key)
		if key == missing {
			require.ErrorIs(t, err, ErrAPIKeyNotFound)
			return
		}
		require.NoError(t, err)
		require.Equal(t, &group, got.GroupID)
	}
	warm := func() {
		t.Helper()
		read("positive")
		read(missing)
		svc.authCacheL1.Wait()
		svc.authNegativeCacheL1.Wait()
		lookups := svc.AuthLookupMetrics().Total
		read("positive")
		read(missing)
		require.Equal(t, lookups, svc.AuthLookupMetrics().Total)
	}

	// Entries loaded before startup and before a transparent reconnection
	// may both predate mutations whose invalidations were missed.
	warm()
	svc.StartAuthCacheInvalidationSubscriber(ctx)
	ack := nextSession()
	group, missing = 20, "missing-at-reconnect"
	ack()
	read("positive")
	read("missing-at-startup")
	warm()
	group, missing = 21, "missing-during-outage"
	ack()
	read("positive")
	read("missing-at-reconnect")
	require.EqualValues(t, 1, svc.AuthCacheInvalidationSubscriberHealth().Failures)
	warm()

	// A known disconnect must bypass even a fresh positive during backoff.
	lost <- struct{}{}
	require.Eventually(t, func() bool {
		return !svc.AuthCacheInvalidationSubscriberHealth().Connected
	}, time.Second, 10*time.Millisecond)
	group = 22
	read("positive")
	svc.authCacheL1.Wait()
	group = 23
	read("positive")
	read(missing)
	svc.authNegativeCacheL1.Wait()
	missing = ""
	ack = nextSession()
	ack()
	read("missing-during-outage")
	require.True(t, svc.AuthCacheInvalidationSubscriberHealth().Connected)
	require.EqualValues(t, 2, svc.AuthCacheInvalidationSubscriberHealth().Failures)
}
