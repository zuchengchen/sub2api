package service

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestOpenAIWSSessionRecoveryForegroundDeadline(t *testing.T) {
	for _, tc := range []struct {
		name         string
		advice, wait time.Duration
	}{
		{"none", 0, 5 * time.Minute},
		{"short", time.Minute, 5 * time.Minute},
		{"long", 7 * time.Minute, 7 * time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := &OpenAIGatewayService{cfg: &config.Config{}}
			svc.cfg.Gateway.OpenAIWS.SessionDisableEnabled = true
			scope := openAIWSSessionScope{AccountID: 1, Session: "isolated"}
			now := time.Now()
			deadline := now.Add(tc.wait)
			svc.markOpenAIWSSessionFailure(scope, 0, "read_event", now, now.Add(tc.advice))
			// A concurrent failure cannot extend the original deadline.
			svc.markOpenAIWSSessionFailure(scope, 0, "dial_failed", now.Add(time.Second), now.Add(time.Hour))
			c, _ := httpBridgeContext("isolated")
			_, reason := svc.beginOpenAIWSSessionRequest(t.Context(), c, scope, nil, deadline.Add(-time.Nanosecond))
			require.Equal(t, "read_event", reason)
			_, reason = svc.beginOpenAIWSSessionRequest(t.Context(), c, scope, nil, deadline)
			require.Equal(t, "read_event", reason, "same request remains on HTTP")
			for _, raw := range []string{`{"generate":false}`, `{"background":true}`} {
				other, _ := httpBridgeContext("isolated")
				_, reason = svc.beginOpenAIWSSessionRequest(t.Context(), other, scope, []byte(raw), deadline)
				require.Equal(t, "read_event", reason)
			}
			next, _ := httpBridgeContext("isolated")
			ctx, reason := svc.beginOpenAIWSSessionRequest(t.Context(), next, scope, []byte(`{"input":[]}`), deadline)
			require.Empty(t, reason)
			generation := openAIWSSessionGeneration(ctx)
			require.NotZero(t, generation)
			require.False(t, svc.beginOpenAIWSSessionPrewarm(scope))
			svc.markOpenAIWSSessionFailure(scope, 0, "payload_too_large", deadline, time.Time{})
			require.Empty(t, svc.openAIWSSessionDisabledReason(scope), "an old prewarm cannot restart fallback")
			svc.markOpenAIWSSessionFailure(scope, generation, "payload_too_large", deadline, time.Time{})
			require.Equal(t, "payload_too_large", svc.openAIWSSessionDisabledReason(scope))
			svc.markOpenAIWSSessionFailure(scope, 0, "upgrade_required", deadline, time.Time{})
			svc.markOpenAIWSSessionFailure(scope, generation, "read_event", deadline, time.Time{})
			later, _ := httpBridgeContext("isolated")
			_, reason = svc.beginOpenAIWSSessionRequest(t.Context(), later, scope, nil, deadline.Add(time.Hour))
			require.Equal(t, "upgrade_required", reason, "a late 426 wins for the session")
		})
	}
}

func TestOpenAIWSSessionRecoveryConcurrentGeneration(t *testing.T) {
	svc := &OpenAIGatewayService{cfg: &config.Config{}}
	svc.cfg.Gateway.OpenAIWS.SessionDisableEnabled = true
	scope := openAIWSSessionScope{AccountID: 1, Session: "concurrent"}
	now := time.Now()
	before, _ := httpBridgeContext("concurrent")
	_, reason := svc.beginOpenAIWSSessionRequest(t.Context(), before, scope, nil, now)
	require.Empty(t, reason)
	svc.markOpenAIWSSessionFailure(scope, 0, "dial_failed", now, time.Time{})
	const n = 32
	epochs := make([]uint64, n)
	reasons := make([]string, n)
	var workers sync.WaitGroup
	for i := range n {
		c, _ := httpBridgeContext("concurrent")
		workers.Go(func() {
			ctx, r := svc.beginOpenAIWSSessionRequest(t.Context(), c, scope, nil, now.Add(5*time.Minute))
			epochs[i], reasons[i] = openAIWSSessionGeneration(ctx), r
		})
	}
	workers.Wait()
	require.NotZero(t, epochs[0])
	for i := range n {
		require.Equal(t, epochs[0], epochs[i])
		require.Empty(t, reasons[i])
	}
	_, reason = svc.beginOpenAIWSSessionRequest(t.Context(), before, scope, nil, now.Add(6*time.Minute))
	require.Equal(t, "stale_generation", reason)
}

