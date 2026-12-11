package middleware

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"fmt"
	"log"
	"time"

	ippkg "github.com/Wei-Shaw/sub2api/internal/pkg/ip"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
)

const (
	loginLimitHeader          = "X-Sub2api-Login-Limit"
	loginRateWindow           = time.Minute
	loginRequestsPerWindow    = 20
	adminPasswordRetryLimit   = 5
	adminPasswordRedisTimeout = 3 * time.Second
)

// LoginRateLimit carries the original rejection while a login handler checks
// whether it can authenticate an active administrator.
type LoginRateLimit struct {
	limiter    *RateLimiter
	sourceIP   string
	retryAfter time.Duration
}

// LimitLogin preserves the per-IP login budget. A reverse proxy may report
// that its tighter limit was reached, but cannot grant an exemption.
func (r *RateLimiter) LimitLogin(key string, onLimited func(*gin.Context, *LoginRateLimit)) gin.HandlerFunc {
	return func(c *gin.Context) {
		ctx := c.Request.Context()
		var retryAfter time.Duration
		var err error
		if c.GetHeader(loginLimitHeader) == "REJECTED_DRY_RUN" {
			// Requests rejected by the proxy never used the application's
			// budget. Keep that separation and still fail closed on Redis loss.
			err = r.redis.Ping(ctx).Err()
		} else {
			var result AllowResult
			result, err = r.Allow(ctx, key+":"+clientIPForRateLimit(c), loginRequestsPerWindow, loginRateWindow)
			if err == nil && result.Allowed {
				c.Next()
				return
			}
			retryAfter = result.RetryAfter
		}
		if err != nil {
			log.Printf("[RateLimit] redis error: key=%s mode=fail-close err=%v", r.prefix+key, err)
			abortRateLimit(c, loginRateWindow)
			return
		}

		// Password retries use only Gin's trusted proxy chain, even if the
		// ordinary login budget enables legacy forwarding-header compatibility.
		limit := &LoginRateLimit{limiter: r, sourceIP: ippkg.GetTrustedClientIP(c), retryAfter: retryAfter}
		// The limited handler completes this request itself. Gin must not
		// subsequently run the normal handler and issue another session.
		c.Abort()
		if onLimited == nil {
			limit.Reject(c)
			return
		}
		onLimited(c, limit)
	}
}

// Reject sends a 429 and includes Retry-After when the limiter supplied it.
func (l *LoginRateLimit) Reject(c *gin.Context) {
	abortRateLimit(c, l.retryAfter)
}

// Reserve BEFORE comparing a password so concurrent guesses share a bound.
// An unguessable ticket lets a successful check refund only its own attempt,
// even if it finishes after the window has expired. The same ticket can be
// retried safely if the client loses the script's reply.
var reserveAdminPasswordAttempt = redis.NewScript(`
local key, ticket = KEYS[1], ARGV[1]
local window, limit = tonumber(ARGV[2]), tonumber(ARGV[3])
local now = redis.call('TIME')
local now_ms = tonumber(now[1]) * 1000 + math.floor(tonumber(now[2]) / 1000)
redis.call('ZREMRANGEBYSCORE', key, '-inf', now_ms - window)
if redis.call('ZSCORE', key, ticket) then return 1 end
if redis.call('ZCARD', key) >= limit then return 0 end
redis.call('ZADD', key, now_ms, ticket)
redis.call('PEXPIRE', key, window)
return 1
`)

// VerifyAdminPassword bounds failed password checks once the ordinary budget
// is exhausted. Call only for an active, server-resolved administrator.
func (l *LoginRateLimit) VerifyAdminPassword(c *gin.Context, userID int64, passwordHash, password string, verify func() bool) bool {
	if userID <= 0 || passwordHash == "" || password == "" || verify == nil {
		return false
	}
	key := fmt.Sprintf("%sauth-admin-password:%s:%d", l.limiter.prefix, l.sourceIP, userID)
	// Bind coalescing to the source, user, stored hash and candidate. Only
	// this short-lived, process-keyed digest enters the singleflight map.
	fingerprint := hmac.New(sha256.New, []byte(l.limiter.loginFlightSecret))
	fmt.Fprintf(fingerprint, "%s\x00%s\x00%s", key, passwordHash, password)
	flightKey := string(fingerprint.Sum(nil))
	result, err, _ := l.limiter.loginPasswordChecks.Do(flightKey, func() (any, error) {
		// A disconnected leader must not strand reservations or interrupt a
		// check shared by other concurrent requests with the same credentials.
		ctx := context.WithoutCancel(c.Request.Context())
		ticket := rand.Text()
		reserveCtx, cancel := context.WithTimeout(ctx, adminPasswordRedisTimeout)
		allowed, err := reserveAdminPasswordAttempt.Run(reserveCtx, l.limiter.redis, []string{key}, ticket, loginRateWindow.Milliseconds(), adminPasswordRetryLimit).Int()
		cancel()
		if err != nil || allowed == 0 {
			return false, err
		}
		if !verify() {
			return false, nil
		}
		refundCtx, cancelRefund := context.WithTimeout(ctx, adminPasswordRedisTimeout)
		defer cancelRefund()
		return true, l.limiter.redis.ZRem(refundCtx, key, ticket).Err()
	})
	if err != nil {
		log.Printf("[RateLimit] admin password attempt unavailable: %v", err)
		return false
	}
	return result.(bool)
}
