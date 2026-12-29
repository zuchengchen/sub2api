package codextransport

import (
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/alicebob/miniredis/v2/server"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

func redisPins(t *testing.T) (*miniredis.Miniredis, func(), func(string)) {
	t.Helper()
	previous := sharedStore.Load()
	t.Cleanup(func() { sharedStore.Store(previous) })
	publish := rolloutFile(t, `{"mode":"off"}`)
	server := miniredis.RunT(t)
	restart := func() {
		client := redis.NewClient(&redis.Options{Addr: server.Addr(), MaxRetries: -1})
		t.Cleanup(func() { client.Close() })
		UseSessionStore(client)
	}
	restart()
	return server, restart, publish
}

func TestRustTransportRedisRestart(t *testing.T) {
	server, restart, publish := redisPins(t)
	ctx := t.Context()
	h := http.Header{"Session-Id": {"opaque-session-do-not-persist"}}
	require.False(t, Plan(11, h, false).Rust)
	publish(`{"mode":"all"}`)
	restart()
	require.False(t, ReleaseProfile(11, h.Get("Session-Id")))
	require.False(t, Plan(11, h, false).Rust)
	require.True(t, ReleaseProfile(12, h.Get("Session-Id")))
	d := Plan(12, h, false)
	require.NoError(t, d.Check())
	require.True(t, d.Rust)
	require.True(t, d.Fallback(ctx, errUnavailable, true))
	require.False(t, d.Fallback(ctx, errUnavailable, true))
	restart()
	require.True(t, ReleaseProfile(12, h.Get("Session-Id")))
	require.False(t, Plan(12, h, false).Rust)
	require.True(t, Plan(13, h, false).Rust)
	release, err := ReserveProfile(13, h.Get("Session-Id"), true)
	require.NoError(t, err)
	require.True(t, release)
	release, err = ReserveProfile(14, h.Get("Session-Id"), true)
	require.NoError(t, err)
	require.False(t, release)
	require.False(t, Target(14, h))
	publish(`{"mode":"off"}`)
	restart()
	later := Plan(13, h, false)
	require.True(t, later.Rust)
	require.False(t, later.Fallback(ctx, errUnavailable, true))
	require.Len(t, server.Keys(), 4)
	for _, k := range server.Keys() {
		val, err := server.Get(k)
		require.NoError(t, err)
		require.NotContains(t, k+val, h.Get("Session-Id"))
		require.True(t, strings.HasPrefix(k, "codex:route:v1:"))
		require.Equal(t, 24*time.Hour, server.TTL(k))
	}
	server.FastForward(25 * time.Hour)
	require.False(t, Target(13, h))
}

func TestRustTransportRedisClaimRaceAndFailure(t *testing.T) {
	server, restart, publish := redisPins(t)
	publish(`{"mode":"all"}`)
	h := http.Header{"Thread-Id": {"other-session"}}
	first := Plan(17, h, false)
	require.True(t, first.first)
	restart()
	var n atomic.Int64
	var group sync.WaitGroup
	for range 12 {
		group.Go(func() {
			d := Plan(17, h, false)
			if d.Check() == nil && d.Rust && !d.first && !d.Fallback(t.Context(), errUnavailable, true) {
				n.Add(1)
			}
		})
	}
	group.Wait()
	require.EqualValues(t, 12, n.Load())
	require.False(t, first.Fallback(t.Context(), errUnavailable, true))
	k := server.Keys()[0]
	require.NoError(t, server.Set(k, "unexpected"))
	_, err := ReserveProfile(17, h.Get("Thread-Id"), false)
	require.EqualError(t, err, "Codex transport: invalid stored session route")
	d := Plan(17, h, false)
	require.True(t, IsTransportError(d.Check()))
	require.False(t, d.Fallback(t.Context(), errUnavailable, true))
	server.SetError("ERR session data must not be logged")
	d = Plan(17, h, false)
	require.EqualError(t, d.Check(), "Codex transport: session route store unavailable")
	require.False(t, d.Fallback(t.Context(), errUnavailable, true))
	server.Close()
	d = Plan(17, h, false)
	require.Error(t, d.Check())
	require.False(t, d.Fallback(t.Context(), errUnavailable, true))
}

func TestRustTransportRedisDelayedAdmission(t *testing.T) {
	mr, _, publish := redisPins(t)
	publish(`{"mode":"all"}`)
	h := http.Header{"Session-Id": {"delayed"}}
	// Warm the script so a delayed reply exercises the reservation itself.
	_, err := LookupTarget(17, h)
	require.NoError(t, err)
	var delayed atomic.Bool
	mr.Server().SetPreHook(func(_ *server.Peer, cmd string, _ ...string) bool {
		if cmd == "EVALSHA" && !delayed.Swap(true) {
			time.Sleep(350 * time.Millisecond)
		}
		return false
	})
	release, err := ReserveProfile(17, h.Get("Session-Id"), false)
	require.NoError(t, err)
	require.True(t, delayed.Load())
	require.True(t, release)
	first := Plan(17, h, false)
	require.NoError(t, first.Check())
	require.True(t, first.first)
	require.False(t, Plan(17, h, false).first)
	require.False(t, first.Fallback(t.Context(), errUnavailable, true))
}

func TestRustTransportRedisLostClaimReply(t *testing.T) {
	mr, _, publish := redisPins(t)
	publish(`{"mode":"all"}`)
	h := http.Header{"Session-Id": {"unconfirmed"}}
	_, err := ReserveProfile(17, h.Get("Session-Id"), false)
	require.NoError(t, err)
	resume := make(chan struct{})
	defer close(resume)
	mr.Server().SetPreHook(func(_ *server.Peer, cmd string, _ ...string) bool {
		if cmd == "EVALSHA" {
			<-resume
		}
		return false
	})
	d := Plan(17, h, false)
	require.EqualError(t, d.Check(), "Codex transport: session route store timeout")
	require.True(t, IsTransportError(d.Check()))
	require.True(t, d.Rust)
	require.False(t, d.Fallback(t.Context(), errUnavailable, true))
}

func TestRustTransportReadOnlyLegacyCheck(t *testing.T) {
	s, _, publish := redisPins(t)
	publish(`{"mode":"all"}`)
	require.True(t, SessionStoreEnabled())
	bound, err := HasStoredSession(1, "opaque")
	require.NoError(t, err)
	require.False(t, bound)
	require.Empty(t, s.Keys())
	_, err = ReserveProfile(1, "opaque", true)
	require.NoError(t, err)
	s.FastForward(time.Hour)
	bound, err = HasStoredSession(1, "opaque")
	require.NoError(t, err)
	require.True(t, bound)
	require.Equal(t, 23*time.Hour, s.TTL(s.Keys()[0]))
	bound, err = HasStoredSession(2, "opaque")
	require.NoError(t, err)
	require.False(t, bound)
	s.Close()
	_, err = HasStoredSession(2, "opaque")
	require.Error(t, err)
}

func TestRustTransportRedisReuseClaim(t *testing.T) {
	s, restart, publish := redisPins(t)
	publish(`{"mode":"all"}`)
	h := http.Header{"Session-Id": {"pool-route"}}
	rust, err := LookupTarget(1, h)
	require.NoError(t, err)
	require.True(t, rust)
	require.Empty(t, s.Keys(), "pool selection cannot consume the first attempt")

	// The dialer wins before the queued socket becomes free.
	first := Plan(1, h, false)
	require.True(t, first.Fallback(t.Context(), errUnavailable, true))
	restart()
	require.True(t, IsTransportError(ConfirmRustReuse(1, h)))
	rust, err = LookupTarget(1, h)
	require.NoError(t, err)
	require.False(t, rust)
	require.True(t, ReleaseProfile(1, "pool-route"), "Go fallback preserves the wire profile")

	// Reuse wins before the dialer can move a different session.
	first = Plan(2, h, false)
	restart()
	require.NoError(t, ConfirmRustReuse(2, h))
	require.False(t, first.Fallback(t.Context(), errUnavailable, true))
	require.True(t, Target(2, h))
	s.Close()
	_, err = LookupTarget(2, h)
	require.True(t, IsTransportError(err))
	require.True(t, IsTransportError(ConfirmRustReuse(2, h)))
}

func TestRustTransportRedisInitialUpgradeReservation(t *testing.T) {
	server, restart, publish := redisPins(t)
	publish(`{"mode":"selected","accounts":[14]}`)
	for _, account := range []int64{13, 14} {
		var wins, rust atomic.Int32
		var callers sync.WaitGroup
		for range 8 {
			callers.Go(func() {
				release, err := ReserveNewSession(t.Context(), account, "same-session")
				if err == nil {
					wins.Add(1)
					if release {
						rust.Add(1)
					}
				}
			})
		}
		callers.Wait()
		require.EqualValues(t, 1, wins.Load())
		require.Equal(t, account == 14, rust.Load() == 1)
	}
	require.Len(t, server.Keys(), 2)
	server.FastForward(time.Hour)
	restart()
	publish(`{"mode":"off"}`)
	for _, account := range []int64{13, 14} {
		_, err := ReserveNewSession(t.Context(), account, "same-session")
		require.Error(t, err)
	}
	for _, key := range server.Keys() {
		require.Equal(t, pinIdle-time.Hour, server.TTL(key))
	}
	h := http.Header{"Session-Id": {"same-session"}}
	require.False(t, Plan(13, h, false).Rust)
	d := Plan(14, h, false)
	require.True(t, d.Rust)
	require.True(t, d.Fallback(t.Context(), errUnavailable, true))
	_, err := ReserveNewSession(t.Context(), 14, "same-session")
	require.Error(t, err)
	require.False(t, Plan(14, h, false).Rust)
}

func TestRustTransportRedisInitialUpgradeKeepsExistingPins(t *testing.T) {
	server, _, publish := redisPins(t)
	publish(`{"mode":"all"}`)
	path := sharedStore.Load().path
	for i, route := range []string{"g", "f", "r", "s:" + strings.Repeat("a", 32), "c", "invalid"} {
		account := int64(i + 1)
		key := redisRouteKey(sessionKey(path, account, "already-admitted"))
		require.NoError(t, server.Set(key, route))
		server.SetTTL(key, 10*time.Minute)
		_, err := ReserveNewSession(t.Context(), account, "already-admitted")
		require.Error(t, err)
		val, err := server.Get(key)
		require.NoError(t, err)
		require.Equal(t, route, val)
		require.Equal(t, 10*time.Minute, server.TTL(key))
	}
}
