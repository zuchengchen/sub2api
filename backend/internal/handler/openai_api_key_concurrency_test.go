package handler

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	coderws "github.com/coder/websocket"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// Model a second request holding the key while the user still has spare
// capacity. Acquisition and release share a counter across HTTP and WS.
type limitedKeySlotTestCache struct {
	*helperConcurrencyCacheStub
	active         map[string]int64
	limits         []int
	invalidRelease bool
}

var _ service.APIKeyConcurrencyCache = (*limitedKeySlotTestCache)(nil)

func (c *limitedKeySlotTestCache) AcquireAPIKeySlot(_ context.Context, keyID int64, limit int, requestID string) (bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.limits = append(c.limits, limit)
	used := 0
	for _, id := range c.active {
		if id == keyID {
			used++
		}
	}
	if used >= limit {
		return false, nil
	}
	if c.active == nil {
		c.active = make(map[string]int64)
	}
	c.active[requestID] = keyID
	return true, nil
}

func (c *limitedKeySlotTestCache) ReleaseAPIKeySlot(_ context.Context, keyID int64, requestID string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.apiKeyReleaseCalls++
	if c.active[requestID] != keyID {
		c.invalidRelease = true
	}
	delete(c.active, requestID)
	return nil
}

func TestAPIKeyConcurrencyFullReleasesUserSlot(t *testing.T) {
	for _, transport := range []string{"http", "ws"} {
		for _, queued := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/queued=%t", transport, queued), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					cache := &limitedKeySlotTestCache{helperConcurrencyCacheStub: &helperConcurrencyCacheStub{
						userSeq: []bool{true, true}, waitAllowed: true,
					}, active: map[string]int64{"holder": 42}}
					waited := 0
					if queued {
						cache.userSeq = append([]bool{false}, cache.userSeq...)
						waited = 1
					}
					helper := NewConcurrencyHelper(service.NewConcurrencyService(cache), SSEPingFormatNone, time.Second)
					key := &service.APIKey{ID: 42, Concurrency: 1}
					c, _ := newHelperTestContext(http.MethodPost, "/v1/responses")
					c.Set(string(middleware.ContextKeyAPIKey), key)
					acquire := func() (func(), error) {
						if transport == "ws" {
							return helper.AcquireUserSlotForAPIKeyWithWait(t.Context(), 7, 3, key, time.Second)
						}
						started := false
						return helper.acquireUserSlotWithWaitTimeout(c, 7, 3, time.Second, false, &started)
					}
					release, err := acquire()
					require.Nil(t, release)
					var denial *ConcurrencyError
					require.ErrorAs(t, err, &denial)
					require.Equal(t, "api_key", denial.SlotType)
					status, _, code, _ := concurrencyErrorResponse(err, "user")
					require.Equal(t, http.StatusTooManyRequests, status)
					require.Equal(t, gatewayConcurrencyLimitCode, code)
					require.Equal(t, waited, cache.waitIncrementCalls)
					require.Equal(t, waited, cache.waitDecrementCalls)
					require.Equal(t, 1, cache.userReleaseCalls)
					require.Zero(t, cache.apiKeyReleaseCalls)
					require.Equal(t, map[string]int64{"holder": 42}, cache.active)

					delete(cache.active, "holder")
					release, err = acquire()
					require.NoError(t, err)
					require.Len(t, cache.active, 1)
					release()
					require.Empty(t, cache.active)
					require.False(t, cache.invalidRelease)
					require.Equal(t, 2, cache.userReleaseCalls)
					require.Equal(t, 1, cache.apiKeyReleaseCalls)
					require.Equal(t, []int{1, 1}, cache.limits)
					require.Zero(t, cache.apiKeyTrackCalls)
				})
			})
		}
	}
}

