package repository

import (
	"context"
	"errors"
	"strconv"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/redis/go-redis/v9"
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

const schedulerAstraVersionGuard = `local function oauthAccount(raw)
  if not raw then return nil end
  local ok, decoded = pcall(cjson.decode, raw)
  if ok and type(decoded) == 'table' and decoded.Platform == 'openai' and decoded.Type == 'oauth' then
    return decoded
  end
end
local full = oauthAccount(current)
local meta = oauthAccount(previous)
local function isNewer(account)
  local version = account and account.astra_policy_version
  return type(version) == 'string' and version > ARGV[3]
end
`

// DeleteAccount advances the global revision even if both keys have
// already been evicted. Detect that empty-to-empty transition as well.
const schedulerModelRejectionFingerprint = `
local function rejectionFingerprint(revision)
  if not current and not previous then
    return 'cold:' .. redis.sha1hex(redis.call('GET', revision) or '')
  end
  return redis.sha1hex(current or '') .. redis.sha1hex(previous or '')
end
`

// A change in either direction is ambiguous. It may be a new denial, an
// administrator clearing one, reauthorization, or a stale bucket rebuild.
// Compare literal model keys in Redis at write time, without re-encoding
// JSON or comparing transaction timestamps.
const schedulerModelRejectionGuard = schedulerModelRejectionFingerprint + `
local reason = '` + string(service.OpenAIModelUnavailableReason) + `'
local function limits(account)
  local extra = account and account.Extra
  local entries = type(extra) == 'table' and extra.model_rate_limits
  return type(entries) == 'table' and entries or {}
end
local function containsAll(a, b)
  for model, entry in pairs(a) do
    if type(entry) == 'table' and entry.reason == reason then
      local other = b[model]
      if type(other) ~= 'table' or other.reason ~= reason or
         entry.rate_limited_at ~= other.rate_limited_at or
         entry.rate_limit_reset_at ~= other.rate_limit_reset_at then return false end
    end
  end
  return true
end
if current or previous or ARGV[4] == '1' then
  local incoming = limits(string.find(ARGV[2], reason, 1, true) and oauthAccount(ARGV[2]))
  local function matches(account)
    local existing = limits(account)
    return containsAll(existing, incoming) and containsAll(incoming, existing)
  end
  if (ARGV[4] == '1' and (not full or not meta)) or not matches(full) or not matches(meta) then
    return {rejectionFingerprint(KEYS[3])}
  end
end
`

// Both account projections change atomically. A delayed rebuild may still
// publish its IDs/revision, but must not restore an older OAuth model policy.
const schedulerWriteAstraAccountScript = schedulerOAuthAccountRead + schedulerAstraVersionGuard + schedulerModelRejectionGuard + `
if isNewer(full) or isNewer(meta) then return previous end
redis.call('SET', KEYS[1], ARGV[1])
redis.call('SET', KEYS[2], ARGV[2])
return previous
`

// Use Redis's digest as an opaque equality check. PostgreSQL NOW() reflects
// transaction start, so comparing updated_at cannot order concurrent commits.
const schedulerQuotaFingerprint = schedulerOAuthAccountRead + schedulerModelRejectionFingerprint + `
local fingerprint = rejectionFingerprint(KEYS[4])
`

const schedulerPublishOpenAIAccount = `
if current == ARGV[1] and previous == ARGV[2] then return 1 end
` + schedulerAstraVersionGuard + `
if isNewer(full) or isNewer(meta) then return 2 end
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

const schedulerWriteQuotaAccountScript = schedulerQuotaFingerprint + `
if ARGV[4] ~= fingerprint then return 0 end
` + schedulerPublishOpenAIAccount

// A competing publication returns the new digest for a bounded retry.
// The next database read must follow that digest, even on a cold cache.
const schedulerResolveModelRejectionScript = schedulerQuotaFingerprint + `
if ARGV[4] ~= fingerprint then return fingerprint end
` + schedulerPublishOpenAIAccount

type schedulerAccountLoader func(context.Context, []int64) ([]service.Account, error)

func (c *schedulerCache) setModelRejectionLoader(load schedulerAccountLoader) {
	c.modelRejectionLoader.CompareAndSwap(nil, &load)
}

// Recheck changed or missing projections in batches. Eviction must not let
// a late write re-enable a denied model, or resurrect a cleared rejection.
// On failure leave the conflicting projections alone for the next refresh.
func (c *schedulerCache) resolveModelRejectionConflicts(ctx context.Context, pending map[int64]string) error {
	load := c.modelRejectionLoader.Load()
	if load == nil {
		return errors.New("scheduler model rejection conflict requires a committed account reader")
	}
	for attempt := 0; attempt < 3; attempt++ {
		ids := make([]int64, 0, len(pending))
		for id := range pending {
			ids = append(ids, id)
		}
		accounts, err := (*load)(ctx, ids)
		if err != nil {
			return err
		}
		pipe := c.rdb.Pipeline()
		writes := make(map[int64]*redis.Cmd, len(ids))
		for _, account := range accounts {
			digest, found := pending[account.ID]
			if !found || !account.IsOpenAIOAuth() {
				return errors.New("scheduler model rejection conflict no longer belongs to the requested OAuth account")
			}
			full, meta, err := marshalSchedulerCacheAccount(account)
			if err != nil {
				return err
			}
			_, at := service.LatestOpenAIAstraSample(account.Extra[service.OpenAIAstraPolicyExtraKey])
			writes[account.ID] = pipe.Eval(ctx, schedulerResolveModelRejectionScript, schedulerOpenAIAccountKeys(account.ID),
				full, meta, schedulerAstraVersion(at), digest, newSchedulerAccountMetaRevision())
		}
		if len(writes) != len(pending) {
			return service.ErrAccountNotFound
		}
		if _, err := pipe.Exec(ctx); err != nil {
			return err
		}
		for id, cmd := range writes {
			switch result := cmd.Val().(type) {
			case string:
				pending[id] = result
			case int64:
				if result != 1 {
					return errors.New("scheduler model rejection refresh encountered a newer Astra policy")
				}
				delete(pending, id)
			default:
				return errors.New("unexpected scheduler model rejection refresh result")
			}
		}
		if len(pending) == 0 {
			return nil
		}
	}
	return errors.New("scheduler model rejection snapshot changed during every refresh attempt")
}

func schedulerOpenAIAccountKeys(id int64) []string {
	key := strconv.FormatInt(id, 10)
	return []string{schedulerAccountKey(key), schedulerAccountMetaKey(key),
		schedulerAccountMetaRevisionKeyForPlatform(service.PlatformOpenAI), schedulerAccountMetaRevisionKey}
}

// The digest read replaces the normal pre-write MGET. No database row or
// Redis connection is held across the other store's I/O. A conflict requires
// a fresh database read, even when both writers have the same Astra version.
func (c *schedulerCache) refreshOpenAIQuotaSnapshot(ctx context.Context, id int64, load func(context.Context, int64) (*service.Account, error)) error {
	keys := schedulerOpenAIAccountKeys(id)
	for attempt := 0; attempt < 3; attempt++ {
		digest, readErr := c.rdb.Eval(ctx, schedulerQuotaFingerprint+"return fingerprint", keys).Text()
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
		if published == 1 || published == 2 {
			return nil
		}
	}
	return errors.New("scheduler quota snapshot changed during every refresh attempt")
}
