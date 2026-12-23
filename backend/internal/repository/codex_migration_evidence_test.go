//go:build unit

package repository

import (
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

func TestCodexMigrationConcurrentFirstBinding(t *testing.T) {
	server := miniredis.RunT(t)
	gateway := func() *gatewayCache {
		client := redis.NewClient(&redis.Options{Addr: server.Addr(), MaxRetries: -1})
		t.Cleanup(func() { _ = client.Close() })
		return &gatewayCache{rdb: client}
	}
	ctx := t.Context()
	const primary, old = "openai:synthetic-primary", "openai:synthetic-old"
	a, b := gateway(), gateway()
	// Force the problematic interleaving: A observes a miss and its scheduler
	// binds an account, then B reaches admission before A reserves its route.
	id, err := a.ObserveCodexBinding(ctx, 7, primary, old, time.Hour)
	require.NoError(t, err)
	require.Zero(t, id)
	require.Len(t, server.Keys(), 1)
	marker := server.Keys()[0]
	require.Regexp(t, "^codex:migration:fresh:v1:[0-9a-f]{64}$", marker)
	require.Equal(t, time.Hour, server.TTL(marker))
	require.NoError(t, a.SetSessionAccountID(ctx, 7, primary, 941, time.Hour))
	server.FastForward(time.Minute)
	id, err = b.ObserveCodexBinding(ctx, 7, primary, old, time.Hour)
	require.NoError(t, err)
	require.Zero(t, id, "a concurrent sticky write is not a legacy session")
	require.Equal(t, 59*time.Minute, server.TTL(marker))
	require.Equal(t, 59*time.Minute, server.TTL(buildSessionKey(7, primary)))
	id, err = b.GetSessionAccountID(ctx, 7, primary)
	require.NoError(t, err)
	require.EqualValues(t, 941, id, "scheduling affinity must be unchanged")
	require.NoError(t, a.SetSessionAccountID(ctx, 8, primary, 942, time.Hour))
	id, err = b.ObserveCodexBinding(ctx, 8, primary, old, time.Hour)
	require.NoError(t, err)
	require.EqualValues(t, 942, id, "another group's binding must remain independent")
	server.FastForward(time.Hour)
	require.False(t, server.Exists(marker))
}

func TestCodexMigrationExistingBindingsAndFailure(t *testing.T) {
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr(), MaxRetries: -1})
	t.Cleanup(func() { _ = client.Close() })
	cache := &gatewayCache{rdb: client}
	ctx := t.Context()
	const primary, old = "openai:primary", "openai:old"
	require.NoError(t, cache.SetSessionAccountID(ctx, 5, old, 99, 5*time.Minute))
	id, err := cache.ObserveCodexBinding(ctx, 5, primary, old, time.Hour)
	require.NoError(t, err)
	require.EqualValues(t, 99, id)
	require.Len(t, server.Keys(), 1)
	require.Equal(t, 5*time.Minute, server.TTL(buildSessionKey(5, old)))
	require.NoError(t, cache.SetSessionAccountID(ctx, 5, primary, 88, 2*time.Minute))
	id, err = cache.ObserveCodexBinding(ctx, 5, primary, old, time.Hour)
	require.NoError(t, err)
	require.EqualValues(t, 88, id)
	require.Len(t, server.Keys(), 2)
	server.SetError("synthetic failure")
	_, err = cache.ObserveCodexBinding(ctx, 5, primary, old, time.Hour)
	require.Error(t, err)
	server.SetError("")
	require.Len(t, server.Keys(), 2)
}
