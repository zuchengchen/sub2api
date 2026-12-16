//go:build unit

package service

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestLiveCreateFailoverRequiresSafeEvidence(t *testing.T) {
	t.Cleanup(resetOpenAIAdvancedSchedulerSettingCacheForTest)
	const location = "/backend-api/codex/realtime/calls/rtc_synthetic"
	for _, tc := range []struct {
		name            string
		status          int
		location, reply string
		readErr         bool
		transportErr    error
	}{
		{name: "429 body reset", status: 429, readErr: true},
		{name: "429 oversized", status: 429, reply: strings.Repeat("x", liveUpstreamBodyLimit+1)},
		{name: "created SDP truncated", status: 201, location: location, reply: "v=0", readErr: true},
		{name: "created SDP too large", status: 201, location: location, reply: strings.Repeat("x", liveUpstreamBodyLimit+1)},
		{name: "created empty SDP", status: 201, location: location},
		{name: "missing location", status: 200, reply: "v=0"},
		{name: "malformed location", status: 201, location: "/%", reply: "v=0"},
		{name: "collection location", status: 201, location: "/backend-api/codex/realtime/calls/", reply: "v=0"},
		{name: "error with raw answer", status: 503, reply: "v=0\r\n"},
		{name: "error with usage", status: 503, reply: `{"response":{"usage":{"input_tokens":1}}}`},
		{name: "connection lost after posting", transportErr: io.ErrUnexpectedEOF},
		{name: "reset while reading", transportErr: &net.OpError{Op: "read", Net: "tcp", Err: errors.New("reset")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, _ := liveTransportTestService(t, false)
			account := svc.accountRepo.(*liveTestAccountRepo).account
			store := &liveRouteStore{liveTestStore: &liveTestStore{}, observerDone: make(chan struct{})}
			scheduler := &liveRecoveryScheduler{liveRouteScheduler: liveRouteScheduler{account: account}}
			leases := &liveTestConcurrencyCache{}
			svc.cache, svc.openaiScheduler = store, scheduler
			svc.rateLimitService = newOpenAIAdvancedSchedulerRateLimitService("true")
			svc.concurrencyService = NewConcurrencyService(leases)
			svc.liveAttestation = liveAttestationStub{header: "synthetic"}
			calls := 0
			svc.httpUpstream = &openAIRecoveryUpstream{do: func(req *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
				calls++
				_, err := io.Copy(io.Discard, req.Body)
				require.NoError(t, err)
				_ = req.Body.Close()
				if tc.transportErr != nil {
					return nil, tc.transportErr
				}
				headers := make(http.Header)
				if tc.status == 429 {
					headers.Set("Retry-After", "60")
				}
				if tc.location != "" {
					headers.Set("Location", tc.location)
				}
				var body io.Reader = strings.NewReader(tc.reply)
				if tc.readErr {
					body = io.MultiReader(body, iotest.ErrReader(io.ErrUnexpectedEOF))
				}
				return &http.Response{StatusCode: tc.status, Header: headers, Body: io.NopCloser(body)}, nil
			}}
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/live", nil)
			request := &LiveCallRequest{SDP: "v=offer", Session: []byte(`{"model":"gpt-live-test"}`)}
			created, err := svc.CreateLiveCallWithAdmission(ctx, request, LiveCallIdentity{UserID: 12, APIKeyID: 13}, 1, LiveCreateAdmission{Ops: c})
			require.Nil(t, created)
			var failure *UpstreamFailoverError
			require.ErrorAs(t, err, &failure)
			require.Equal(t, tc.status, failure.StatusCode)
			require.False(t, failure.ShouldRetryNextAccount())
			require.False(t, failure.RetryableOnSameAccount)
			if tc.status == 429 {
				require.Equal(t, time.Minute, failure.UpstreamRetryAfter)
			}
			require.Equal(t, 1, calls)
			require.Equal(t, 1, scheduler.picked)
			require.Equal(t, 1, int(scheduler.released.Load()))
			require.Equal(t, 1, leases.releases)
			require.Nil(t, store.record)
			events := c.MustGet(OpsUpstreamErrorsKey).([]*OpsUpstreamErrorEvent)
			require.Len(t, events, 1)
			require.Equal(t, tc.status, events[0].UpstreamStatusCode)
			require.Equal(t, "live_create", events[0].Stage)
			require.Empty(t, events[0].UpstreamResponseBody)
			require.Nil(t, events[0].Billing)
		})
	}
}

