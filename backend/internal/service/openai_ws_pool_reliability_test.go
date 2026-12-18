//go:build unit

package service

import (
	"context"
	"errors"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

func TestOpenAIWSConnPoolReleasePublishesIdleTime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := newOpenAIWSConn("handoff", 1, &openAIWSFakeConn{}, nil)
		defer c.close()
		require.True(t, c.tryAcquire())
		lease := &openAIWSConnLease{conn: c}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		const borrowers = 32
		type result struct {
			err      error
			lastUsed int64
		}
		results := make(chan result, borrowers)
		for range borrowers {
			go func() {
				err := c.acquireOrPoolChanged(ctx, nil)
				results <- result{err, c.lastUsedNano.Load()}
			}()
		}
		synctest.Wait()
		time.Sleep(openAIWSConnHealthCheckIdle + time.Second)
		at := time.Now()
		lease.Release()
		synctest.Wait()
		require.Len(t, results, 1)
		first := <-results
		require.NoError(t, first.err)
		require.Equal(t, at.UnixNano(), first.lastUsed)
		// A delayed duplicate release must not give out the current borrower's token.
		time.Sleep(time.Second)
		lease.Release()
		synctest.Wait()
		require.Empty(t, results)
		require.Equal(t, first.lastUsed, c.lastUsedNano.Load())
		cancel()
		synctest.Wait()
		require.Len(t, results, borrowers-1)
		for range borrowers - 1 {
			require.ErrorIs(t, (<-results).err, context.Canceled)
		}
		require.False(t, c.tryAcquire())
		c.release()
		require.True(t, c.tryAcquire())
		c.release()
	})
}

func TestOpenAIWSConnPoolReleaseRacingCancel(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := newOpenAIWSConn("cancel", 1, &openAIWSFakeConn{}, nil)
		defer c.close()
		for range 64 {
			require.True(t, c.tryAcquire())
			ctx, cancel := context.WithCancel(t.Context())
			result := make(chan error, 1)
			go func() { result <- c.acquireOrPoolChanged(ctx, nil) }()
			synctest.Wait()
			start := make(chan struct{})
			go func() { <-start; cancel() }()
			go func() { <-start; c.release() }()
			close(start)
			synctest.Wait()
			require.Len(t, result, 1)
			if err := <-result; err == nil {
				require.False(t, c.tryAcquire())
				c.release()
			} else {
				require.ErrorIs(t, err, context.Canceled)
			}
			require.True(t, c.tryAcquire(), "the only token must survive cancellation")
			c.release()
		}
	})
}

func TestOpenAIWSConnPoolFillRetryAfter(t *testing.T) {
	now := time.Date(2026, 12, 18, 1, 2, 3, 0, time.UTC)
	for _, tc := range []struct {
		name   string
		values []string
		want   time.Duration
	}{
		{"missing", nil, 30 * time.Second},
		{"empty", []string{""}, 30 * time.Second},
		{"invalid", []string{"later"}, 30 * time.Second},
		{"duplicate", []string{"120", "90"}, 30 * time.Second},
		{"combined", []string{"90, 120"}, 30 * time.Second},
		{"zero", []string{"0"}, 30 * time.Second},
		{"negative", []string{"-120"}, 30 * time.Second},
		{"signed", []string{"+120"}, 30 * time.Second},
		{"fraction", []string{"90.1"}, 30 * time.Second},
		{"expired", []string{now.Add(-time.Second).Format(http.TimeFormat)}, 30 * time.Second},
		{"short", []string{"5"}, 30 * time.Second},
		{"minimum", []string{"30"}, 30 * time.Second},
		{"long", []string{"90"}, 90 * time.Second},
		{"padded", []string{" \t0090 "}, 90 * time.Second},
		{"maximum", []string{"300"}, 300 * time.Second},
		{"above_maximum", []string{"301"}, 300 * time.Second},
		{"huge", []string{strings.Repeat("9", 128)}, 300 * time.Second},
		{"huge_invalid", []string{strings.Repeat("9", 128) + "!"}, 30 * time.Second},
		{"future", []string{now.Add(95 * time.Second).Format(http.TimeFormat)}, 95 * time.Second},
		{"distant", []string{now.Add(time.Hour).Format(http.TimeFormat)}, 300 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := http.Header{}
			for _, v := range tc.values {
				h.Add("Retry-After", v)
			}
			dial := &openAIWSDialError{StatusCode: http.StatusForbidden, ResponseHeaders: h}
			require.Equal(t, tc.want, openAIWSFillRejectionDelay(dial, now))
		})
	}
}

