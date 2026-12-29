//go:build unit

package repository

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/codextransport"
	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

func TestCodexSessionAdmissionWhileGatewayPoolIsBusy(t *testing.T) {
	mr := miniredis.RunT(t)
	port, err := strconv.Atoi(mr.Port())
	require.NoError(t, err)
	cfg := &config.Config{Redis: config.RedisConfig{
		Host: mr.Host(), Port: port, DB: 2, PoolSize: 1,
	}}
	ordinary := InitRedis(cfg)
	t.Cleanup(func() { _ = ordinary.Close() })
	t.Setenv(codextransport.RolloutEnv, "")
	require.Nil(t, ProvideCodexSessionRedis(cfg))
	path := filepath.Join(t.TempDir(), "rollout")
	require.NoError(t, os.WriteFile(path, []byte(`{"mode":"all"}`), 0600))
	t.Setenv(codextransport.RolloutEnv, path)
	sessions := ProvideCodexSessionRedis(cfg)
	require.NotNil(t, sessions)
	t.Cleanup(func() { _ = sessions.Close() })
	cache := ProvideGatewayCache(ordinary, sessions).(*gatewayCache)
	ctx := t.Context()
	require.NoError(t, cache.SetSessionAccountID(ctx, 7, "existing", 42, time.Hour))

	// Pin the only ordinary connection, as a long pipeline would.
	conn := ordinary.Conn()
	defer conn.Close()
	require.NoError(t, conn.Ping(ctx).Err())
	busy, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	require.ErrorIs(t, ordinary.Ping(busy).Err(), context.DeadlineExceeded)
	admission, stop := context.WithTimeout(ctx, codextransport.SessionRouteTimeout)
	defer stop()
	owner, err := cache.ObserveCodexBinding(admission, 7, "existing", "", time.Hour)
	require.NoError(t, err)
	require.EqualValues(t, 42, owner)
	release, err := codextransport.ReserveProfile(owner, "existing", true)
	require.NoError(t, err)
	require.False(t, release)
	release, err = codextransport.ReserveProfile(owner, "new", false)
	require.NoError(t, err)
	require.True(t, release)
	require.Empty(t, mr.DB(0).Keys())
	require.Len(t, mr.DB(2).Keys(), 3)
}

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
	require.Equal(t, time.Hour, server.TTL(marker), "renew only the migration evidence")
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

func TestCodexMigrationFreshMarkerAcrossStickyRenewal(t *testing.T) {
	server := miniredis.RunT(t)
	gateway := func() *gatewayCache {
		client := redis.NewClient(&redis.Options{Addr: server.Addr(), MaxRetries: -1})
		t.Cleanup(func() { _ = client.Close() })
		return &gatewayCache{rdb: client}
	}
	ctx := t.Context()
	const primary, old = "openai:shared", "openai:legacy"
	a, b := gateway(), gateway()
	observe := func(g *gatewayCache) int64 {
		t.Helper()
		id, err := g.ObserveCodexBinding(ctx, 7, primary, old, time.Hour)
		require.NoError(t, err)
		return id
	}
	require.Zero(t, observe(a))
	marker := server.Keys()[0]
	sticky := buildSessionKey(7, primary)
	require.NoError(t, a.SetSessionAccountID(ctx, 7, primary, 941, time.Hour))
	server.FastForward(59 * time.Minute)
	require.Zero(t, observe(a), "the handler captures evidence before scheduler renewal")
	require.Equal(t, time.Minute, server.TTL(sticky))
	require.Equal(t, time.Hour, server.TTL(marker))
	require.NoError(t, a.RefreshSessionTTL(ctx, 7, primary, time.Hour))
	server.FastForward(2 * time.Minute)
	require.Zero(t, observe(b), "a new key in the same group must not import the renewed binding")
	require.Equal(t, 58*time.Minute, server.TTL(sticky))
	id, err := b.GetSessionAccountID(ctx, 7, primary)
	require.NoError(t, err)
	require.EqualValues(t, 941, id)
	// A generic writer outside the observation path is not proof of freshness.
	server.FastForward(57 * time.Minute)
	require.NoError(t, a.SetSessionAccountID(ctx, 7, primary, 942, time.Hour))
	server.FastForward(4 * time.Minute)
	require.False(t, server.Exists(marker))
	require.EqualValues(t, 942, observe(b))
	require.False(t, server.Exists(marker))
	require.Equal(t, 56*time.Minute, server.TTL(sticky))
}

func TestCodexMigrationFreshMarkerNeedsLiveProof(t *testing.T) {
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr(), MaxRetries: -1})
	t.Cleanup(func() { _ = client.Close() })
	g := &gatewayCache{rdb: client}
	ctx := t.Context()
	const primary, old = "openai:primary", "openai:old"
	observe := func() int64 {
		t.Helper()
		id, err := g.ObserveCodexBinding(ctx, 7, primary, old, time.Hour)
		require.NoError(t, err)
		return id
	}
	require.Zero(t, observe())
	marker := server.Keys()[0]
	server.FastForward(time.Minute)
	require.NoError(t, g.SetSessionAccountID(ctx, 7, old, 942, 10*time.Minute))
	require.EqualValues(t, 942, observe(), "an old-only binding must not renew a primary marker")
	require.Equal(t, 59*time.Minute, server.TTL(marker))
	require.Equal(t, 10*time.Minute, server.TTL(buildSessionKey(7, old)))
	require.NoError(t, g.SetSessionAccountID(ctx, 7, primary, 941, time.Hour))
	require.NoError(t, client.Set(ctx, marker, "unexpected", 5*time.Minute).Err())
	require.EqualValues(t, 941, observe())
	require.Equal(t, 5*time.Minute, server.TTL(marker))
	require.NoError(t, client.Set(ctx, marker, "1", 0).Err())
	require.EqualValues(t, 941, observe(), "a marker without expiry is not trusted")
	require.Equal(t, time.Hour, server.TTL(buildSessionKey(7, primary)))
}
