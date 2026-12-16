package repository

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strconv"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/redis/go-redis/v9"
)

const (
	apiKeyRateLimitKeyPrefix   = "apikey:ratelimit:"
	apiKeyRateLimitDuration    = 24 * time.Hour
	apiKeyCreateCountKeyPrefix = "apikey:create_count:"
	apiKeyAuthCachePrefix      = "apikey:auth:"
	apiKeyAuthRevisionPrefix   = "apikey:auth-rev:"
	authCacheInvalidateChannel = "auth:cache:invalidate"
)

// apiKeyRateLimitKey generates the Redis key for API key creation rate limiting.
func apiKeyRateLimitKey(userID int64) string {
	return fmt.Sprintf("%s%d", apiKeyRateLimitKeyPrefix, userID)
}

// apiKeyCreateCountKey generates the Redis key for per-user API key creation counting.
func apiKeyCreateCountKey(userID int64) string {
	return fmt.Sprintf("%s%d", apiKeyCreateCountKeyPrefix, userID)
}

func apiKeyAuthCacheKey(key string) string {
	name, _ := apiKeyAuthCacheNames(key)
	return name
}

// The service and the outbox already use lowercase SHA-256 digests. Keep
// those value keys unchanged. Never embed a non-digest credential in Redis.
// Only invalidations create revision counters, at most 4096, with no expiry
// that could let a late reader reuse revision zero.
func apiKeyAuthCacheNames(key string) (string, string) {
	if len(key) != 2*sha256.Size || strings.Trim(key, "0123456789abcdef") != "" {
		key = fmt.Sprintf("%x", sha256.Sum256([]byte(key)))
	}
	return apiKeyAuthCachePrefix + key, apiKeyAuthRevisionPrefix + key[:3]
}

type apiKeyCache struct {
	rdb *redis.Client
}

func NewAPIKeyCache(rdb *redis.Client) service.APIKeyCache {
	return &apiKeyCache{rdb: rdb}
}

func (c *apiKeyCache) GetCreateAttemptCount(ctx context.Context, userID int64) (int, error) {
	key := apiKeyRateLimitKey(userID)
	count, err := c.rdb.Get(ctx, key).Int()
	if errors.Is(err, redis.Nil) {
		return 0, nil
	}
	return count, err
}

func (c *apiKeyCache) IncrementCreateAttemptCount(ctx context.Context, userID int64) error {
	key := apiKeyRateLimitKey(userID)
	pipe := c.rdb.Pipeline()
	pipe.Incr(ctx, key)
	pipe.Expire(ctx, key, apiKeyRateLimitDuration)
	_, err := pipe.Exec(ctx)
	return err
}

// IncrementCreateCount 在固定窗口内累加创建次数并返回累加后的值。
// ExpireNX 只在首次创建计数键时设置过期，后续创建不会延长窗口；
// MULTI 保证 INCR 与 EXPIRE 同时生效，避免计数键丢失 TTL 后永久封禁。
func (c *apiKeyCache) IncrementCreateCount(ctx context.Context, userID int64, window time.Duration) (int64, error) {
	key := apiKeyCreateCountKey(userID)
	pipe := c.rdb.TxPipeline()
	incr := pipe.Incr(ctx, key)
	pipe.ExpireNX(ctx, key, window)
	if _, err := pipe.Exec(ctx); err != nil {
		return 0, err
	}
	return incr.Val(), nil
}

func (c *apiKeyCache) IncrementDailyUsage(ctx context.Context, apiKey string) error {
	return c.rdb.Incr(ctx, apiKey).Err()
}

func (c *apiKeyCache) SetDailyUsageExpiry(ctx context.Context, apiKey string, ttl time.Duration) error {
	return c.rdb.Expire(ctx, apiKey, ttl).Err()
}

func (c *apiKeyCache) GetAuthCache(ctx context.Context, key string) (*service.APIKeyAuthCacheEntry, error) {
	val, err := c.rdb.Get(ctx, apiKeyAuthCacheKey(key)).Bytes()
	if err != nil {
		return nil, err
	}
	var entry service.APIKeyAuthCacheEntry
	if err := json.Unmarshal(val, &entry); err != nil {
		return nil, err
	}
	return &entry, nil
}

func (c *apiKeyCache) SetAuthCache(ctx context.Context, key string, entry *service.APIKeyAuthCacheEntry, ttl time.Duration) error {
	if entry == nil {
		return nil
	}
	payload, err := json.Marshal(entry)
	if err != nil {
		return err
	}
	return c.rdb.Set(ctx, apiKeyAuthCacheKey(key), payload, ttl).Err()
}