func TestOpenAIWSConnPoolFillRetryAfterScopeAndExpiry(t *testing.T) {
	for _, mode := range []string{"same", "other_scope", "rotated"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				pool, req, registry, key := newOpenAIWSFillFixture(t, 3, 3)
				defer pool.Close()
				var dials atomic.Int32
				pool.clientDialer = &oauthReliabilityEdgePoolDialer{dial: func(context.Context, http.Header) (openAIWSClientConn, int, http.Header, error) {
					if dials.Add(1) == 2 {
						return nil, 403, http.Header{"Cf-Mitigated": {"challenge"}, "Retry-After": {"90"}},
							&openAIWSHandshakeError{Body: []byte("<html>edge</html>"), Err: errors.New("rejected")}
					}
					return &openAIWSFakeConn{}, 101, nil, nil
				}}
				first, err := pool.Acquire(t.Context(), req)
				require.NoError(t, err)
				defer first.Release()
				synctest.Wait()
				require.EqualValues(t, 2, dials.Load())
				ap := pool.getOrCreateAccountPool(req.Account.ID)
				require.Equal(t, time.Now().Add(90*time.Second), ap.rejectedFillUntil[key])
				require.Empty(t, registry.entries, "no foreground strike or probe")
				time.Sleep(90*time.Second - time.Nanosecond)
				if mode != "same" {
					req.BeforeFreshDial = oauthReliabilityPoolEdgeHook(registry, openAIWSEdgeBackoffKey{2})
					if mode == "rotated" {
						req.Account = snapshotOpenAIInferenceAttemptAccount(req.Account)
						req.Account.Credentials["api_key"] = "new-synthetic"
						req.Headers.Set("Authorization", "Bearer new-synthetic")
						pool.fillService.accountRepo = openAIWSFillRepo{current: func(context.Context, int64) (*Account, error) {
							return snapshotOpenAIInferenceAttemptAccount(req.Account), nil
						}}
					} else {
						req.oauthReuseScope = hashOpenAIWSEdgeDialParts("other-scope")
					}
				}
				second, err := pool.Acquire(t.Context(), req)
				require.NoError(t, err)
				defer second.Release()
				require.False(t, second.Reused(), "the foreground dial still runs")
				synctest.Wait()
				if mode != "same" {
					require.NotEqual(t, first.conn.fillTarget, second.conn.fillTarget)
					require.EqualValues(t, 4, dials.Load(), "other scope can fill immediately")
					require.Contains(t, ap.rejectedFillUntil, key)
					return
				}
				require.EqualValues(t, 3, dials.Load(), "no fill before expiry")
				first.Release()
				second.Release()
				time.Sleep(time.Nanosecond)
				synctest.Wait()
				require.EqualValues(t, 3, dials.Load(), "no automatic fill without demand")
				third, err := pool.Acquire(t.Context(), req)
				require.NoError(t, err)
				defer third.Release()
				require.True(t, third.Reused())
				synctest.Wait()
				require.EqualValues(t, 4, dials.Load(), "fill resumes on a live checkout at expiry")
				require.Empty(t, ap.rejectedFillUntil)
				require.Len(t, ap.conns, 3)
				require.Zero(t, ap.creating)
				require.Nil(t, ap.fill)
			})
		})
	}
}

func TestOpenAIWSConnPoolFillRetryAfterRejectionGuards(t *testing.T) {
	for _, mode := range []string{"permission", "model", "unknown", "canceled", "timeout", "network_timeout", "redirect", "close", "clear", "later_deadline"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				pool, req, registry, key := newOpenAIWSFillFixture(t, 3, 3)
				defer pool.Close()
				ap := pool.getOrCreateAccountPool(req.Account.ID)
				started := time.Now()
				var dials atomic.Int32
				pool.clientDialer = &oauthReliabilityEdgePoolDialer{dial: func(ctx context.Context, _ http.Header) (openAIWSClientConn, int, http.Header, error) {
					if dials.Add(1) == 1 {
						return &openAIWSFakeConn{}, 101, nil, nil
					}
					rejection := &openAIWSHandshakeError{Body: []byte("<html>edge</html>"), Err: errors.New("rejected")}
					switch mode {
					case "permission":
						rejection.Body = []byte(`{"error":{"type":"permission_error"}}`)
					case "model":
						rejection.Body = []byte(`{"error":{"code":"model_not_found"}}`)
					case "unknown":
						rejection.Body = []byte("unknown")
					case "canceled":
						rejection.Err = context.Canceled
					case "timeout":
						rejection.Err = context.DeadlineExceeded
					case "network_timeout":
						rejection.Err = &net.DNSError{IsTimeout: true}
					case "redirect":
						rejection.authAttemptChanged = true
					case "close", "clear":
						// The upstream may return a real response after local cancellation.
						<-ctx.Done()
					case "later_deadline":
						ap.mu.Lock()
						ap.rejectedFillUntil = map[openAIWSEdgeBackoffKey]time.Time{key: started.Add(200 * time.Second)}
						ap.mu.Unlock()
					}
					return nil, 403, http.Header{"Cf-Mitigated": {"challenge"}, "Retry-After": {"90"}}, rejection
				}}
				lease, err := pool.Acquire(t.Context(), req)
				require.NoError(t, err)
				defer lease.Release()
				synctest.Wait()
				require.EqualValues(t, 2, dials.Load())
				switch mode {
				case "close":
					require.NotNil(t, ap.fill)
					pool.Close()
					lease.Release()
				case "clear":
					require.NotNil(t, ap.fill)
					pool.ClearAccount(req.Account.ID)
				}
				synctest.Wait()
				switch mode {
				case "later_deadline":
					require.Equal(t, started.Add(200*time.Second), ap.rejectedFillUntil[key])
				case "network_timeout", "redirect":
					require.Equal(t, started.Add(30*time.Second), ap.rejectedFillUntil[key])
				default:
					require.Empty(t, ap.rejectedFillUntil)
				}
				if mode == "close" || mode == "clear" {
					require.Empty(t, ap.conns)
					require.True(t, lease.conn.isClosed())
				}
				require.Empty(t, registry.entries)
				require.Zero(t, ap.creating)
				require.Nil(t, ap.fill)
			})
		})
	}
}
