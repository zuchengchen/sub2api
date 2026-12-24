package service

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"sync"
	"sync/atomic"
	"time"
)

// Fixed-size per-process observations. The first bucket means exactly zero,
// each subsequent bucket includes its upper bound, and the last is overflow.
var openAIWSPoolBoundsMS = [...]int64{0, 1, 2, 5, 10, 20, 30, 50, 75, 100, 150, 200, 250, 350, 500, 750, 1000, 1500, 2000, 3000, 5000, 7500, 10000, 15000, 30000, 60000}

type openAIWSPoolHistogram [len(openAIWSPoolBoundsMS) + 1]atomic.Uint64

type OpenAIWSPoolHistogramSnapshot struct {
	Count    uint64                                `json:"count"`
	BoundsMS [len(openAIWSPoolBoundsMS)]int64      `json:"bounds_ms"`
	Buckets  [len(openAIWSPoolBoundsMS) + 1]uint64 `json:"buckets"`
}

func (h *openAIWSPoolHistogram) observe(d time.Duration) {
	if d < 0 {
		return
	}
	i := sort.Search(len(openAIWSPoolBoundsMS), func(i int) bool {
		return d <= time.Duration(openAIWSPoolBoundsMS[i])*time.Millisecond
	})
	h[i].Add(1)
}

func (h *openAIWSPoolHistogram) snapshot() OpenAIWSPoolHistogramSnapshot {
	s := OpenAIWSPoolHistogramSnapshot{BoundsMS: openAIWSPoolBoundsMS}
	for i := range h {
		s.Buckets[i] = h[i].Load()
		s.Count += s.Buckets[i]
	}
	return s
}

type OpenAIWSPoolObservationSnapshot struct {
	Fill struct {
		Admitted     uint64 `json:"admitted"`
		Used         uint64 `json:"used"`
		UnusedClosed uint64 `json:"unused_closed"`
		Pending      uint64 `json:"pending"`
	} `json:"fill"`
	Foreground struct {
		Delivered uint64 `json:"delivered"`
		Reused    uint64 `json:"reused"`
		Failed    uint64 `json:"failed"`
		Canceled  uint64 `json:"canceled"`
	} `json:"foreground"`
	LatencyMS struct {
		ForegroundDialSuccess OpenAIWSPoolHistogramSnapshot `json:"foreground_dial_success"`
		ForegroundDialFailure OpenAIWSPoolHistogramSnapshot `json:"foreground_dial_failure"`
		BackgroundDialSuccess OpenAIWSPoolHistogramSnapshot `json:"background_dial_success"`
		BackgroundDialFailure OpenAIWSPoolHistogramSnapshot `json:"background_dial_failure"`
		ForegroundQueue       OpenAIWSPoolHistogramSnapshot `json:"foreground_queue"`
	} `json:"latency_ms"`
}

type openAIWSPoolObservations struct {
	admitted, used, unusedClosed         atomic.Uint64
	reused, failed, canceled             atomic.Uint64
	foregroundSuccess, foregroundFailure openAIWSPoolHistogram
	backgroundSuccess, backgroundFailure openAIWSPoolHistogram
	queue                                openAIWSPoolHistogram
}

var processOpenAIWSPool openAIWSPoolObservations

func (m *openAIWSPoolObservations) snapshot() (s OpenAIWSPoolObservationSnapshot) {
	// Read the terminal counters before the monotonically increasing totals.
	// No cross-connection lock is needed and concurrent updates cannot make
	// the numerator larger than its denominator.
	s.Fill.Used = m.used.Load()
	s.Fill.UnusedClosed = m.unusedClosed.Load()
	s.Fill.Admitted = m.admitted.Load()
	s.Fill.Pending = s.Fill.Admitted - s.Fill.Used - s.Fill.UnusedClosed
	s.Foreground.Reused = m.reused.Load()
	s.Foreground.Failed = m.failed.Load()
	s.Foreground.Canceled = m.canceled.Load()
	s.LatencyMS.ForegroundQueue = m.queue.snapshot()
	s.Foreground.Delivered = s.LatencyMS.ForegroundQueue.Count
	s.LatencyMS.ForegroundDialSuccess = m.foregroundSuccess.snapshot()
	s.LatencyMS.ForegroundDialFailure = m.foregroundFailure.snapshot()
	s.LatencyMS.BackgroundDialSuccess = m.backgroundSuccess.snapshot()
	s.LatencyMS.BackgroundDialFailure = m.backgroundFailure.snapshot()
	return s
}

