package middleware

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	ippkg "github.com/Wei-Shaw/sub2api/internal/pkg/ip"
	"github.com/alicebob/miniredis/v2"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

func newLoginLimiterForTest(t *testing.T) (*RateLimiter, *miniredis.Miniredis) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr(), MaxRetries: -1})
	t.Cleanup(func() { _ = client.Close() })
	return NewRateLimiter(client), server
}

func TestLimitLoginDispatchesOnlyOnceAndFailsClosed(t *testing.T) {
	limiter, server := newLoginLimiterForTest(t)
	normalCalls, limitedCalls := 0, 0
	router := gin.New()
	router.POST("/login", limiter.LimitLogin("auth-login", func(c *gin.Context, limit *LoginRateLimit) {
		limitedCalls++
		limit.Reject(c)
	}), func(c *gin.Context) {
		normalCalls++
		c.Status(http.StatusOK)
	})
	request := func(ip, proxyStatus string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/login", nil)
		req.RemoteAddr = ip + ":1234"
		req.Header.Set(loginLimitHeader, proxyStatus)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		return w
	}

	for range loginRequestsPerWindow {
		require.Equal(t, http.StatusOK, request("192.0.2.1", "").Code)
	}
	w := request("192.0.2.1", "PASSED")
	require.Equal(t, http.StatusTooManyRequests, w.Code)
	require.NotEmpty(t, w.Header().Get("Retry-After"))
	require.Contains(t, w.Body.String(), "rate limit exceeded")

	w = request("192.0.2.2", "REJECTED_DRY_RUN")
	require.Equal(t, http.StatusTooManyRequests, w.Code)
	require.Empty(t, w.Header().Get("Retry-After"))
	require.False(t, server.Exists("rate_limit:auth-login:192.0.2.2"))
	for range loginRequestsPerWindow {
		require.Equal(t, http.StatusOK, request("192.0.2.2", "DELAYED_DRY_RUN").Code)
	}
	require.Equal(t, http.StatusTooManyRequests, request("192.0.2.2", "").Code)
	require.Equal(t, 2*loginRequestsPerWindow, normalCalls)
	require.Equal(t, 3, limitedCalls)

	require.NoError(t, limiter.redis.Close())
	for _, proxyStatus := range []string{"", "REJECTED_DRY_RUN"} {
		w = request("192.0.2.3", proxyStatus)
		require.Equal(t, http.StatusTooManyRequests, w.Code)
		require.NotEmpty(t, w.Header().Get("Retry-After"))
	}
	require.Equal(t, 2*loginRequestsPerWindow, normalCalls)
	require.Equal(t, 3, limitedCalls)
}

func testPasswordCheckContext() *gin.Context {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/login", nil)
	return c
}

func TestAdminPasswordRetriesUseTrustedProxyChainUnderLegacyIPMode(t *testing.T) {
	limiter, server := newLoginLimiterForTest(t)
	router := gin.New()
	require.NoError(t, router.SetTrustedProxies([]string{"127.0.0.1"}))
	router.Use(func(c *gin.Context) {
		ippkg.SetForwardedIPSettings(c, true, nil)
		c.Next()
	})
	checks := 0
	router.POST("/login", limiter.LimitLogin("auth-login", func(c *gin.Context, limit *LoginRateLimit) {
		limit.VerifyAdminPassword(c, 7, "hash", "wrong", func() bool {
			checks++
			return false
		})
		limit.Reject(c)
	}), func(c *gin.Context) { c.Status(http.StatusOK) })
	send := func(clientIP, legacyIP, proxyStatus string) int {
		req := httptest.NewRequest(http.MethodPost, "/login", nil)
		req.RemoteAddr = "127.0.0.1:1234"
		req.Header.Set("X-Forwarded-For", clientIP)
		req.Header.Set("CF-Connecting-IP", legacyIP)
		req.Header.Set(loginLimitHeader, proxyStatus)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		return w.Code
	}

	const sourceIP = "203.0.113.10"
	const legacyIP = "198.51.100.10"
	require.Equal(t, http.StatusOK, send(sourceIP, legacyIP, ""))
	require.True(t, server.Exists("rate_limit:auth-login:"+legacyIP))
	for i := range adminPasswordRetryLimit + 1 {
		require.Equal(t, http.StatusTooManyRequests, send(sourceIP, "198.51.100."+strconv.Itoa(i+1), "REJECTED_DRY_RUN"))
	}
	require.Equal(t, adminPasswordRetryLimit, checks)
	require.True(t, server.Exists("rate_limit:auth-admin-password:"+sourceIP+":7"))
	require.Equal(t, http.StatusTooManyRequests, send("203.0.113.11", legacyIP, "REJECTED_DRY_RUN"))
	require.Equal(t, adminPasswordRetryLimit+1, checks)
}