func TestLiveCreateFailoverDialFailureRemainsRetryable(t *testing.T) {
	svc, _ := liveTransportTestService(t, false)
	account := svc.accountRepo.(*liveTestAccountRepo).account
	for _, failure := range []error{
		&net.OpError{Op: "dial", Net: "tcp", Err: errors.New("unreachable")},
		&net.DNSError{IsNotFound: true},
	} {
		svc.httpUpstream = &openAIRecoveryUpstream{do: func(req *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
			_ = req.Body.Close()
			return nil, failure
		}}
		created, err := svc.createUpstreamLiveCall(t.Context(), account, &LiveCallRequest{SDP: "v=offer", Session: []byte(`{}`)}, "synthetic")
		require.Nil(t, created)
		require.ErrorIs(t, err, failure)
		require.True(t, svc.shouldFailoverLiveCreateError(account, err))
	}
}

// A read failure on the 401 preview must survive a subsequent clean EOF.
type liveCreateOnceFailReader struct{ failed bool }

func (r *liveCreateOnceFailReader) Read([]byte) (int, error) {
	if r.failed {
		return 0, io.EOF
	}
	r.failed = true
	return 0, io.ErrUnexpectedEOF
}

func TestLiveCreate401RetryRequiresUnexecutedCall(t *testing.T) {
	const location = "/backend-api/codex/realtime/calls/rtc_synthetic"
	for _, tc := range []struct {
		name              string
		stopAt            int
		location, body    string
		truncated, expire bool
	}{
		{name: "ordinary 401 reload then refresh"},
		{name: "location", stopAt: 1, location: location},
		{name: "issued call", stopAt: 1, body: `{"call_id":"rtc_synthetic"}`},
		{name: "answer after reload", stopAt: 2, body: `{"sdp":"v=answer"}`},
		{name: "usage", stopAt: 1, body: `{"usage":{"input_tokens":1}}`},
		{name: "read failure", stopAt: 1, truncated: true},
		{name: "expired after initial rejection", stopAt: 1, expire: true},
		{name: "expired after reload", stopAt: 2, expire: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			account, repo, executor, provider := newOpenAIRecoveryFixture()
			svc, _ := liveTransportTestService(t, false)
			svc.accountRepo, svc.openAITokenProvider = repo, provider
			var budget OpenAIRecoveryBudget
			ctx := budget.Bind(t.Context())
			var attempts []int
			svc.httpUpstream = &openAIRecoveryUpstream{do: func(req *http.Request, _ string, id int64, _ int) (*http.Response, error) {
				require.Equal(t, account.ID, id)
				attempts = append(attempts, OpenAIRecoveryAttempt(req.Context()))
				_ = req.Body.Close()
				if len(attempts) == 3 {
					return &http.Response{StatusCode: 201, Header: http.Header{"Location": {location}}, Body: io.NopCloser(strings.NewReader("v=0\r\n"))}, nil
				}
				headers := make(http.Header)
				var reader io.Reader = strings.NewReader(`{"error":"unauthorized"}`)
				if len(attempts) == tc.stopAt {
					if tc.expire {
						require.True(t, budget.reserveAt(ctx, &UpstreamFailoverError{StatusCode: 429}, 0, time.Now().Add(-openAIRecoveryWindow)))
					}
					if tc.location != "" {
						headers.Set("Location", tc.location)
					}
					if tc.body != "" {
						reader = strings.NewReader(tc.body)
					}
					if tc.truncated {
						reader = io.MultiReader(reader, &liveCreateOnceFailReader{})
					}
				}
				return &http.Response{StatusCode: 401, Header: headers, Body: io.NopCloser(reader)}, nil
			}}
			request := &LiveCallRequest{SDP: "v=offer", Session: []byte(`{}`)}
			created, err := svc.createUpstreamLiveCall(ctx, account, request, "synthetic")
			require.Equal(t, 1, OpenAIRecoveryAttempt(ctx))
			if tc.stopAt == 0 {
				require.NoError(t, err)
				require.Equal(t, "rtc_synthetic", created.CallID)
				require.Equal(t, []int{1, 1, 1}, attempts)
				require.Equal(t, int32(1), executor.calls.Load())
				return
			}
			require.Nil(t, created)
			var failure *UpstreamFailoverError
			require.ErrorAs(t, err, &failure)
			require.False(t, failure.ShouldRetryNextAccount())
			require.Equal(t, tc.expire, failure.RecoveryDenied)
			require.Len(t, attempts, tc.stopAt)
			if !tc.expire {
				require.Equal(t, http.StatusUnauthorized, failure.StatusCode)
				require.Zero(t, executor.calls.Load())
			}
		})
	}
}