// GetAuthCacheForFill captures the value and its revision in one Redis
// command. A miss carries a valid revision. A read failure never does.
func (c *apiKeyCache) GetAuthCacheForFill(ctx context.Context, key string) (*service.APIKeyAuthCacheEntry, string, error) {
	name, bucket := apiKeyAuthCacheNames(key)
	values, err := c.rdb.MGet(ctx, name, bucket).Result()
	if err != nil {
		return nil, "", err
	}
	if len(values) != 2 {
		return nil, "", errors.New("unexpected auth cache MGET response")
	}
	revision := "0"
	if values[1] != nil {
		raw, ok := values[1].(string)
		n, err := strconv.ParseUint(raw, 10, 63)
		if !ok || err != nil || strconv.FormatUint(n, 10) != raw {
			return nil, "", errors.New("invalid auth cache revision")
		}
		revision = raw
	}
	if values[0] == nil {
		return nil, revision, nil
	}
	raw, ok := values[0].(string)
	if !ok {
		return nil, "", errors.New("invalid auth cache value")
	}
	var entry service.APIKeyAuthCacheEntry
	if err := json.Unmarshal([]byte(raw), &entry); err != nil {
		return nil, "", err
	}
	return &entry, revision, nil
}

// Compare decimal strings without losing precision in Lua. MGET reports
// non-string values as misses, so also reject those before overwriting.
var setAuthCacheIfCurrentScript = redis.NewScript(`
local revision = redis.call("GET", KEYS[2]) or "0"
if revision ~= ARGV[1] then return 0 end
local kind = redis.call("TYPE", KEYS[1])
if type(kind) == "table" then kind = kind.ok end
if kind ~= "none" and kind ~= "string" then
	return redis.error_reply("unexpected auth cache type")
end
redis.call("SET", KEYS[1], ARGV[2], "PX", ARGV[3])
return 1
`)

func (c *apiKeyCache) SetAuthCacheIfCurrent(ctx context.Context, key string, entry *service.APIKeyAuthCacheEntry, ttl time.Duration, revision string) (bool, error) {
	if entry == nil || revision == "" || ttl <= 0 {
		return false, nil
	}
	payload, err := json.Marshal(entry)
	if err != nil {
		return false, err
	}
	name, bucket := apiKeyAuthCacheNames(key)
	written, err := setAuthCacheIfCurrentScript.Run(ctx, c.rdb, []string{name, bucket}, revision, payload, max(ttl.Milliseconds(), 1)).Int64()
	return written == 1, err
}

func (c *apiKeyCache) DeleteAuthCache(ctx context.Context, key string) error {
	name, bucket := apiKeyAuthCacheNames(key)
	pipe := c.rdb.TxPipeline()
	pipe.Incr(ctx, bucket)
	pipe.Del(ctx, name)
	_, err := pipe.Exec(ctx)
	return err
}

// PublishAuthCacheInvalidation publishes a cache invalidation message to all instances
func (c *apiKeyCache) PublishAuthCacheInvalidation(ctx context.Context, cacheKey string) error {
	return c.rdb.Publish(ctx, authCacheInvalidateChannel, cacheKey).Err()
}

// SubscribeAuthCacheInvalidation subscribes to cache invalidation messages
func (c *apiKeyCache) SubscribeAuthCacheInvalidation(ctx context.Context, handler func(cacheKey string)) error {
	return c.subscribeAuthCacheInvalidation(ctx, handler, service.NotifyAuthCacheSubscriptionReady)
}

func (c *apiKeyCache) subscribeAuthCacheInvalidation(ctx context.Context, handler func(string), ready func(context.Context)) error {
	pubsub := c.rdb.Subscribe(ctx, authCacheInvalidateChannel)
	defer func() {
		if err := pubsub.Close(); err != nil {
			log.Printf("Warning: failed to close auth cache invalidation pubsub: %v", err)
		}
	}()
	// Preserve initial errors for the service's retry loop. go-redis also
	// reconnects internally, without closing the channel on a lost connection.
	first, err := pubsub.Receive(ctx)
	if err != nil {
		return fmt.Errorf("subscribe to auth cache invalidation: %w", err)
	}
	ack, ok := first.(*redis.Subscription)
	if !ok || ack.Kind != "subscribe" || ack.Channel != authCacheInvalidateChannel {
		return errors.New("auth cache subscription not acknowledged")
	}
	ready(ctx)

	ch := pubsub.ChannelWithSubscriptions()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case event, ok := <-ch:
			if !ok {
				return errors.New("auth cache invalidation pubsub channel closed")
			}
			switch msg := event.(type) {
			case *redis.Subscription:
				if msg.Kind != "subscribe" || msg.Channel != authCacheInvalidateChannel {
					return errors.New("auth cache invalidation subscription lost")
				}
				ready(ctx)
			case *redis.Message:
				if msg.Channel == authCacheInvalidateChannel {
					handler(msg.Payload)
				}
			}
		}
	}
}