func (m *openAIWSPoolObservations) dial(background, success bool, elapsed time.Duration) {
	switch {
	case background && success:
		m.backgroundSuccess.observe(elapsed)
	case background:
		m.backgroundFailure.observe(elapsed)
	case success:
		m.foregroundSuccess.observe(elapsed)
	default:
		m.foregroundFailure.observe(elapsed)
	}
}

func (m *openAIWSPoolObservations) checkout(lease *openAIWSConnLease, err error, wait time.Duration) {
	switch {
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		m.canceled.Add(1)
	case err != nil || lease == nil || lease.conn == nil:
		m.failed.Add(1)
	default:
		m.queue.observe(wait)
		if lease.reused {
			m.reused.Add(1)
		}
	}
}

// Only a successfully admitted background socket has this marker. A close
// must not race a successful in-flight write into the unused bucket. Never
// hold the bookkeeping mutex across I/O or delay closing the transport.
type openAIWSFillUse struct {
	mu      sync.Mutex
	metrics *openAIWSPoolObservations
	writing int
	closed  bool
}

func (c *openAIWSConn) observeFillAdmission(m *openAIWSPoolObservations) {
	m.admitted.Add(1)
	use := &openAIWSFillUse{metrics: m}
	c.fillUse.Store(use)
	if c.isClosed() {
		use.close()
	}
}

func (u *openAIWSFillUse) begin() bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.metrics == nil || u.closed {
		return false
	}
	u.writing++
	return true
}

func (u *openAIWSFillUse) finish(success bool) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.writing--
	if success && u.metrics != nil {
		u.metrics.used.Add(1)
		u.metrics = nil
	}
	u.countUnusedLocked()
}

func (u *openAIWSFillUse) close() {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.closed = true
	u.countUnusedLocked()
}

func (u *openAIWSFillUse) countUnusedLocked() {
	if u.metrics != nil && u.closed && u.writing == 0 {
		u.metrics.unusedClosed.Add(1)
		u.metrics = nil
	}
}

// The HTTP path may forward the client's own generate:false request. Keep
// the existing write counters independent of the new fill-use classification.
func openAIWSFillClientPrewarm(value any) bool {
	switch v := value.(type) {
	case json.RawMessage:
		return openAIWSNonGeneratingPrewarm(v)
	case map[string]any:
		generate, ok := v["generate"].(bool)
		if !ok || generate {
			return false
		}
		_, previous := v["previous_response_id"]
		_, conversation := v["conversation"]
		input, array := v["input"].([]any)
		return array && input != nil && len(input) == 0 && !previous && !conversation
	}
	return false
}

func (l *openAIWSConnLease) writeRequest(ctx context.Context, value any, timeout time.Duration, business bool, origin string) error {
	var use *openAIWSFillUse
	if business && l != nil && l.conn != nil {
		if marker := l.conn.fillUse.Load(); marker != nil && !openAIWSFillClientPrewarm(value) && marker.begin() {
			use = marker
		}
	}
	err := l.WriteJSONWithContextTimeout(ctx, value, timeout)
	if use != nil {
		use.finish(err == nil)
		if err == nil {
			l.conn.fillUse.Store(nil)
		}
	}
	if business && err == nil {
		observeCodexWSWrite(l.conn.ws)
		recordOpenAIWSBusinessWrite(&l.conn.businessWrites, origin)
	}
	return err
}
