//go:build unit

package handler

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func pressureAccount(id int64, key string) *service.Account {
	return &service.Account{ID: id, Platform: service.PlatformOpenAI, Type: service.AccountTypeAPIKey, Credentials: map[string]any{"api_key": key}}
}
func TestOpenAIOverloadFairness(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := &openAIOverloadGate{}
		a, b := pressureAccount(1, "synthetic-one"), pressureAccount(2, "synthetic-two")
		hot := overloadRoute{37, "gpt-a", "chat"}
		for range 6 {
			g.observe(hot, a, true, false)
		}
		g.observe(hot, pressureAccount(3, "synthetic-one"), true, false)
		require.True(t, g.lanes[hot].until.IsZero(), "duplicate credential rows are a single failure domain")
		time.Sleep(6 * time.Second)
		for _, account := range []*service.Account{a, b, a, b} {
			g.observe(hot, account, true, false)
		}
		require.True(t, g.lanes[hot].until.After(time.Now()))
		for _, target := range []overloadRoute{{87, "gpt-a", "chat"}, {37, "gpt-b", "chat"}, {37, "gpt-a", "responses_ws"}} {
			released, ok := g.wait(t.Context(), target, 1, &openAIOverloadWaitBudget{}, func() { t.Fatal("unrelated traffic delayed") })
			require.True(t, ok)
			require.False(t, released)
		}
		type grant struct {
			user, key int64
			ok        bool
		}
		ch := make(chan grant, 8)
		releases := make(chan int64, 8)
		start := time.Now()
		launch := func(ctx context.Context, user, key int64) {
			go func() {
				_, ok := g.wait(ctx, hot, user, &openAIOverloadWaitBudget{}, func() { releases <- key })
				ch <- grant{user, key, ok}
			}()
			require.Equal(t, key, <-releases)
			synctest.Wait()
		}
		launch(t.Context(), 1, 11)
		launch(t.Context(), 1, 12)
		launch(t.Context(), 1, 13)
		launch(t.Context(), 2, 21)
		launch(t.Context(), 2, 22)
		cancelCtx, cancel := context.WithCancel(t.Context())
		launch(cancelCtx, 3, 31)
		cancel()
		require.Equal(t, grant{3, 31, false}, <-ch)
		for i, want := range []grant{{1, 11, true}, {2, 21, true}, {1, 12, true}, {2, 22, true}, {1, 13, true}} {
			require.Equal(t, want, <-ch)
			require.Equal(t, time.Duration(i+1)*overloadProbeInterval, time.Since(start))
		}
		synctest.Wait()
		require.Zero(t, g.lanes[hot].count)
		launch(t.Context(), 4, 41)
		g.observe(hot, a, false, true)
		require.Empty(t, ch)
		g.observe(hot, b, false, true)
		require.Equal(t, grant{4, 41, true}, <-ch)
		require.NotContains(t, g.lanes, hot)
		for range 100 {
			released, ok := g.wait(t.Context(), hot, 1, &openAIOverloadWaitBudget{}, nil)
			require.True(t, ok)
			require.False(t, released)
		}
	})
}
func TestOpenAIOverloadFairnessTimeoutAndCleanup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := &openAIOverloadGate{}
		a, b := pressureAccount(1, "synthetic-one"), pressureAccount(2, "synthetic-two")
		hot := overloadRoute{37, "gpt-a", "chat"}
		for _, account := range []*service.Account{a, b, a, b} {
			g.observe(hot, account, true, false)
		}
		budget := &openAIOverloadWaitBudget{}
		budget.ChargeQueue(1950 * time.Millisecond)
		start := time.Now()
		releases := 0
		released, ok := g.wait(t.Context(), hot, 1, budget, func() { releases++ })
		require.True(t, released)
		require.False(t, ok)
		require.Equal(t, 1, releases)
		require.Equal(t, 50*time.Millisecond, time.Since(start))
		require.Zero(t, budget.QueueAllowance(time.Now()))
		require.Zero(t, g.lanes[hot].count)
		time.Sleep(overloadSampleWindow)
		released, ok = g.wait(t.Context(), hot, 1, budget, nil)
		require.True(t, ok)
		require.False(t, released)
	})
}

