package service

import (
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

// defaultRetryAfterMaxSeconds is the safe default for the downstream
// Retry-After header. Upstream cooldown windows can be hours long; a client
// that sleeps that long after a transient failure is effectively down.
const defaultRetryAfterMaxSeconds = 300

// DownstreamRetryAfterMaxSeconds resolves the configured Retry-After cap,
// falling back to the built-in default when the config is missing or invalid.
func DownstreamRetryAfterMaxSeconds(cfg *config.Config) int {
	if cfg != nil && cfg.Gateway.RetryAfterMaxSeconds > 0 {
		return cfg.Gateway.RetryAfterMaxSeconds
	}
	return defaultRetryAfterMaxSeconds
}

// UpstreamRateLimitRetryAfterSeconds derives an integer Retry-After value from
// an explicit upstream rate-limit response (HTTP 429). The value is rounded up
// to whole seconds and capped at maxSeconds.
//
// The policy is deliberately narrow: only a 429 that is not capacity shedding
// qualifies. Providers advertise multi-minute retry windows for
// server_is_overloaded / capacity-shed responses, and clients that honor them
// sleep through what is usually a short blip (#8560, #8938). Generic 5xx
// responses are ignored for the same reason.
func UpstreamRateLimitRetryAfterSeconds(statusCode int, headers http.Header, body []byte, maxSeconds int) (int, bool) {
	if statusCode != http.StatusTooManyRequests {
		return 0, false
	}
	if isOpenAIRequestScopedCapacityShed(ExtractUpstreamErrorMessage(body), body) {
		return 0, false
	}
	delay, ok := parseUpstreamRetryAfterDelay(headers, body)
	if !ok || delay <= 0 {
		return 0, false
	}
	if maxSeconds <= 0 {
		maxSeconds = defaultRetryAfterMaxSeconds
	}
	seconds := int(math.Ceil(delay.Seconds()))
	if seconds < 1 {
		seconds = 1
	}
	if seconds > maxSeconds {
		seconds = maxSeconds
	}
	return seconds, true
}

// SetUpstreamRateLimitRetryAfter mirrors an upstream rate-limit hint onto the
// downstream response headers. It is a no-op for non-rate-limit statuses and
// for capacity-shed responses.
func SetUpstreamRateLimitRetryAfter(c *gin.Context, statusCode int, headers http.Header, body []byte, cfg *config.Config) {
	if c == nil {
		return
	}
	if seconds, ok := UpstreamRateLimitRetryAfterSeconds(statusCode, headers, body, DownstreamRetryAfterMaxSeconds(cfg)); ok {
		c.Header("Retry-After", strconv.Itoa(seconds))
	}
}

// Read delays only from provider headers and known error envelopes. Honor
// the longest valid hint so a shorter duplicate cannot cause an early retry.
func parseUpstreamRetryAfterDelay(headers http.Header, body []byte) (time.Duration, bool) {
	var delay time.Duration
	consider := func(key, raw string) {
		key = strings.ToLower(strings.TrimSpace(key))
		if !isOpenAICapacityShedRetryAfterHeaderKey(key) {
			return
		}
		unit := time.Second
		if strings.HasSuffix(key, "ms") {
			unit = time.Millisecond
		}
		raw = strings.TrimSpace(raw)
		if amount, err := strconv.ParseFloat(raw, 64); err == nil && amount > 0 && !math.IsInf(amount, 0) {
			// Never wrap a large valid hint into a negative (immediate) wait.
			nanos := math.Ceil(amount * float64(unit))
			if nanos >= float64(math.MaxInt64) {
				delay = time.Duration(math.MaxInt64)
				return
			}
			delay = max(delay, time.Duration(nanos))
		} else if unit == time.Second {
			if resetAt, err := http.ParseTime(raw); err == nil {
				delay = max(delay, time.Until(resetAt))
			}
		}
	}
	for key, values := range headers {
		if isOpenAICapacityShedRetryAfterHeaderKey(key) {
			for _, value := range values {
				consider(key, value)
			}
		}
	}
	for _, path := range []string{"error", "response.error"} {
		event := gjson.GetBytes(body, path)
		if !event.IsObject() {
			continue
		}
		read := func(key, value gjson.Result) bool {
			if value.Type == gjson.Number || value.Type == gjson.String {
				consider(key.Str, value.String())
			}
			return true
		}
		event.ForEach(read)
		if fields := event.Get("headers"); fields.IsObject() {
			fields.ForEach(read)
		}
	}
	return delay, delay > 0
}

// ceilRetryAfterSeconds converts a recovery duration into whole seconds,
// applying the downstream cap. It returns 0 when the duration is unknown or
// already elapsed, so callers can omit the header instead of guessing.
func ceilRetryAfterSeconds(delay time.Duration, maxSeconds int) int {
	if delay <= 0 {
		return 0
	}
	if maxSeconds <= 0 {
		maxSeconds = defaultRetryAfterMaxSeconds
	}
	seconds := int(math.Ceil(delay.Seconds()))
	if seconds < 1 {
		seconds = 1
	}
	if seconds > maxSeconds {
		seconds = maxSeconds
	}
	return seconds
}
