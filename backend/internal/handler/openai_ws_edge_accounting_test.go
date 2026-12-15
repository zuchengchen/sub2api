//go:build unit

package handler

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	coderws "github.com/coder/websocket"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestOpenAIWSEdgeFailureAttribution(t *testing.T) {
	for _, tc := range []struct {
		reason         service.GatewayFailureReason
		status         int
		closeCode      coderws.StatusCode
		accountFailure bool
		errorType      string
	}{
		{"edge_forbidden", 403, coderws.StatusTryAgainLater, false, "upstream_error"},
		{"edge_forbidden", 503, coderws.StatusTryAgainLater, false, "upstream_error"},
		{"unknown_forbidden", 403, coderws.StatusTryAgainLater, false, "upstream_error"},
		{"account_forbidden", 403, coderws.StatusPolicyViolation, true, "authentication_error"},
		{"auth_failed", 401, coderws.StatusPolicyViolation, true, "authentication_error"},
	} {
		t.Run(string(tc.reason), func(t *testing.T) {
			f := &service.UpstreamFailoverError{StatusCode: tc.status, Reason: tc.reason, Scope: service.GatewayFailureScopeRequest, ResponseBody: []byte("private-body"), ClientMessage: "private-cause"}
			if tc.accountFailure {
				f.Scope = service.GatewayFailureScopeAccount
			}
			recorded := make(chan service.OpsStreamError, 1)
			router := gin.New()
			router.GET("/", func(c *gin.Context) {
				ws, err := coderws.Accept(c.Writer, c.Request, nil)
				if err != nil {
					t.Error(err)
					return
				}
				closeOpenAIWSFailoverExhausted(c, ws, f)
				event, _ := service.GetOpsStreamError(c)
				recorded <- event
			})
			srv := httptest.NewServer(router)
			defer srv.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			conn, _, err := coderws.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http"), nil)
			require.NoError(t, err)
			defer conn.CloseNow()
			_, _, err = conn.Read(ctx)
			var closed coderws.CloseError
			require.ErrorAs(t, err, &closed)
			require.Equal(t, tc.closeCode, closed.Code)
			require.NotContains(t, closed.Reason, "private")
			require.Equal(t, tc.accountFailure, f.ShouldReportAccountScheduleFailure())
			require.Equal(t, tc.accountFailure, shouldReportOpenAIWSProxyAccountFailure(f))
			if !tc.accountFailure {
				require.Contains(t, closed.Reason, "retry")
				require.NotContains(t, closed.Reason, "authentication")
			}
			select {
			case e := <-recorded:
				require.Equal(t, tc.status, e.IntendedStatus)
				require.True(t, e.CountTowardsSLA)
				require.Equal(t, tc.errorType, e.ErrType)
				require.Equal(t, string(tc.reason), e.Code)
				require.Equal(t, closed.Reason, e.Message)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
		})
	}
}

func TestOpenAIOverloadDoesNotPenalizeAccount(t *testing.T) {
	capacity := &service.UpstreamFailoverError{
		StatusCode: http.StatusServiceUnavailable, RequestScopedTransient: true,
		ResponseBody: []byte(`{"error":{"code":"server_is_overloaded","message":"Our servers are currently overloaded."}}`),
	}
	require.True(t, capacity.IsOpenAICapacityShed())
	require.False(t, capacity.ShouldReportAccountScheduleFailure())
	require.False(t, shouldReportOpenAIWSProxyAccountFailure(capacity))
	require.True(t, (&service.UpstreamFailoverError{StatusCode: 503}).ShouldReportAccountScheduleFailure())
}

func TestOpenAIOverloadWaitBudget(t *testing.T) {
	ctx := t.Context()
	f := &service.UpstreamFailoverError{
		StatusCode: 503, RequestScopedTransient: true, RetryableOnSameAccount: true,
		ResponseBody:          []byte(`{"error":{"code":"server_is_overloaded","message":"Our servers are currently overloaded."}}`),
		SameAccountRetryDelay: 8 * time.Second, UpstreamRetryAfter: 315 * time.Second,
	}
	var budget openAIOverloadWaitBudget
	require.False(t, budget.reserve(ctx, f, 1), "do not shorten provider hints in pool mode")
	f.UpstreamRetryAfter = 8 * time.Second
	short, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	require.False(t, budget.reserve(short, f, 1))
	f.SameAccountRetryDeadline = time.Now().Add(time.Second)
	require.False(t, budget.reserve(ctx, f, 1))
	f.SameAccountRetryDeadline = time.Time{}
	require.True(t, budget.reserve(ctx, f, 1))
	f.UpstreamRetryAfter, f.SameAccountRetryDelay = time.Millisecond, time.Millisecond
	require.False(t, budget.reserve(ctx, f, 1), "a new selection does not reset total delay")
	budget = openAIOverloadWaitBudget{}
	cancel()
	require.False(t, budget.reserve(short, f, 1))
	require.True(t, budget.reserve(ctx, f, 1))
	require.True(t, budget.reserve(ctx, f, 2))
	require.False(t, budget.reserve(ctx, f, 1), "bound rapid retries even across accounts")
	f.RequestScopedTransient = false
	require.False(t, budget.reserve(ctx, f, 1), "a change in failure type cannot reset this turn")
	budget.NewTurn()
	require.True(t, budget.reserve(ctx, f, 1), "a new turn has an independent budget")
}

// A local skip has no upstream handshake status. Unverified clients must get
// only a 1013 close, never a retry frame or an invented account denial.
func TestOpenAIWSEdgeLocalClose(t *testing.T) {
	for _, cause := range []string{service.OpenAIWSEdgeCooldown, service.OpenAIWSEdgeProbePending, service.OpenAIWSEdgeConfirmationTimeout, service.OpenAIWSEdgeConfirmationPending} {
		t.Run(cause, func(t *testing.T) {
			f := &service.UpstreamFailoverError{StatusCode: 503, Reason: service.OpenAIWSEdgeForbiddenReason, Scope: service.GatewayFailureScopeRequest, WSRecovery: &service.OpenAIWSRecoveryDetail{Cause: cause}}
			recorded := make(chan service.OpsStreamError, 1)
			router := gin.New()
			router.GET("/", func(c *gin.Context) {
				ws, err := coderws.Accept(c.Writer, c.Request, nil)
				if err != nil {
					t.Error(err)
					return
				}
				closeOpenAIWSFailoverExhausted(c, ws, f)
				event, _ := service.GetOpsStreamError(c)
				recorded <- event
			})
			srv := httptest.NewServer(router)
			defer srv.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			conn, _, err := coderws.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http"), nil)
			require.NoError(t, err)
			defer conn.CloseNow()
			_, _, err = conn.Read(ctx)
			var closed coderws.CloseError
			require.ErrorAs(t, err, &closed)
			require.Equal(t, coderws.StatusTryAgainLater, closed.Code)
			require.Contains(t, closed.Reason, "retry")
			require.NotContains(t, closed.Reason, "rejected")
			require.NotContains(t, closed.Reason, "seconds")
			require.False(t, f.ShouldReportAccountScheduleFailure())
			select {
			case e := <-recorded:
				require.Equal(t, 503, e.IntendedStatus)
				require.Equal(t, cause, e.Code)
				require.Equal(t, closed.Reason, e.Message)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
		})
	}
}

func TestOpenAIWSEdgeAuditContinuationAcrossRetries(t *testing.T) {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	service.SetOpenAIClientTransport(c, service.OpenAIClientTransportWS)
	service.BeginOpsStreamTurn(c, 1)
	var turns openAIWSAuditTurns
	turns.resume()
	service.MarkOpsStreamFailure(c, "upstream_error", "server_is_overloaded", "overloaded", 503)
	turns.begin(c, 2)
	turns.resume()
	turns.begin(c, 1)
	require.Equal(t, 2, c.GetInt(service.OpsStreamTurnKey))
	service.MarkOpsStreamFailure(c, "upstream_error", "upstream_timeout", "timeout", 504)
	turns.begin(c, 2)
	turns.begin(c, 2)
	service.MarkOpsStreamFailure(c, "upstream_error", "upstream_reset", "reset", 502)
	events := service.GetOpsStreamErrors(c)
	require.Len(t, events, 3)
	for i, e := range events {
		require.Equal(t, i+1, e.Turn)
	}
}

func TestOpenAIWSEdgeRejectedFrameDoesNotAdvanceActiveTurn(t *testing.T) {
	c, _ := newOpenAIResponsesFailoverTestContext(t, t.Context())
	service.SetOpenAIClientTransport(c, service.OpenAIClientTransportWS)
	service.BeginOpsStreamTurn(c, 1)
	var turns openAIWSAuditTurns
	turns.resume()
	turns.begin(c, 2)
	turns.resume()
	require.Equal(t, 2, turns.frame(c, 1))
	require.Equal(t, 3, turns.frame(c, 2))
	service.SetOpsUpstreamError(c, 503, "overload", "")
	key := &service.APIKey{Group: &service.Group{Platform: service.PlatformOpenAI}}
	err := rejectOpenAIGroupClaudeWS(c, nil, key, turns.frame(c, 2), []string{"anthropic/claude-opus-5.5"})
	require.Error(t, err)
	require.Equal(t, 2, c.GetInt(service.OpsStreamTurnKey))
	service.MarkOpsStreamFailure(c, "upstream_error", "server_is_overloaded", "overload", 503)
	events := service.GetOpsStreamErrors(c)
	require.Len(t, events, 2)
	require.Equal(t, 3, events[0].Turn)
	require.True(t, events[0].RequestScoped)
	require.Equal(t, 2, events[1].Turn)
	require.Equal(t, 503, events[1].UpstreamStatus)
}
