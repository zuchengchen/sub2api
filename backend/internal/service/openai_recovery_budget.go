package service

import (
	"context"
	"net/http"
	"sync"
	"time"
)

// OpenAIRecoveryBudget belongs to one request or WS business turn. Account
// health can change while this request is waiting, but its limits cannot.
type OpenAIRecoveryBudget struct {
	mu             sync.Mutex
	retryModel     string
	client         context.Context
	deadline       time.Time
	failure        *UpstreamFailoverError
	sends, retries int
	waited, queued time.Duration
	edgeWaitUsed   bool
	edgeWaitTurn   uint64
}

const (
	openAIRecoveryMaxSends = 3
	openAIRecoveryWindow   = 30 * time.Second
	openAIRecoveryWait     = 8 * time.Second
	openAIRecoveryQueue    = 2 * time.Second
)

type openAIRecoveryKey struct{}

func (b *OpenAIRecoveryBudget) Bind(ctx context.Context) context.Context {
	b.mu.Lock()
	b.client = ctx
	b.mu.Unlock()
	return context.WithValue(ctx, openAIRecoveryKey{}, b)
}

// Only an admitted new turn resets these counters. Reconnecting to replay a
// turn may restart the upstream turn number at one and must not call this.
func (b *OpenAIRecoveryBudget) NewTurn() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.deadline = time.Time{}
	b.failure = nil
	b.retryModel = ""
	b.edgeWaitTurn++
	b.edgeWaitUsed = false
	b.sends, b.retries, b.waited, b.queued = 0, 0, 0, 0
}

func (b *OpenAIRecoveryBudget) note(f *UpstreamFailoverError, now time.Time) bool {
	if f == nil {
		return false
	}
	if b.failure == nil {
		if !f.IsOpenAICapacityShed() && !(f.StatusCode == http.StatusTooManyRequests && f.Reason != OpenAIQuotaExhaustedReason) && !f.ModelAccountRetry {
			return false
		}
		b.deadline = now.Add(openAIRecoveryWindow)
	}
	b.failure = f
	return true
}

func (b *OpenAIRecoveryBudget) beforeDeadline(ctx context.Context, next time.Time) bool {
	if ctx.Err() != nil || (!b.deadline.IsZero() && !next.Before(b.deadline)) {
		return false
	}
	if d, ok := ctx.Deadline(); ok && !next.Before(d) {
		return false
	}
	return true
}

// ReserveRetry includes both same-account and cross-account retries. A
// provider hint cannot be shortened by selecting another account.
func (b *OpenAIRecoveryBudget) ReserveRetry(ctx context.Context, f *UpstreamFailoverError, delay time.Duration) bool {
	return b.reserveAt(ctx, f, delay, time.Now())
}

func (b *OpenAIRecoveryBudget) reserveAt(ctx context.Context, f *UpstreamFailoverError, delay time.Duration, now time.Time) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.note(f, now) {
		return true
	}
	if b.sends >= openAIRecoveryMaxSends || b.retries >= openAIRecoveryMaxSends-1 || delay < 0 || delay < f.UpstreamRetryAfter || delay > openAIRecoveryWait-b.waited {
		return false
	}
	next := now.Add(delay)
	if !b.beforeDeadline(ctx, next) || (!f.SameAccountRetryDeadline.IsZero() && !next.Before(f.SameAccountRetryDeadline)) {
		return false
	}
	b.retries++
	b.waited += delay
	return true
}

func (b *OpenAIRecoveryBudget) QueueAllowance(now time.Time) time.Duration {
	b.mu.Lock()
	defer b.mu.Unlock()
	limit := min(openAIRecoveryQueue-b.queued, openAIRecoveryWait-b.waited)
	if !b.deadline.IsZero() {
		limit = min(limit, b.deadline.Sub(now))
	}
	return max(limit, 0)
}

func (b *OpenAIRecoveryBudget) ChargeQueue(elapsed time.Duration) {
	b.mu.Lock()
	defer b.mu.Unlock()
	elapsed = max(0, elapsed)
	b.waited += elapsed
	b.queued += elapsed
}

