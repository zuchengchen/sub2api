package repository

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/codextransport"
	"github.com/redis/go-redis/v9"
)

// Match the scheduler's group-level key, including when two downstream
// keys use the same client identifier. A negative marker can only prevent
// import. It grants no access and never shares the actual per-key pins.
// Both sticky keys are read-only. Record only a confirmed miss, before any
// scheduler write. A later request seeing the new sticky account must not
// import it as a legacy Go session, even if the gateway has restarted.
var observeCodexBinding = redis.NewScript(`
local existing = redis.call('GET', KEYS[2])
-- A live marker proves a miss was seen before any new binding. A subsequent
-- selection can refresh or rebind the primary. Keep only this evidence alive,
-- never recreate it from an existing sticky key or extend the sticky TTL.
if existing and string.match(existing, '^[1-9]%d*$') and redis.call('GET', KEYS[1]) == '1' then
  local remaining = redis.call('PTTL', KEYS[1])
  if remaining > 0 and redis.call('PTTL', KEYS[2]) > 0 then
    if remaining < tonumber(ARGV[1]) then redis.call('PEXPIRE', KEYS[1], ARGV[1]) end
    return 0
  end
end
if not existing and KEYS[3] then existing = redis.call('GET', KEYS[3]) end
if existing then return existing end
redis.call('SET', KEYS[1], '1', 'PX', ARGV[1], 'NX')
return 0
`)

func (c *gatewayCache) ObserveCodexBinding(ctx context.Context, groupID int64, primary, old string, ttl time.Duration) (int64, error) {
	digest := sha256.Sum256([]byte(fmt.Sprintf("%s\x00%d\x00%s", os.Getenv(codextransport.RolloutEnv), groupID, primary)))
	keys := []string{fmt.Sprintf("codex:migration:fresh:v1:%x", digest), buildSessionKey(groupID, primary)}
	if old != "" {
		keys = append(keys, buildSessionKey(groupID, old))
	}
	client := c.codexSessions
	if client == nil {
		client = c.rdb
	}
	return observeCodexBinding.Run(ctx, client, keys, max(time.Hour, ttl).Milliseconds()).Int64()
}
