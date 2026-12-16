package handler

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestUsageUnrestrictedIncludesWeeklyWindowStart(t *testing.T) {
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodGet, "/v1/usage", nil)

	weeklyWindowStart := time.Date(2026, time.July, 13, 0, 30, 0, 0, time.FixedZone("UTC+8", 8*60*60))
	c.Set(string(middleware.ContextKeySubscription), &service.UserSubscription{
		WeeklyWindowStart: &weeklyWindowStart,
	})

	handler := &GatewayHandler{}
	handler.usageUnrestricted(
		c,
		context.Background(),
		&service.APIKey{Group: &service.Group{
			Name:             "Weekly plan",
			SubscriptionType: service.SubscriptionTypeSubscription,
		}},
		middleware.AuthSubject{},
		nil,
		nil,
		nil,
	)

	require.Equal(t, http.StatusOK, recorder.Code)
	var response struct {
		Subscription struct {
			WeeklyWindowStart *time.Time `json:"weekly_window_start"`
		} `json:"subscription"`
	}
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &response))
	require.NotNil(t, response.Subscription.WeeklyWindowStart)
	require.True(t, weeklyWindowStart.Equal(*response.Subscription.WeeklyWindowStart))
}

type usageBalanceRepo struct {
	service.UserRepository
	err error
}

func (r usageBalanceRepo) UsageBalance(context.Context, int64) (float64, error) { return 3.75, r.err }
func TestUsageBalanceLookup(t *testing.T) {
	for _, tc := range []struct {
		name   string
		err    error
		status int
		cancel bool
	}{
		{"fresh balance", nil, 200, false}, {"timeout", context.DeadlineExceeded, 503, false}, {"missing", service.ErrUserNotFound, 401, false}, {"unknown", errors.New("sensitive database details"), 500, false}, {"client canceled", context.Canceled, 499, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if tc.cancel {
				cancel()
			}
			c.Request = httptest.NewRequestWithContext(ctx, "GET", "/v1/usage", nil)
			h := GatewayHandler{userService: service.NewUserService(usageBalanceRepo{err: tc.err}, nil, nil, nil)}
			h.usageUnrestricted(c, ctx, &service.APIKey{}, middleware.AuthSubject{UserID: 123}, nil, nil, nil)
			require.Equal(t, tc.status, c.Writer.Status())
			require.NotContains(t, rec.Body.String(), "sensitive")
			if tc.status == 200 {
				require.Contains(t, rec.Body.String(), `"balance":3.75`)
			} else {
				require.NotContains(t, rec.Body.String(), "3.75")
			}
		})
	}
}

func TestUsageBalanceLookupDeadlineSource(t *testing.T) {
	for _, tc := range []struct {
		name, cause string
		expired     bool
		status      int
	}{
		{"request deadline", "request_timeout", true, http.StatusGatewayTimeout},
		{"query canceled", "query_canceled", false, http.StatusServiceUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			if tc.expired {
				var cancel context.CancelFunc
				ctx, cancel = context.WithDeadline(ctx, time.Unix(1, 0))
				defer cancel()
				require.ErrorIs(t, ctx.Err(), context.DeadlineExceeded)
			} else {
				require.NoError(t, ctx.Err())
			}
			// The repository reports the same cancellation in both cases.
			// Only the original HTTP context identifies a caller deadline.
			failure := errors.Join(errors.New("private query diagnostics"), context.Canceled)
			code, cause := usageBalanceFailure(ctx, failure)
			require.Equal(t, tc.cause, cause)
			require.Equal(t, tc.status, code)
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequestWithContext(ctx, http.MethodGet, "/v1/usage", nil)
			c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: 123})
			c.Set(string(middleware.ContextKeyAPIKey), &service.APIKey{ID: 42, UserID: 123})
			h := GatewayHandler{userService: service.NewUserService(usageBalanceRepo{err: failure}, nil, nil, nil)}
			h.Usage(c)
			require.Equal(t, tc.status, rec.Code)
			require.JSONEq(t, `{"type":"error","error":{"type":"api_error","message":"Failed to get user balance"}}`, rec.Body.String())
		})
	}
}
