//go:build unit

package service

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

func TestOpenAIWSPoolLatencyBuckets(t *testing.T) {
	var m openAIWSPoolObservations
	empty := m.snapshot()
	require.Zero(t, empty.Foreground.Delivered)
	require.Zero(t, empty.Fill.Pending)
	for _, d := range []time.Duration{-1, 0, 1, time.Millisecond, time.Millisecond + 1, 60 * time.Second, 60*time.Second + 1} {
		m.dial(false, true, d)
	}
	m.dial(false, false, time.Second)
	m.dial(true, true, time.Second)
	m.dial(true, false, time.Second)
	h := m.snapshot().LatencyMS
	got := h.ForegroundDialSuccess
	require.EqualValues(t, 6, got.Count)
	require.EqualValues(t, 1, got.Buckets[0])
	require.EqualValues(t, 2, got.Buckets[1])
	require.EqualValues(t, 1, got.Buckets[2])
	require.EqualValues(t, 1, got.Buckets[len(got.BoundsMS)-1])
	require.EqualValues(t, 1, got.Buckets[len(got.BoundsMS)])
	for i, b := range got.BoundsMS[1:] {
		require.Greater(t, b, got.BoundsMS[i])
	}
	for _, other := range []OpenAIWSPoolHistogramSnapshot{h.ForegroundDialFailure, h.BackgroundDialSuccess, h.BackgroundDialFailure} {
		require.EqualValues(t, 1, other.Count)
	}
	got.Buckets[0] = 999
	require.EqualValues(t, 1, m.snapshot().LatencyMS.ForegroundDialSuccess.Buckets[0])
}

func TestOpenAIWSPoolFillUsageActualWrite(t *testing.T) {
	pool, req, _, _ := newOpenAIWSFillFixture(t, 3, 3)
	pool.clientDialer = &oauthReliabilityEdgePoolDialer{dial: func(context.Context, http.Header) (openAIWSClientConn, int, http.Header, error) {
		return &openAIWSFakeConn{}, http.StatusSwitchingProtocols, nil, nil
	}}
	before := processOpenAIWSPool.snapshot()
	first, err := pool.Acquire(t.Context(), req)
	require.NoError(t, err)
	defer first.Release()
	assertOpenAIWSFillReleased(t, pool, req.Account.ID, 3)
	second, err := pool.Acquire(t.Context(), req)
	require.NoError(t, err)
	defer second.Release()
	require.True(t, second.Reused())
	require.NotNil(t, second.conn.fillUse.Load())
	require.NoError(t, second.PingWithTimeout(time.Second))
	require.NoError(t, second.writeRequest(t.Context(), map[string]any{"generate": false, "input": []any{}}, time.Second, false, "ctx_pool"))
	for _, v := range []any{map[string]any{"generate": false, "input": []any{}}, json.RawMessage(`{"type":"response.create","generate":false,"input":[]}`)} {
		require.NoError(t, second.writeRequest(t.Context(), v, time.Second, true, "http_stream"))
	}
	interim := processOpenAIWSPool.snapshot()
	require.EqualValues(t, 2, interim.Fill.Pending-before.Fill.Pending)
	for range 2 {
		require.NoError(t, second.writeRequest(t.Context(), map[string]any{"type": "response.create"}, time.Second, true, "ctx_pool"))
	}
	second.Release()
	first.Release()
	pool.Close()
	after := processOpenAIWSPool.snapshot()
	require.EqualValues(t, 2, after.Fill.Admitted-before.Fill.Admitted)
	require.EqualValues(t, 1, after.Fill.Used-before.Fill.Used)
	require.EqualValues(t, 1, after.Fill.UnusedClosed-before.Fill.UnusedClosed)
	require.Equal(t, before.Fill.Pending, after.Fill.Pending)
	require.EqualValues(t, 2, after.Foreground.Delivered-before.Foreground.Delivered)
	require.EqualValues(t, 1, after.Foreground.Reused-before.Foreground.Reused)
	require.EqualValues(t, 1, after.LatencyMS.ForegroundDialSuccess.Count-before.LatencyMS.ForegroundDialSuccess.Count)
	require.EqualValues(t, 2, after.LatencyMS.BackgroundDialSuccess.Count-before.LatencyMS.BackgroundDialSuccess.Count)
	require.EqualValues(t, 2, after.LatencyMS.ForegroundQueue.Buckets[0]-before.LatencyMS.ForegroundQueue.Buckets[0])
}

type observedWSWrite struct {
	openAIWSFakeConn
	started chan struct{}
	result  chan error
}

func (w *observedWSWrite) WriteJSON(context.Context, any) error {
	close(w.started)
	return <-w.result
}

func TestOpenAIWSPoolFillCloseWithWriteInFlight(t *testing.T) {
	for _, outcome := range []error{nil, context.Canceled, errors.New("failed")} {
		var m openAIWSPoolObservations
		w := &observedWSWrite{started: make(chan struct{}), result: make(chan error, 1)}
		conn := newOpenAIWSConn("fixture", 1, w, nil)
		conn.observeFillAdmission(&m)
		require.True(t, conn.tryAcquire())
		l := &openAIWSConnLease{conn: conn}
		done := make(chan error, 1)
		go func() { done <- l.writeRequest(t.Context(), map[string]any{}, time.Second, true, "ctx_pool") }()
		<-w.started
		conn.close()
		require.EqualValues(t, 1, m.snapshot().Fill.Pending)
		w.result <- outcome
		require.ErrorIs(t, <-done, outcome)
		conn.abort()
		l.Release()
		s := m.snapshot().Fill
		require.Zero(t, s.Pending)
		require.EqualValues(t, 1, s.Used+s.UnusedClosed)
		require.Equal(t, outcome == nil, s.Used == 1)
	}
}

