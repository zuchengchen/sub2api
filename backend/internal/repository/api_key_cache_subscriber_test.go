package repository

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

func TestAPIKeyCacheSubscriber_BlocksUntilContextCancellation(t *testing.T) {
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	defer func() { _ = client.Close() }()
	cache := NewAPIKeyCache(client)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	received := make(chan string, 1)
	returned := make(chan error, 1)
	go func() {
		returned <- cache.SubscribeAuthCacheInvalidation(ctx, func(value string) { received <- value })
	}()

	// Wait for the subscription before publishing. Repeated messages can
	// leave the synchronous callback blocked on the one-message channel
	// before the subscriber can observe cancellation.
	delivery, stop := context.WithTimeout(ctx, time.Second)
	defer stop()
	for server.PubSubNumSub(authCacheInvalidateChannel)[authCacheInvalidateChannel] != 1 {
		select {
		case err := <-returned:
			t.Fatalf("subscriber returned before subscription: %v", err)
		case <-delivery.Done():
			t.Fatal("subscriber did not register")
		case <-time.After(10 * time.Millisecond):
		}
	}
	n, err := client.Publish(delivery, authCacheInvalidateChannel, "hash").Result()
	require.NoError(t, err)
	require.Equal(t, int64(1), n)
	var value string
	select {
	case value = <-received:
	case err := <-returned:
		t.Fatalf("subscriber returned before delivery: %v", err)
	case <-delivery.Done():
		t.Fatal("subscriber did not deliver the invalidation")
	}
	require.Equal(t, "hash", value)
	select {
	case err := <-returned:
		t.Fatalf("subscriber returned while connection was active: %v", err)
	default:
	}
	cancel()
	select {
	case err := <-returned:
		require.True(t, errors.Is(err, context.Canceled))
	case <-time.After(time.Second):
		t.Fatal("subscriber did not stop after context cancellation")
	}
}

func TestAPIKeyCacheSubscriber_ReportsAutomaticResubscription(t *testing.T) {
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	defer func() { _ = client.Close() }()
	cache := &apiKeyCache{rdb: client}
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	ready := make(chan struct{})
	received := make(chan string, 1)
	returned := make(chan error, 1)
	go func() {
		returned <- cache.subscribeAuthCacheInvalidation(ctx, func(value string) {
			select {
			case received <- value:
			case <-ctx.Done():
			}
		}, func(context.Context) {
			select {
			case ready <- struct{}{}:
			case <-ctx.Done():
			}
		})
	}()
	awaitSubscription := func() {
		t.Helper()
		select {
		case <-ready:
		case err := <-returned:
			t.Fatalf("subscription exited during reconnect: %v", err)
		case <-ctx.Done():
			t.Fatal("missing subscription acknowledgement")
		}
	}
	awaitSubscription()
	// Interrupt the real go-redis Pub/Sub connection without returning to
	// the service retry loop. The next acknowledgement must still be visible.
	server.Close()
	require.NoError(t, server.Restart())
	awaitSubscription()
	require.Equal(t, 1, server.Publish(authCacheInvalidateChannel, "new-hash"))
	select {
	case got := <-received:
		require.Equal(t, "new-hash", got)
	case <-ctx.Done():
		t.Fatal("no invalidation after reconnect")
	}
	cancel()
	select {
	case err := <-returned:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(time.Second):
		t.Fatal("subscriber did not stop after reconnect")
	}
}