func TestOpenAIWSSessionRecoveryRetryAdvice(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	for _, value := range []string{"420", " 420 ", now.Add(7 * time.Minute).Format(http.TimeFormat)} {
		require.Equal(t, now.Add(7*time.Minute), openAIWSRetryDeadline(value, now))
	}
	for _, bad := range []string{"", "0.5", "-10", "+10", "123456789012345678901234567890"} {
		require.True(t, openAIWSRetryDeadline(bad, now).IsZero())
	}
	for _, event := range []string{`{"headers":{"Retry-After":"420"}}`, `{"error":{"headers":{"retry-after":420}}}`, `{"response":{"error":{"headers":{"retry-after":"420"}}}}`} {
		before := time.Now()
		err := wrapOpenAIWSEventFallback("error_event", errors.New("transient"), []byte(event))
		deadline := openAIWSFallbackRetryAt(err)
		require.False(t, deadline.Before(before.Add(7*time.Minute)))
		require.False(t, deadline.After(time.Now().Add(7*time.Minute)))
		require.Equal(t, deadline, openAIWSFallbackRetryAt(err))
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.False(t, openAIWSWaitForFallback(ctx, nil, now, time.Minute, now.Add(time.Minute)))
}

func TestOpenAIWSSessionRecoveryNewConnectionAndFullToolHistory(t *testing.T) {
	frames := make(chan []byte, 8)
	var dials atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := (&websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		dial := dials.Add(1)
		for {
			_, frame, err := conn.ReadMessage()
			if err != nil {
				return
			}
			frames <- frame
			response := autoContinuationEvent("resp_tool", autoContinuationCall)
			if dial > 1 {
				response = autoContinuationEvent("resp_done", autoContinuationAnswer)
			}
			if conn.WriteMessage(websocket.TextMessage, response) != nil {
				return
			}
		}
	}))
	defer server.Close()
	svc, account, httpUpstream := httpBridgeFixture(t, server.URL)
	defer svc.openaiWSPool.Close()
	old, _ := httpBridgeContext("history")
	_, err := svc.Forward(t.Context(), old, account, autoContinuationBody(false))
	require.NoError(t, err)
	require.Len(t, frames, 1)
	<-frames
	scope := resolveOpenAIWSSessionScope(old, account, nil)
	require.False(t, scope.Ephemeral)
	svc.markOpenAIWSSessionFailure(scope, 0, "read_event", time.Now().Add(-6*time.Minute), time.Time{})
	svc.cfg.Gateway.OpenAIWS.PrewarmGenerateEnabled = true
	next, _ := httpBridgeContext("history")
	full := autoContinuationBody(false, autoContinuationCall, autoContinuationTool)
	_, err = svc.Forward(t.Context(), next, account, full)
	require.NoError(t, err)
	require.Empty(t, httpUpstream.bodies)
	require.Equal(t, int32(2), dials.Load())
	require.Len(t, frames, 1, "no repeated prewarm")
	frame := <-frames
	require.False(t, gjson.GetBytes(frame, "previous_response_id").Exists())
	require.JSONEq(t, gjson.GetBytes(full, "input").Raw, gjson.GetBytes(frame, "input").Raw)
}

func TestOpenAIWSSessionRecoveryRetryAfterExceedsBudget(t *testing.T) {
	var dials atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		dials.Add(1)
		w.Header().Set("Retry-After", "480")
		http.Error(w, "temporarily unavailable", http.StatusServiceUnavailable)
	}))
	defer server.Close()
	svc, account, httpUpstream := httpBridgeFixture(t, server.URL)
	svc.cfg.Gateway.OpenAIWS.RetryTotalBudgetMS = 500
	c, rec := httpBridgeContext("advice")
	before := time.Now()
	_, err := svc.Forward(t.Context(), c, account, autoContinuationBody(false))
	require.Error(t, err)
	require.Equal(t, int32(1), dials.Load())
	require.Empty(t, httpUpstream.bodies)
	require.Equal(t, http.StatusServiceUnavailable, rec.Code)
	require.NotEmpty(t, rec.Header().Get("Retry-After"))
	scope := resolveOpenAIWSSessionScope(c, account, nil)
	follow, _ := httpBridgeContext("advice")
	_, disabled := svc.beginOpenAIWSSessionRequest(t.Context(), follow, scope, nil, before.Add(7*time.Minute))
	require.Equal(t, "upstream_5xx", disabled)
}