func TestOpenAIWSPoolObservationConcurrentSnapshots(t *testing.T) {
	var m openAIWSPoolObservations
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range 8 {
		wg.Go(func() {
			<-start
			for range 100 {
				c := newOpenAIWSConn("synthetic", 1, &openAIWSFakeConn{}, nil)
				if i == 1 {
					c.abort()
				}
				c.observeFillAdmission(&m)
				l := &openAIWSConnLease{conn: c, reused: i%2 == 0}
				if i%2 == 0 {
					if err := l.writeRequest(t.Context(), map[string]any{}, time.Second, true, "ctx_pool"); err != nil {
						t.Error(err)
					}
				}
				c.close()
				m.checkout(l, nil, time.Duration(i)*time.Millisecond)
			}
		})
	}
	close(start)
	for range 1000 {
		s := m.snapshot()
		require.LessOrEqual(t, s.Foreground.Reused, s.Foreground.Delivered)
		require.LessOrEqual(t, s.Fill.Pending, s.Fill.Admitted)
		require.Equal(t, s.Fill.Admitted, s.Fill.Pending+s.Fill.Used+s.Fill.UnusedClosed)
	}
	wg.Wait()
	s := m.snapshot()
	require.EqualValues(t, 400, s.Fill.Used)
	require.EqualValues(t, 400, s.Fill.UnusedClosed)
	require.Zero(t, s.Fill.Pending)
	require.EqualValues(t, 800, s.Foreground.Delivered)
	require.EqualValues(t, 400, s.Foreground.Reused)
	require.EqualValues(t, 100, s.LatencyMS.ForegroundQueue.Buckets[0])
}

func TestOpenAIWSPoolCheckoutDenominatorAndWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pool, req, _, _ := newOpenAIWSFillFixture(t, 1, 0)
		defer pool.Close()
		pool.clientDialer = &oauthReliabilityEdgePoolDialer{dial: func(context.Context, http.Header) (openAIWSClientConn, int, http.Header, error) {
			return &openAIWSFakeConn{}, 101, nil, nil
		}}
		before := processOpenAIWSPool.snapshot()
		first, err := pool.Acquire(t.Context(), req)
		require.NoError(t, err)
		ap := pool.getOrCreateAccountPool(req.Account.ID)
		wait := func(forced bool, previous *openAIWSConnLease) *openAIWSConnLease {
			next := req
			if forced {
				next.PreferredConnID = previous.ConnID()
				next.ForcePreferredConn = true
			}
			go func() {
				time.Sleep(6 * time.Millisecond)
				ap.mu.Lock()
				ap.signalChangedLocked()
				ap.mu.Unlock()
				time.Sleep(6 * time.Millisecond)
				previous.Release()
			}()
			l, err := pool.Acquire(t.Context(), next)
			require.NoError(t, err)
			require.True(t, l.Reused())
			return l
		}
		second := wait(false, first)
		third := wait(true, second)
		defer third.Release()

		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		_, err = pool.Acquire(ctx, req)
		require.ErrorIs(t, err, context.Canceled)
		invalid := req
		invalid.WSURL = ""
		_, err = pool.Acquire(t.Context(), invalid)
		require.Error(t, err)
		internal := invalid
		internal.backgroundFill = true
		_, err = pool.Acquire(t.Context(), internal)
		require.Error(t, err)

		after := processOpenAIWSPool.snapshot()
		require.EqualValues(t, 3, after.Foreground.Delivered-before.Foreground.Delivered)
		require.EqualValues(t, 2, after.Foreground.Reused-before.Foreground.Reused)
		require.EqualValues(t, 1, after.Foreground.Canceled-before.Foreground.Canceled)
		require.EqualValues(t, 1, after.Foreground.Failed-before.Foreground.Failed)
		queue := after.LatencyMS.ForegroundQueue
		require.EqualValues(t, 1, queue.Buckets[0]-before.LatencyMS.ForegroundQueue.Buckets[0])
		// Each wait is 12 ms, including the rescan on the first broadcast.
		idx := slices.Index(queue.BoundsMS[:], int64(20))
		require.NotEqual(t, -1, idx)
		require.EqualValues(t, 2, queue.Buckets[idx]-before.LatencyMS.ForegroundQueue.Buckets[idx])
	})
}

func TestOpenAIWSPoolWaitForIncompatibleSlot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pool, req, _, _ := newOpenAIWSFillFixture(t, 1, 0)
		defer pool.Close()
		pool.clientDialer = &openAIWSCountingDialer{}
		first, err := pool.Acquire(t.Context(), req)
		require.NoError(t, err)
		before := processOpenAIWSPool.snapshot().LatencyMS.ForegroundQueue
		req.Headers.Set("X-Codex-Beta-Features", "remote_compaction_v2")
		go func() {
			time.Sleep(12 * time.Millisecond)
			first.Release()
		}()
		second, err := pool.Acquire(t.Context(), req)
		require.NoError(t, err)
		defer second.Release()
		require.False(t, second.Reused())
		after := processOpenAIWSPool.snapshot().LatencyMS.ForegroundQueue
		require.EqualValues(t, 1, after.Count-before.Count)
		i := slices.Index(after.BoundsMS[:], int64(20))
		require.EqualValues(t, 1, after.Buckets[i]-before.Buckets[i])
	})
}
