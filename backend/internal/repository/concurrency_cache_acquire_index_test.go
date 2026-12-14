package repository

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

// Count client commands only. Subcommands inside EVAL are part of its one RTT.
type indexedAcquireHook struct {
	mu         sync.Mutex
	commands   []string
	reject     error
	indexError string
}

func (h *indexedAcquireHook) DialHook(next redis.DialHook) redis.DialHook { return next }
func (h *indexedAcquireHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}
func (h *indexedAcquireHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		name := cmd.Name()
		if name != "evalsha" && name != "eval" && name != "zadd" {
			return next(ctx, cmd)
		}
		h.mu.Lock()
		defer h.mu.Unlock()
		if name != "zadd" {
			count := cmd.Args()[2].(int)
			name += "/" + strconv.Itoa(count)
			h.commands = append(h.commands, name)
			if count == 3 && h.reject != nil {
				cmd.SetErr(h.reject)
				return h.reject
			}
		} else {
			h.commands = append(h.commands, name)
		}
		err := next(ctx, cmd)
		if script, ok := cmd.(*redis.Cmd); ok && err == nil {
			if reply, ok := script.Val().([]any); ok && len(reply) > 2 {
				h.indexError, _ = reply[2].(string)
			}
		}
		return err
	}
}

type indexedAcquireServerError string

func (e indexedAcquireServerError) Error() string { return string(e) }
func (indexedAcquireServerError) RedisError()     {}

func indexedAcquireFixture(t *testing.T, reject error) (*miniredis.Miniredis, *redis.Client, *concurrencyCache, *indexedAcquireHook) {
	t.Helper()
	server := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: server.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	require.NoError(t, acquireScript.Load(t.Context(), rdb).Err())
	hook := &indexedAcquireHook{reject: reject}
	rdb.AddHook(hook)
	return server, rdb, NewConcurrencyCache(rdb, 3, 5).(*concurrencyCache), hook
}

func TestConcurrencyCacheIndexedAcquire(t *testing.T) {
	for _, tc := range []struct {
		name    string
		index   string
		key     func(int64) string
		acquire func(*concurrencyCache, context.Context, int64, int, string) (bool, error)
	}{
		{"account", accountActiveIndexKey, accountSlotKey, (*concurrencyCache).AcquireAccountSlot},
		{"user", userActiveIndexKey, userSlotKey, (*concurrencyCache).AcquireUserSlot},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server, rdb, cache, hook := indexedAcquireFixture(t, nil)
			ctx := t.Context()
			const id int64 = 9007199254740993 // member must not pass through a Lua double
			member := strconv.FormatInt(id, 10)
			now := time.Unix(1800000000, 0)
			server.SetTime(now)
			for _, step := range []struct {
				delta      int64
				request    string
				granted    bool
				scoreDelta int64
			}{
				{0, "first", true, 0},
				{1, "other", false, 0},
				{2, "first", true, 2},
				{181, "other", false, 2},
				{182, "other", true, 182},
			} {
				server.SetTime(now.Add(time.Duration(step.delta) * time.Second))
				ok, err := tc.acquire(cache, ctx, id, 1, step.request)
				require.NoError(t, err)
				require.Equal(t, step.granted, ok)
				require.EqualValues(t, 1, rdb.ZCard(ctx, tc.key(id)).Val())
				require.Equal(t, 3*time.Minute, rdb.TTL(ctx, tc.key(id)).Val())
				score, err := rdb.ZScore(ctx, tc.index, member).Result()
				require.NoError(t, err)
				require.Equal(t, float64(now.Unix()+step.scoreDelta+180), score)
			}
			require.Equal(t, []string{"evalsha/3", "evalsha/3", "evalsha/3", "evalsha/3", "evalsha/3"}, hook.commands)
			require.Empty(t, hook.indexError)
		})
		t.Run(tc.name+"_broken_index", func(t *testing.T) {
			_, rdb, cache, hook := indexedAcquireFixture(t, nil)
			ctx := t.Context()
			require.NoError(t, rdb.Set(ctx, tc.index, "wrong-type", 0).Err())
			ok, err := tc.acquire(cache, ctx, 43, 1, "first")
			require.NoError(t, err)
			require.True(t, ok)
			require.Contains(t, strings.ToUpper(hook.indexError), "WRONGTYPE")
			require.Equal(t, "wrong-type", rdb.Get(ctx, tc.index).Val())
			require.EqualValues(t, 1, rdb.ZCard(ctx, tc.key(43)).Val())
			ok, err = tc.acquire(cache, ctx, 43, 1, "other")
			require.NoError(t, err)
			require.False(t, ok)
			require.Equal(t, []string{"evalsha/3", "evalsha/3"}, hook.commands)
		})
	}
}

func TestConcurrencyCacheIndexedAcquireLegacyKeys(t *testing.T) {
	_, rdb, cache, hook := indexedAcquireFixture(t, nil)
	ctx := t.Context()
	ok, err := cache.AcquireAccountSlot(ctx, 0, 1, "account")
	require.NoError(t, err)
	require.True(t, ok)
	ok, err = cache.AcquireUserSlot(ctx, -1, 1, "user")
	require.NoError(t, err)
	require.True(t, ok)
	ok, err = cache.AcquireAPIKeySlot(ctx, 42, 1, "key")
	require.NoError(t, err)
	require.True(t, ok)
	require.EqualValues(t, 0, rdb.Exists(ctx, accountActiveIndexKey, userActiveIndexKey).Val())
	require.Equal(t, []string{"evalsha/2", "evalsha/2", "evalsha/2"}, hook.commands)
}

func TestConcurrencyCacheIndexedAcquireRefusedBeforeExecution(t *testing.T) {
	for _, msg := range []indexedAcquireServerError{"CROSSSLOT keys in request", "NOPERM index key", "TRYAGAIN Multiple keys request during rehashing of slot"} {
		t.Run(strings.Fields(msg.Error())[0], func(t *testing.T) {
			_, rdb, cache, hook := indexedAcquireFixture(t, msg)
			ctx := t.Context()
			ok, err := cache.AcquireUserSlot(ctx, 7, 1, "request")
			require.NoError(t, err)
			require.True(t, ok)
			require.EqualValues(t, 1, rdb.ZCard(ctx, userSlotKey(7)).Val())
			require.EqualValues(t, 1, rdb.ZCard(ctx, userActiveIndexKey).Val())
			require.Equal(t, []string{"evalsha/3", "evalsha/2", "zadd"}, hook.commands)
		})
	}
	for _, failure := range []error{errors.New("CROSSSLOT synthetic transport error"), context.DeadlineExceeded, indexedAcquireServerError("WRONGTYPE slot key")} {
		_, _, cache, hook := indexedAcquireFixture(t, failure)
		ok, err := cache.AcquireAccountSlot(t.Context(), 7, 1, "request")
		require.ErrorIs(t, err, failure)
		require.False(t, ok)
		require.Equal(t, []string{"evalsha/3"}, hook.commands)
	}
}
