//go:build integration

package repository

import (
	"crypto/sha256"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

func TestAPIKeyAuthCacheFillRevisionRedis(t *testing.T) {
	ctx := t.Context()
	rdb := testRedis(t)
	reader, writer := &apiKeyCache{rdb: rdb}, &apiKeyCache{rdb: rdb}
	const credential = "synthetic-group-change"
	key := fmt.Sprintf("%x", sha256.Sum256([]byte(credential)))
	name, bucket := apiKeyAuthCacheNames(key)
	require.Equal(t, "apikey:auth:"+key, name)
	require.Equal(t, apiKeyAuthRevisionPrefix+key[:3], bucket)
	rawName, rawBucket := apiKeyAuthCacheNames(credential)
	require.Equal(t, name, rawName)
	require.Equal(t, bucket, rawBucket)

	// No revision keys are allocated by misses, including arbitrary bad credentials.
	miss, zero, err := reader.GetAuthCacheForFill(ctx, key)
	require.NoError(t, err)
	require.Nil(t, miss)
	require.Equal(t, "0", zero)
	require.Zero(t, rdb.Exists(ctx, bucket).Val())

	// A pre-upgrade JSON snapshot has no associated revision.
	require.NoError(t, rdb.Set(ctx, name, `{"snapshot":{"version":29,"api_key_id":8,"group_id":37}}`, time.Minute).Err())
	old, revision, err := reader.GetAuthCacheForFill(ctx, key)
	require.NoError(t, err)
	require.Equal(t, zero, revision)
	require.Equal(t, 29, old.Snapshot.Version)
	require.EqualValues(t, 37, *old.Snapshot.GroupID)

	// Pause the old reader between MGET and the fill. A delete/rebind commits.
	require.NoError(t, writer.DeleteAuthCache(ctx, key))
	_, err = reader.GetAuthCache(ctx, key)
	require.ErrorIs(t, err, redis.Nil)
	miss, current, err := reader.GetAuthCacheForFill(ctx, key)
	require.NoError(t, err)
	require.Nil(t, miss)
	require.Equal(t, "1", current)
	ok, err := reader.SetAuthCacheIfCurrent(ctx, key, old, time.Minute, revision)
	require.NoError(t, err)
	require.False(t, ok)
	_, err = reader.GetAuthCache(ctx, key)
	require.ErrorIs(t, err, redis.Nil)

	group := int64(48)
	fresh := &service.APIKeyAuthCacheEntry{Snapshot: &service.APIKeyAuthSnapshot{Version: 30, APIKeyID: 8, GroupID: &group}}
	const lifetime = time.Minute + 345*time.Millisecond
	ok, err = writer.SetAuthCacheIfCurrent(ctx, key, fresh, lifetime, current)
	require.NoError(t, err)
	require.True(t, ok)
	ok, err = reader.SetAuthCacheIfCurrent(ctx, key, old, time.Hour, revision)
	require.NoError(t, err)
	require.False(t, ok)
	got, err := reader.GetAuthCache(ctx, key)
	require.NoError(t, err)
	require.Equal(t, fresh, got)
	got, rev, err := reader.GetAuthCacheForFill(ctx, key)
	require.NoError(t, err)
	require.Equal(t, fresh, got)
	require.Equal(t, current, rev)
	ttl, err := rdb.PTTL(ctx, name).Result()
	require.NoError(t, err)
	assertTTLWithin(t, ttl, time.Second, lifetime)

	// A second invalidation must fence outstanding fills even if DEL finds no value.
	require.NoError(t, writer.DeleteAuthCache(ctx, key))
	_, rev, err = reader.GetAuthCacheForFill(ctx, key)
	require.NoError(t, err)
	require.Equal(t, "2", rev)
	require.NoError(t, writer.DeleteAuthCache(ctx, key))
	ok, err = reader.SetAuthCacheIfCurrent(ctx, key, fresh, time.Minute, rev)
	require.NoError(t, err)
	require.False(t, ok)
}

func TestAPIKeyAuthCacheFillBucketIsolationRedis(t *testing.T) {
	ctx := t.Context()
	rdb := testRedis(t)
	cache := &apiKeyCache{rdb: rdb}
	key := strings.Repeat("a", 64)
	peer := "aaa" + strings.Repeat("b", 61)
	other := strings.Repeat("b", 64)
	_, bucket := apiKeyAuthCacheNames(key)
	// Adjacent revisions beyond 2^53 must remain distinct in Lua.
	require.NoError(t, rdb.Set(ctx, bucket, "9007199254740992", 0).Err())
	legacy := &service.APIKeyAuthCacheEntry{NotFound: true}
	require.NoError(t, cache.SetAuthCache(ctx, peer, legacy, time.Minute))
	got, peerRev, err := cache.GetAuthCacheForFill(ctx, peer)
	require.NoError(t, err)
	require.Equal(t, legacy, got)
	require.Equal(t, "9007199254740992", peerRev)
	_, otherRev, err := cache.GetAuthCacheForFill(ctx, other)
	require.NoError(t, err)
	require.Equal(t, "0", otherRev)

	require.NoError(t, cache.DeleteAuthCache(ctx, key))
	ok, err := cache.SetAuthCacheIfCurrent(ctx, peer, &service.APIKeyAuthCacheEntry{}, time.Minute, peerRev)
	require.NoError(t, err)
	require.False(t, ok)
	got, peerRev, err = cache.GetAuthCacheForFill(ctx, peer)
	require.NoError(t, err)
	require.Equal(t, legacy, got)
	require.Equal(t, "9007199254740993", peerRev)
	ok, err = cache.SetAuthCacheIfCurrent(ctx, other, legacy, time.Minute, otherRev)
	require.NoError(t, err)
	require.True(t, ok)
}

func TestAPIKeyAuthCacheFillReadErrorRedis(t *testing.T) {
	ctx := t.Context()
	rdb := testRedis(t)
	cache := &apiKeyCache{rdb: rdb}
	key := strings.Repeat("a", 64)
	name, bucket := apiKeyAuthCacheNames(key)
	entry := &service.APIKeyAuthCacheEntry{NotFound: true}
	for _, invalid := range []string{name, bucket} {
		require.NoError(t, rdb.Set(ctx, invalid, "malformed", time.Minute).Err())
		got, revision, err := cache.GetAuthCacheForFill(ctx, key)
		require.Error(t, err)
		require.Nil(t, got)
		require.Empty(t, revision)
		ok, err := cache.SetAuthCacheIfCurrent(ctx, key, entry, time.Minute, revision)
		require.NoError(t, err)
		require.False(t, ok)
		require.Equal(t, "malformed", rdb.Get(ctx, invalid).Val())
		require.NoError(t, rdb.Del(ctx, invalid).Err())
	}
	// Redis MGET represents a non-string value as a miss. Never clobber it.
	require.NoError(t, rdb.HSet(ctx, name, "sentinel", "present").Err())
	_, revision, err := cache.GetAuthCacheForFill(ctx, key)
	require.NoError(t, err)
	ok, err := cache.SetAuthCacheIfCurrent(ctx, key, entry, time.Minute, revision)
	require.Error(t, err)
	require.False(t, ok)
	require.Equal(t, "present", rdb.HGet(ctx, name, "sentinel").Val())
}