func TestOpenAIOverloadFairnessLocalDenialDoesNotPenalizeNewAccount(t *testing.T) {
	var gate openAIOverloadGate
	f := &service.UpstreamFailoverError{RequestScopedTransient: true, StatusCode: 503, RecoveryDenied: true}
	require.False(t, f.ShouldReportAccountScheduleFailure())
	gate.result(nil, -1, overloadRoute{37, "m", "responses"}, pressureAccount(2, "two"), nil, f)
	require.Empty(t, gate.lanes)
	a := pressureAccount(1, "one")
	a.Credentials["model_mapping"] = map[string]any{"public": "target"}
	require.Equal(t, "target", service.ResolveOpenAIMessagesUpstreamModel(a, "public", "default"))
	require.Equal(t, "default", service.ResolveOpenAIMessagesUpstreamModel(a, "other", "default"))
}

func TestOpenAIOverloadFairnessRenewalRequiresRecentIndependentAccounts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := &openAIOverloadGate{}
		a, b := pressureAccount(1, "synthetic-one"), pressureAccount(2, "synthetic-two")
		hot := overloadRoute{37, "gpt-a", "chat"}
		for _, account := range []*service.Account{a, b, a, b} {
			g.observe(hot, account, true, false)
		}
		initial := g.lanes[hot].until
		time.Sleep(4 * time.Second)
		g.observe(hot, a, true, false)
		renewed := g.lanes[hot].until
		require.True(t, renewed.After(initial), "both accounts are still in the sample window")

		time.Sleep(4 * time.Second)
		for range 5 {
			g.observe(hot, a, true, false)
		}
		require.Equal(t, renewed, g.lanes[hot].until, "a single failing account cannot keep a lane active")
		time.Sleep(time.Until(renewed))
		g.observe(hot, a, true, false)
		require.False(t, time.Now().Before(g.lanes[hot].until))
		g.observe(hot, b, true, false)
		require.True(t, g.lanes[hot].until.After(time.Now()), "fresh independent overload can reopen the lane")
	})
}

func TestOpenAIOverloadFairnessReportsQueueWithoutInfoLogs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := &OpenAIGatewayHandler{}
		hot := overloadRoute{37, "gpt-a", "chat"}
		budget := &openAIOverloadWaitBudget{}
		before := service.SnapshotGatewayRecovery()
		released, ok := h.admitOverload(t.Context(), hot, 1, budget, nil, nil)
		require.False(t, released)
		require.True(t, ok)
		a, b := pressureAccount(1, "synthetic-one"), pressureAccount(2, "synthetic-two")
		for _, account := range []*service.Account{a, b, a, b} {
			h.pressure.observe(hot, account, true, false)
		}
		released, ok = h.admitOverload(t.Context(), hot, 1, budget, nil, nil)
		require.True(t, released)
		require.True(t, ok)
		budget.ChargeQueue(budget.QueueAllowance(time.Now()))
		released, ok = h.admitOverload(t.Context(), hot, 1, budget, nil, nil)
		require.True(t, released)
		require.False(t, ok)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		released, ok = h.admitOverload(ctx, hot, 1, budget, nil, nil)
		require.True(t, released)
		require.False(t, ok)
		after := service.SnapshotGatewayRecovery()
		for _, key := range []string{"queue_admitted", "queue_denied", "queue_canceled"} {
			require.Equal(t, uint64(1), after[key]-before[key], key)
		}
		require.Equal(t, uint64(overloadProbeInterval.Microseconds()), after["queue_wait_us"]-before["queue_wait_us"])
	})
}
