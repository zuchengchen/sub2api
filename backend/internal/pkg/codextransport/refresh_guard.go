package codextransport

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"time"

	"github.com/redis/go-redis/v9"
)

// The same credential can be submitted through a bound account or through
// import. A rollout change, Rust restart or Go restart cannot make a lost
// response safe to retry. Store only the digest and a random attempt owner.
const refreshClaimsKey = "codex:oauth:pending:v1"
const MaxRefreshClaims = 65536

var claimRefresh = redis.NewScript(`
if redis.call('HLEN', KEYS[1]) >= tonumber(ARGV[3]) then return 0 end
return redis.call('HSETNX', KEYS[1], ARGV[1], ARGV[2])
`)

var finishRefresh = redis.NewScript(`
if redis.call('HGET', KEYS[1], ARGV[1]) ~= ARGV[2] then return 0 end
return redis.call('HDEL', KEYS[1], ARGV[1])
`)

type RefreshClaim struct {
	store *sessionStore
	field string
	owner string
}

// ClaimRefresh supplements the service's in-memory guard in deployments
// using the gateway Redis store. The independent recorder has no Redis.
func ClaimRefresh(ctx context.Context, digest [sha256.Size]byte) (RefreshClaim, bool) {
	s := sharedStore.Load()
	if s == nil || s.path != os.Getenv(RolloutEnv) {
		return RefreshClaim{}, true
	}
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return RefreshClaim{}, false
	}
	claim := RefreshClaim{s, hex.EncodeToString(digest[:]), hex.EncodeToString(nonce[:])}
	ctx, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
	defer cancel()
	n, err := claimRefresh.Run(ctx, s.client, []string{refreshClaimsKey}, claim.field, claim.owner, MaxRefreshClaims).Int()
	return claim, err == nil && n == 1
}

// Resolve is only for a definitive outcome. A late cleanup must never
// release a newer owner's claim. Failure leaves the grant blocked.
func (c RefreshClaim) Resolve() bool {
	if c.store == nil {
		return true
	}
	ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
	defer cancel()
	n, err := finishRefresh.Run(ctx, c.store.client, []string{refreshClaimsKey}, c.field, c.owner).Int()
	return err == nil && n == 1
}