func TestAdminPasswordRetriesCountOnlyFailedChecksPerUserAndSource(t *testing.T) {
	limiter, server := newLoginLimiterForTest(t)
	c := testPasswordCheckContext()
	limit := &LoginRateLimit{limiter: limiter, sourceIP: "192.0.2.1"}
	const userID = 7
	const hash = "test-stored-hash"
	for range 12 {
		require.True(t, limit.VerifyAdminPassword(c, userID, hash, "good", func() bool { return true }))
	}
	require.Empty(t, server.Keys())

	for i := range adminPasswordRetryLimit {
		require.False(t, limit.VerifyAdminPassword(c, userID, hash, "bad-"+strconv.Itoa(i), func() bool { return false }))
	}
	expectBlocked := func() bool {
		t.Fatal("password was compared after exhausting the failure budget")
		return false
	}
	require.False(t, limit.VerifyAdminPassword(c, userID, hash, "other", expectBlocked))
	require.True(t, limit.VerifyAdminPassword(c, userID+1, hash, "good", func() bool { return true }))
	secondSource := &LoginRateLimit{limiter: limiter, sourceIP: "192.0.2.2"}
	require.True(t, secondSource.VerifyAdminPassword(c, userID, hash, "good", func() bool { return true }))

	keys := server.Keys()
	require.Equal(t, []string{"rate_limit:auth-admin-password:192.0.2.1:7"}, keys)
	tickets, err := limiter.redis.ZRange(context.Background(), keys[0], 0, -1).Result()
	require.NoError(t, err)
	require.Len(t, tickets, adminPasswordRetryLimit)
	for _, ticket := range tickets {
		require.NotContains(t, ticket, hash)
		require.NotContains(t, ticket, "bad-")
	}
	server.FastForward(loginRateWindow)
	require.True(t, limit.VerifyAdminPassword(c, userID, hash, "good", func() bool { return true }))

	require.NoError(t, limiter.redis.Close())
	require.False(t, limit.VerifyAdminPassword(c, userID, hash, "good", expectBlocked))
}

func TestConcurrentAdminPasswordChecksShareOneReservation(t *testing.T) {
	limiter, _ := newLoginLimiterForTest(t)
	limit := &LoginRateLimit{limiter: limiter, sourceIP: "192.0.2.1"}
	for i := 0; i < adminPasswordRetryLimit-1; i++ {
		require.False(t, limit.VerifyAdminPassword(testPasswordCheckContext(), 7, "hash", strconv.Itoa(i), func() bool { return false }))
	}

	// Hold the last available reservation while the same valid credentials
	// arrive concurrently. Followers must join that comparison.
	var verified atomic.Int32
	leaderStarted := make(chan struct{})
	releaseLeader := make(chan struct{})
	var release sync.Once
	defer release.Do(func() { close(releaseLeader) })
	verify := func() bool {
		if verified.Add(1) == 1 {
			close(leaderStarted)
		}
		<-releaseLeader
		return true
	}
	const workers = 20
	results := make(chan bool, workers)
	run := func() {
		results <- limit.VerifyAdminPassword(testPasswordCheckContext(), 7, "hash", "good", verify)
	}
	go run()
	select {
	case <-leaderStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("password comparison never started")
	}
	var started sync.WaitGroup
	started.Add(workers - 1)
	for i := 1; i < workers; i++ {
		go func() {
			started.Done()
			run()
		}()
	}
	started.Wait()
	select {
	case <-results:
		t.Fatal("concurrent request rejected before the shared comparison completed")
	case <-time.After(50 * time.Millisecond):
	}
	release.Do(func() { close(releaseLeader) })
	for range workers {
		require.True(t, <-results)
	}
	require.Equal(t, int32(1), verified.Load())
}

func TestAdminPasswordRefundCannotEraseANewWindowOrShareAnOldHash(t *testing.T) {
	limiter, server := newLoginLimiterForTest(t)
	limit := &LoginRateLimit{limiter: limiter, sourceIP: "192.0.2.1"}
	start := time.Now()
	server.SetTime(start)
	checkStarted := make(chan struct{})
	releaseCheck := make(chan struct{})
	var release sync.Once
	defer release.Do(func() { close(releaseCheck) })
	originalResult := make(chan bool, 1)
	go func() {
		originalResult <- limit.VerifyAdminPassword(testPasswordCheckContext(), 7, "old-hash", "password", func() bool {
			close(checkStarted)
			<-releaseCheck
			return true
		})
	}()
	select {
	case <-checkStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("password comparison never started")
	}

	server.SetTime(start.Add(loginRateWindow + time.Millisecond))
	changedHashResult := make(chan bool, 1)
	go func() {
		changedHashResult <- limit.VerifyAdminPassword(testPasswordCheckContext(), 7, "new-hash", "password", func() bool { return false })
	}()
	select {
	case ok := <-changedHashResult:
		require.False(t, ok)
	case <-time.After(3 * time.Second):
		t.Fatal("the new password hash joined an obsolete comparison")
	}
	for i := 1; i < adminPasswordRetryLimit; i++ {
		require.False(t, limit.VerifyAdminPassword(testPasswordCheckContext(), 7, "new-hash", strconv.Itoa(i), func() bool { return false }))
	}
	release.Do(func() { close(releaseCheck) })
	require.True(t, <-originalResult)
	require.False(t, limit.VerifyAdminPassword(testPasswordCheckContext(), 7, "new-hash", "good", func() bool {
		t.Fatal("late refund erased another request's reservation")
		return true
	}))
}