// An upstream context may be detached to drain a running stream. Consult the
// original client before *starting* another send, never cancel a live answer.
func (b *OpenAIRecoveryBudget) Denied(ctx context.Context) *UpstreamFailoverError {
	b.mu.Lock()
	defer b.mu.Unlock()
	if failed := b.denied(ctx, time.Now()); failed != nil {
		stopped := *failed
		stopped.RecoveryDenied = true
		stopped.NextAccountAction = NextAccountStop
		stopped.RetryableOnSameAccount = false
		return &stopped
	}
	return nil
}

func (b *OpenAIRecoveryBudget) denied(ctx context.Context, now time.Time) *UpstreamFailoverError {
	if b.failure != nil && (b.sends >= openAIRecoveryMaxSends || !b.beforeDeadline(ctx, now) || (b.client != nil && !b.beforeDeadline(b.client, now))) {
		return b.failure
	}
	return nil
}

// Cost of an internal reconnect, including a possible WS to HTTP handoff.
// The next actual business write, not the dial, consumes the send counter.
func allowOpenAIRecoveryWait(ctx context.Context, delay time.Duration) bool {
	b, _ := ctx.Value(openAIRecoveryKey{}).(*OpenAIRecoveryBudget)
	if b == nil {
		return true
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	delay = max(0, delay)
	now := time.Now()
	next := now.Add(delay)
	if b.failure != nil && (b.sends >= openAIRecoveryMaxSends || delay > openAIRecoveryWait-b.waited || !b.beforeDeadline(ctx, next) || (b.client != nil && !b.beforeDeadline(b.client, next))) {
		return false
	}
	b.waited += delay
	return true
}

func beginOpenAIRecoverySend(ctx context.Context) error {
	b, _ := ctx.Value(openAIRecoveryKey{}).(*OpenAIRecoveryBudget)
	if b == nil {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if f := b.denied(ctx, time.Now()); f != nil {
		stopped := *f
		stopped.RecoveryDenied = true
		stopped.NextAccountAction = NextAccountStop
		stopped.RetryableOnSameAccount = false
		return &stopped
	}
	b.sends++
	recordOpenAIBusinessSend(b.sends, b.failure != nil)
	return nil
}

// OpenAIRecoveryAttempt returns the business write ordinal in the current
// turn. Zero means no observed write (e.g. a rejected handshake).
func OpenAIRecoveryAttempt(ctx context.Context) int {
	if ctx == nil {
		return 0
	}
	b, _ := ctx.Value(openAIRecoveryKey{}).(*OpenAIRecoveryBudget)
	if b == nil {
		return 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.sends
}

// A rejected bearer did not execute the inference. Rechecking the deadline
// after reloading/refreshing it must neither count a second execution nor
// prevent the last allowed attempt from finishing authentication.
func checkOpenAIAuthResend(ctx context.Context) error {
	b, _ := ctx.Value(openAIRecoveryKey{}).(*OpenAIRecoveryBudget)
	if b == nil {
		return ctx.Err()
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if b.client != nil {
		if err := b.client.Err(); err != nil {
			return err
		}
	}
	now := time.Now()
	if b.failure != nil && (!b.beforeDeadline(ctx, now) || (b.client != nil && !b.beforeDeadline(b.client, now))) {
		stopped := *b.failure
		stopped.RecoveryDenied = true
		stopped.NextAccountAction = NextAccountStop
		stopped.RetryableOnSameAccount = false
		return &stopped
	}
	return nil
}

// WaitForAccountSwitch accounts for a provider hint even when the next
// attempt will use a different credential. Call after releasing the old slot.
func (b *OpenAIRecoveryBudget) WaitForAccountSwitch(ctx context.Context, failure *UpstreamFailoverError) bool {
	if !failure.ShouldRetryNextAccount() || ctx.Err() != nil {
		return false
	}
	other := *failure
	other.SameAccountRetryDeadline = time.Time{}
	delay := other.UpstreamRetryAfter
	if !b.ReserveRetry(ctx, &other, delay) {
		return false
	}
	if delay > 0 {
		timer := time.NewTimer(delay)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return false
		case <-timer.C:
		}
	}
	return ctx.Err() == nil && b.Denied(ctx) == nil
}
