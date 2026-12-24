package codextransport

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"os"
	"sync/atomic"
	"time"

	"github.com/redis/go-redis/v9"
)

// Only the Go gateway uses Redis. A worker never learns a Redis address or
// key. Bind the store to the process's configured deployment, not to an
// account, so an off -> selected -> all switch can drain earlier sessions.
type sessionStore struct {
	path   string
	client *redis.Client
}

var sharedStore atomic.Pointer[sessionStore]

func UseSessionStore(client *redis.Client) {
	if path := os.Getenv(RolloutEnv); path != "" && client != nil {
		sharedStore.Store(&sessionStore{path: path, client: client.WithTimeout(250 * time.Millisecond)})
	}
}

// g = legacy Go, f = fallback Go with release profile, r = Rust reserved,
// s:<random claim> = first Rust delivery, c = concurrent or later delivery.
// Even a new gateway process must lose the first-delivery right when another
// handler could already have sent. A lost Redis reply cannot authorize Go.
var bindSession = redis.NewScript(`
local route = redis.call('GET', KEYS[1])
if not route then
  route = ARGV[1]
elseif route ~= 'g' and route ~= 'f' and route ~= 'r' and route ~= 'c'
  and not (string.len(route) == 34 and string.match(route, '^s:%x+$')) then
  return 'invalid'
end
if ARGV[2] == 'lookup' then return route end
if ARGV[2] == 'send' then
  if route == 'r' then route = ARGV[3]
  elseif string.sub(route,1,2) == 's:' then route = 'c' end
end
redis.call('SET', KEYS[1], route, 'PX', ARGV[4])
return route
`)

var moveSession = redis.NewScript(`
if redis.call('GET', KEYS[1]) ~= ARGV[1] then return 0 end
redis.call('SET', KEYS[1], 'f', 'PX', ARGV[2])
return 1
`)

func redisRouteKey(key routeKey) string {
	return "codex:route:v1:" + hex.EncodeToString(key[:])
}

func (s *sessionStore) decide(key routeKey, selected bool, op routeOperation) Decision {
	initial, action, claim := "g", "lookup", ""
	if selected {
		initial = "r"
	}
	switch op {
	case reserve, legacy:
		action = "reserve"
	case sendAttempt:
		action = "send"
		var buf [16]byte
		if _, err := rand.Read(buf[:]); err != nil {
			return Decision{Rust: true, invalid: true}
		}
		claim = "s:" + hex.EncodeToString(buf[:])
	}
	ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
	defer cancel()
	route, err := bindSession.Run(ctx, s.client, []string{redisRouteKey(key)}, initial, action, claim, pinIdle.Milliseconds()).Text()
	if err != nil || route == "invalid" || route == "" {
		return Decision{Rust: true, invalid: true}
	}
	first := claim != "" && claim == route
	return Decision{Rust: route != "g" && route != "f", key: key, store: s, claim: claim, first: first, pin: &sessionPin{release: route != "g"}}
}

func (d Decision) moveStored(ctx context.Context) bool {
	ctx, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
	defer cancel()
	ok, err := moveSession.Run(ctx, d.store.client, []string{redisRouteKey(d.key)}, d.claim, pinIdle.Milliseconds()).Int()
	return err == nil && ok == 1 && ctx.Err() == nil
}

// SessionStoreEnabled guards migration hints at existing gateway admissions.
func SessionStoreEnabled() bool {
	s := sharedStore.Load()
	return s != nil && s.path == os.Getenv(RolloutEnv)
}

// HasStoredSession is a read-only check for the preconnect admission path.
// Never create a binding during a speculative lookup.
func HasStoredSession(account int64, scoped string) (bool, error) {
	s := sharedStore.Load()
	if path := os.Getenv(RolloutEnv); path != "" && (s == nil || s.path != path) {
		return false, errUnavailable
	}
	if s == nil || s.path != os.Getenv(RolloutEnv) || account <= 0 || scoped == "" {
		return false, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
	defer cancel()
	count, err := s.client.Exists(ctx, redisRouteKey(sessionKey(s.path, account, scoped))).Result()
	return count == 1, err
}

// ReserveNewSession is only for an admitted, initial speculative upgrade.
// SET NX uses the same route and lifetime as bindSession. It neither extends
// an existing pin nor consumes the first application's delivery right.
func ReserveNewSession(ctx context.Context, account int64, scoped string) (bool, error) {
	s := sharedStore.Load()
	p := current()
	if s == nil || s.path != os.Getenv(RolloutEnv) || p == invalid || p == disabled || account <= 0 || scoped == "" || ctx.Err() != nil {
		return false, errUnavailable
	}
	route := "g"
	if p.Mode == "all" || p.selected[account] {
		route = "r"
	}
	claimCtx, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
	defer cancel()
	created, err := s.client.SetNX(claimCtx, redisRouteKey(sessionKey(s.path, account, scoped)), route, pinIdle).Result()
	if err != nil || !created {
		return false, errUnavailable
	}
	return route == "r", nil
}
