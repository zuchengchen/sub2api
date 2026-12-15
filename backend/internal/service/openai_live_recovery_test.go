//go:build unit

package service

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type liveRecoveryHTTP struct {
	status                int
	body, delay, location string
	calls                 int
}

func (u *liveRecoveryHTTP) Do(r *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
	u.calls++
	if _, err := io.Copy(io.Discard, r.Body); err != nil {
		return nil, err
	}
	header := make(http.Header)
	if u.delay != "" {
		header.Set("Retry-After", u.delay)
	}
	if u.location != "" {
		header.Set("Location", u.location)
	}
	return &http.Response{StatusCode: u.status, Header: header, Body: io.NopCloser(strings.NewReader(u.body))}, nil
}
func (u *liveRecoveryHTTP) DoWithTLS(r *http.Request, p string, id int64, n int, _ *tlsfingerprint.Profile) (*http.Response, error) {
	return u.Do(r, p, id, n)
}

type liveRecoveryScheduler struct {
	liveRouteScheduler
	picked int
}

func (s *liveRecoveryScheduler) Select(ctx context.Context, req OpenAIAccountScheduleRequest) (*AccountSelectionResult, OpenAIAccountScheduleDecision, error) {
	selected, decision, err := s.liveRouteScheduler.Select(ctx, req)
	if selected != nil {
		account := *s.account
		account.ID += int64(s.picked)
		s.picked++
		selected.Account = &account
	}
	return selected, decision, err
}

func TestLiveCreateOverloadBudgetReleasesEveryLease(t *testing.T) {
	t.Cleanup(resetOpenAIAdvancedSchedulerSettingCacheForTest)
	const shed = `{"error":{"code":"server_is_overloaded","message":"Our servers are currently overloaded."}}`
	for _, tc := range []struct {
		name                  string
		status                int
		body, delay, location string
		queue                 bool
		expected              int
	}{
		{"temporary", 429, `{"error":{"message":"slow down"}}`, "", "", false, 3},
		{"sustained", 503, shed, "", "", false, 3},
		{"provider delay", 429, `{"error":{"message":"slow down"}}`, "60", "", false, 1},
		{"overload delay", 503, shed, "31", "", false, 1},
		{"existing call", 503, shed, "", "/realtime/calls/already-created", false, 1},
		{"admission", 503, shed, "", "", true, 0},
		{"unrelated invalid session", 400, `{"error":{"message":"invalid session"}}`, "", "", false, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, _ := liveTransportTestService(t, false)
			account := svc.accountRepo.(*liveTestAccountRepo).account
			store := &liveRouteStore{liveTestStore: &liveTestStore{}, observerDone: make(chan struct{})}
			scheduler := &liveRecoveryScheduler{liveRouteScheduler: liveRouteScheduler{account: account}}
			httpStub := &liveRecoveryHTTP{status: tc.status, body: tc.body, delay: tc.delay, location: tc.location}
			leases := &liveTestConcurrencyCache{}
			svc.cache = store
			svc.httpUpstream = httpStub
			svc.openaiScheduler = scheduler
			svc.rateLimitService = newOpenAIAdvancedSchedulerRateLimitService("true")
			svc.concurrencyService = NewConcurrencyService(leases)
			svc.liveAttestation = liveAttestationStub{header: "synthetic"}
			req := &LiveCallRequest{SDP: "v=offer", Session: []byte(`{"model":"gpt-6-astra"}`)}
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequestWithContext(ctx, "POST", "/v1/live", nil)
			seen := 0
			created, err := svc.CreateLiveCallWithAdmission(ctx, req, LiveCallIdentity{UserID: 12, APIKeyID: 13}, 1, LiveCreateAdmission{Ops: c, Allow: func(target string) bool {
				require.Equal(t, "gpt-6.3-astra", target)
				require.Equal(t, int(scheduler.released.Load()), leases.releases)
				require.Equal(t, httpStub.calls, leases.releases)
				return !tc.queue
			}, Observe: func(target string, _ *Account, overloaded, success bool) {
				require.False(t, success)
				require.Equal(t, tc.status == 503, overloaded)
				seen++
			}})
			require.Nil(t, created)
			if tc.queue {
				require.ErrorIs(t, err, ErrLiveOverloadQueue)
			} else {
				var f *UpstreamFailoverError
				require.ErrorAs(t, err, &f)
				require.Equal(t, tc.status, f.StatusCode)
				if tc.delay != "" {
					require.GreaterOrEqual(t, f.UpstreamRetryAfter, 31*time.Second)
				}
			}
			require.Equal(t, tc.expected, httpStub.calls)
			require.Equal(t, tc.expected, scheduler.picked)
			require.Equal(t, tc.expected, int(scheduler.released.Load()))
			require.Equal(t, tc.expected, leases.releases)
			require.Equal(t, tc.expected, seen)
			require.Equal(t, tc.expected, OpenAIAttemptEvents(c))
			require.Nil(t, store.record)
		})
	}
}
