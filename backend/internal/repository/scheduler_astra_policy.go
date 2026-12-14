package repository

import (
	"context"
	"errors"
	"strconv"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
)

func schedulerAstraVersion(at time.Time) string {
	if at.IsZero() {
		return ""
	}
	return at.UTC().Format("20060102150405.000000000")
}

const schedulerOAuthAccountRead = `
local previous = redis.call('GET', KEYS[2])
local current = redis.call('GET', KEYS[1])
`

const schedulerAstraVersionGuard = `local function isNewer(raw)
  if not raw then return false end
  local ok, decoded = pcall(cjson.decode, raw)
  if ok and type(decoded) == 'table' and decoded.Platform == 'openai' and decoded.Type == 'oauth' then
    local version = decoded.astra_policy_version
    if type(version) == 'string' and version > ARGV[3] then
      return true
    end
  end
  return false
end
`

// Both account projections change atomically. A delayed rebuild may still
// publish its IDs/revision, but must not restore an older OAuth model policy.
const schedulerWriteAstraAccountScript = schedulerOAuthAccountRead + schedulerAstraVersionGuard + `if isNewer(current) or isNewer(previous) then return previous end
redis.call('SET', KEYS[1], ARGV[1])
redis.call('SET', KEYS[2], ARGV[2])
return previous
`

// Use Redis's digest as an opaque equality check. PostgreSQL NOW() reflects
// transaction start, so comparing updated_at cannot order concurrent commits.
const schedulerQuotaFingerprint = schedulerOAuthAccountRead + `
local fingerprint = redis.sha1hex(current or '') .. redis.sha1hex(previous or '')
`

const schedulerWriteQuotaAccountScript = schedulerQuotaFingerprint + schedulerAstraVersionGuard + `
if ARGV[4] ~= fingerprint then return 0 end
if current == ARGV[1] and previous == ARGV[2] then return 1 end
if isNewer(current) or isNewer(previous) then return 1 end
local revision = KEYS[3]
if previous then
  local ok, meta = pcall(cjson.decode, previous)
  if not ok or type(meta) ~= 'table' or meta.Platform ~= 'openai' then revision = KEYS[4] end
end
redis.call('SET', KEYS[1], ARGV[1])
redis.call('SET', KEYS[2], ARGV[2])
redis.call('SET', revision, ARGV[5])
return 1
`

// The digest read replaces the normal pre-write MGET. No database row or
// Redis connection is held across the other store's I/O. A conflict requires
// a fresh database read, even when both writers have the same Astra version.
func (c *schedulerCache) refreshOpenAIQuotaSnapshot(ctx context.Context, id int64, load func(context.Context, int64) (*service.Account, error)) error {
	key := strconv.FormatInt(id, 10)
	keys := []string{schedulerAccountKey(key), schedulerAccountMetaKey(key),
		schedulerAccountMetaRevisionKeyForPlatform(service.PlatformOpenAI), schedulerAccountMetaRevisionKey}
	for attempt := 0; attempt < 3; attempt++ {
		digest, readErr := c.rdb.Eval(ctx, schedulerQuotaFingerprint+"return fingerprint", keys[:2]).Text()
		account, err := load(ctx, id)
		if err != nil {
			return err
		}
		if readErr != nil || account == nil || !account.IsOpenAIOAuth() {
			// Preserve the existing best-effort read-failure path.
			return c.SetAccount(ctx, account)
		}
		full, meta, err := marshalSchedulerCacheAccount(*account)
		if err != nil {
			return c.DeleteAccount(ctx, id)
		}
		_, at := service.LatestOpenAIAstraSample(account.Extra[service.OpenAIAstraPolicyExtraKey])
		published, err := c.rdb.Eval(ctx, schedulerWriteQuotaAccountScript, keys, full, meta,
			schedulerAstraVersion(at), digest, newSchedulerAccountMetaRevision()).Int64()
		if err != nil {
			c.scheduleGlobalAccountMetaRevision(ctx)
			return err
		}
		if published == 1 {
			return nil
		}
	}
	return errors.New("scheduler quota snapshot changed during every refresh attempt")
}