func TestOpenAIWSAPIKeyConcurrencyLocalRejectionDoesNotPenalizeAccount(t *testing.T) {
	cache := &limitedKeySlotTestCache{helperConcurrencyCacheStub: &helperConcurrencyCacheStub{userSeq: []bool{true}}, active: map[string]int64{"holder": 42}}
	h := &OpenAIGatewayHandler{concurrencyHelper: NewConcurrencyHelper(service.NewConcurrencyService(cache), SSEPingFormatNone, time.Second)}
	release, err := h.acquireOpenAIWSUserSlot(t.Context(), middleware.AuthSubject{UserID: 7, Concurrency: 3}, &service.APIKey{ID: 42, Concurrency: 1})
	require.Nil(t, release)
	var closeErr *service.OpenAIWSClientCloseError
	require.ErrorAs(t, err, &closeErr)
	require.Equal(t, coderws.StatusTryAgainLater, closeErr.StatusCode())
	require.Contains(t, closeErr.Reason(), "API key concurrency")
	require.False(t, shouldReportOpenAIWSProxyAccountFailure(fmt.Errorf("wrapped turn: %w", err)))
	require.True(t, shouldReportOpenAIWSProxyAccountFailure(service.NewOpenAIWSClientCloseError(closeErr.StatusCode(), closeErr.Reason(), errors.New("upstream closed"))))
	require.Equal(t, 1, cache.userReleaseCalls)
}

func TestOpenAIWSAPIKeyConcurrencySharedWithHTTP(t *testing.T) {
	for _, mode := range []string{service.OpenAIWSIngressModeCtxPool, service.OpenAIWSIngressModePassthrough} {
		for _, laterTurn := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/later=%t", mode, laterTurn), func(t *testing.T) {
				cache := &limitedKeySlotTestCache{helperConcurrencyCacheStub: &helperConcurrencyCacheStub{
					userSeq: []bool{true, true, true}, accountSeq: []bool{true, true},
				}}
				url, upstream := newOpenAIWSKeySlotTestServer(t, mode, 3, 1, cache)
				helper := NewConcurrencyHelper(service.NewConcurrencyService(cache), SSEPingFormatNone, time.Second)
				c, _ := newHelperTestContext(http.MethodPost, "/v1/responses")
				c.Set(string(middleware.ContextKeyAPIKey), &service.APIKey{ID: 1951, Concurrency: 1})
				conn := dialOpenAIWSUserSlotTestClient(t, url)
				frame := `{"type":"response.create","model":"gpt-5.1","input":[{"role":"user","content":"test"}]}`
				allowed := 0
				if laterTurn {
					writeOpenAIWSUserSlotTestMessage(t, conn, frame)
					event, err := readOpenAIWSUserSlotTestEvent(conn)
					require.NoError(t, err)
					require.Equal(t, "resp_slot_wait_1", gjson.GetBytes(event, "response.id").String())
					require.Eventually(t, func() bool {
						cache.mu.Lock()
						defer cache.mu.Unlock()
						return cache.apiKeyReleaseCalls == 1 && len(cache.active) == 0
					}, 3*time.Second, 5*time.Millisecond)
					allowed++
				}

				started := false
				release, err := helper.AcquireUserSlotWithWait(c, 1851, 3, false, &started)
				require.NoError(t, err)
				writeOpenAIWSUserSlotTestMessage(t, conn, frame)
				_, err = readOpenAIWSUserSlotTestEvent(conn)
				require.Equal(t, coderws.StatusTryAgainLater, coderws.CloseStatus(err))
				require.ErrorContains(t, err, "API key concurrency")
				require.ErrorContains(t, err, "retry")
				require.EqualValues(t, allowed, upstream.Load())

				cache.mu.Lock()
				held := len(cache.active)
				cache.mu.Unlock()
				require.Equal(t, 1, held, "the HTTP holder must remain active")
				release()
				cache.mu.Lock()
				defer cache.mu.Unlock()
				require.Empty(t, cache.active)
				require.False(t, cache.invalidRelease)
				require.Zero(t, cache.apiKeyTrackCalls)
				require.Len(t, cache.limits, allowed+2)
				for _, limit := range cache.limits {
					require.Equal(t, 1, limit)
				}
				require.Equal(t, allowed+1, cache.apiKeyReleaseCalls)
				require.Equal(t, allowed+2, cache.userReleaseCalls)
			})
		}
	}
}
