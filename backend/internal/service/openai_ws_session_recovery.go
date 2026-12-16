package service

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

const openAIWSSessionFallbackCooldown = 5 * time.Minute
const openAIWSRequestRoutesKey = "sub2api.openai.ws_request_routes"

type openAIWSSessionGenerationKey struct{}

type openAIWSRequestRoute struct {
	generation uint64
	reason     string
}

// Protected by openAIWSSessionRegistryMu. Each recovery gets an independent
// generation, even when a previous session was evicted for inactivity.
var nextOpenAIWSSessionGeneration uint64

func openAIWSSessionGeneration(ctx context.Context) uint64 {
	if ctx == nil {
		return 0
	}
	generation, _ := ctx.Value(openAIWSSessionGenerationKey{}).(uint64)
	return generation
}

// A foreground request may leave temporary fallback exactly once. A retry of
// the same request cannot restart WS after waiting for HTTP or Retry-After.
func (s *OpenAIGatewayService) beginOpenAIWSSessionRequest(ctx context.Context, c *gin.Context, scope openAIWSSessionScope, body []byte, now time.Time) (context.Context, string) {
	if s == nil || scope.AccountID <= 0 || scope.Session == "" || !s.openAIWSSessionDisableEnabled() {
		return ctx, ""
	}
	// Inspect the body only when recovery is due, outside the shared lock.
	openAIWSSessionRegistryMu.Lock()
	state := s.openAIWSSessionStateLocked(scope)
	foreground := false
	if state.recoveryDue(now) {
		openAIWSSessionRegistryMu.Unlock()
		foreground = gjson.GetBytes(body, "generate").Type != gjson.False && !gjson.GetBytes(body, "background").Bool()
		openAIWSSessionRegistryMu.Lock()
		state = s.openAIWSSessionStateLocked(scope)
	}
	defer openAIWSSessionRegistryMu.Unlock()

	// A single request may try more than one account. All accesses to this
	// per-request map are serialized by openAIWSSessionRegistryMu.
	var routes map[openAIWSSessionScope]openAIWSRequestRoute
	if c != nil {
		raw, _ := c.Get(openAIWSRequestRoutesKey)
		routes, _ = raw.(map[openAIWSSessionScope]openAIWSRequestRoute)
		if routes == nil {
			routes = make(map[openAIWSSessionScope]openAIWSRequestRoute)
			c.Set(openAIWSRequestRoutesKey, routes)
		}
	}
	if prior, frozen := routes[scope]; frozen {
		if prior.reason != "" {
			return ctx, prior.reason
		}
		if prior.generation != state.generation {
			return ctx, "stale_generation"
		}
	} else if foreground && state.recoveryDue(now) {
		nextOpenAIWSSessionGeneration++
		// A new socket starts from full logical input without a second warmup.
		state = openAIWSSessionDisableState{generation: nextOpenAIWSSessionGeneration, prewarmStarted: true}
	}
	if state.reason != "" || state.prewarmStarted {
		s.storeOpenAIWSSessionStateLocked(scope, state)
	}
	if routes != nil {
		routes[scope] = openAIWSRequestRoute{generation: state.generation, reason: state.reason}
	}
	if state.generation != 0 {
		ctx = context.WithValue(ctx, openAIWSSessionGenerationKey{}, state.generation)
	}
	return ctx, state.reason
}

func (state openAIWSSessionDisableState) recoveryDue(now time.Time) bool {
	return !state.retryAt.IsZero() && !now.Before(state.retryAt)
}

func (s *OpenAIGatewayService) markOpenAIWSSessionDisabled(scope openAIWSSessionScope, reason string) {
	s.markOpenAIWSSessionFailure(scope, 0, reason, time.Now(), time.Time{})
}

func (s *OpenAIGatewayService) markOpenAIWSSessionFailure(scope openAIWSSessionScope, generation uint64, reason string, now, retryAt time.Time) {
	if s == nil || scope.AccountID <= 0 || scope.Session == "" || !s.openAIWSSessionDisableEnabled() {
		return
	}
	action := openAIWSSessionFallbackActionFor(reason)
	if !action.markDisable {
		return
	}
	openAIWSSessionRegistryMu.Lock()
	defer openAIWSSessionRegistryMu.Unlock()
	state := s.openAIWSSessionStateLocked(scope)
	if action.capability {
		// A late 426 wins even if the original dial outlived a cooldown.
		state.retryAt = time.Time{}
	} else {
		// Neither a stale dial nor an HTTP retry can prolong the deadline.
		if generation != state.generation || state.reason != "" {
			return
		}
		state.retryAt = now.Add(openAIWSSessionFallbackCooldown)
		if retryAt.After(state.retryAt) {
			state.retryAt = retryAt
		}
	}
	state.reason, state.since = reason, now
	s.storeOpenAIWSSessionStateLocked(scope, state)
}

// Capture Retry-After once as nonnegative decimal seconds or an HTTP date,
// matching codex-rs/http-client/src/retry_after.rs.
func openAIWSRetryDeadline(raw string, now time.Time) time.Time {
	value := strings.TrimSpace(raw)
	if value == "" {
		return time.Time{}
	}
	if seconds, err := strconv.ParseUint(value, 10, 64); err == nil {
		if seconds > uint64((1<<63-1)/time.Second) {
			return time.Time{}
		}
		return now.Add(time.Duration(seconds) * time.Second)
	}
	if deadline, err := http.ParseTime(value); err == nil && deadline.After(now) {
		return now.Add(deadline.Sub(now))
	}
	return time.Time{}
}

func wrapOpenAIWSEventFallback(reason string, cause error, message []byte) error {
	fallback := &openAIWSFallbackError{Reason: strings.TrimSpace(reason), Err: cause}
	now := time.Now()
	for _, path := range []string{"response.error.headers", "error.headers", "headers"} {
		gjson.GetBytes(message, path).ForEach(func(key, value gjson.Result) bool {
			if strings.EqualFold(key.String(), "Retry-After") {
				fallback.retryAt = openAIWSRetryDeadline(value.String(), now)
				return false
			}
			return true
		})
		if !fallback.retryAt.IsZero() {
			break
		}
	}
	return fallback
}

func openAIWSFallbackRetryAt(err error) time.Time {
	var fallback *openAIWSFallbackError
	if errors.As(err, &fallback) && fallback != nil {
		return fallback.retryAt
	}
	return time.Time{}
}

func openAIWSWaitForFallback(ctx context.Context, c *gin.Context, started time.Time, budget time.Duration, deadline time.Time) bool {
	if ctx.Err() != nil {
		return false
	}
	delay := time.Until(deadline)
	if delay <= 0 {
		return true
	}
	if end, ok := ctx.Deadline(); (ok && deadline.After(end)) || (budget > 0 && deadline.After(started.Add(budget))) || !allowOpenAIRecoveryWait(ctx, delay) {
		// Preserve the upstream retry boundary without occupying a slot past
		// the configured retry budget.
		if c != nil && c.Writer != nil && !c.Writer.Written() {
			c.Header("Retry-After", strconv.FormatInt(int64((delay-1)/time.Second+1), 10))
		}
		return false
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return ctx.Err() == nil
	}
}
