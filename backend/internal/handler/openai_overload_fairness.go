package handler

import (
	"context"
	"crypto/sha256"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"go.uber.org/zap"
)

// Only repeated, explicit overload on two separate credentials activates a
// lane. No global throttling, account-health mutations or background timers.
const (
	overloadSampleWindow  = 5 * time.Second
	overloadProbeInterval = 125 * time.Millisecond
	overloadMaxRoutes     = 1024
	overloadMaxWaiters    = 128
	overloadQueueMessage  = "Upstream is overloaded. The wait limit was reached. Please retry later."
)

type overloadRoute struct {
	group           int64
	model, protocol string
}

func overloadTarget(group *int64, account *service.Account, model, protocol string, compact bool) overloadRoute {
	if group == nil || *group <= 0 || account == nil || account.Platform != service.PlatformOpenAI {
		return overloadRoute{}
	}
	return overloadResolvedTarget(group, account, service.ResolveOpenAIAccountUpstreamModelForRequest(account, model, compact), protocol)
}

// Some endpoints resolve aliases independently of the text-model mapping.
func overloadResolvedTarget(group *int64, account *service.Account, target, protocol string) overloadRoute {
	if group == nil || *group <= 0 || account == nil || account.Platform != service.PlatformOpenAI || target == "" || len(target) > 256 {
		return overloadRoute{}
	}
	return overloadRoute{*group, target, protocol}
}

type overloadSample struct {
	id         int64
	credential [32]byte
	at         time.Time
}

func overloadIdentity(account *service.Account) [32]byte {
	id := strings.TrimSpace(account.GetChatGPTAccountID())
	if id == "" {
		id = account.GetOpenAIApiKey()
	}
	if id == "" {
		id = account.GetOpenAIAccessToken()
	}
	if id == "" {
		return [32]byte{}
	}
	return sha256.Sum256([]byte(id))
}

type overloadWaiter struct {
	user   int64
	notify chan struct{}
}

type overloadLane struct {
	recent      [8]overloadSample
	until, next time.Time
	successes   int
	lastUser    int64
	order       []int64
	pending     map[int64][]*overloadWaiter
	count       int
}
type openAIOverloadGate struct {
	mu    sync.Mutex
	lanes map[overloadRoute]*overloadLane
}

func (l *overloadLane) head() *overloadWaiter {
	if len(l.order) == 0 {
		return nil
	}
	if len(l.order) > 1 && l.order[0] == l.lastUser {
		l.order = append(l.order[1:], l.lastUser)
	}
	return l.pending[l.order[0]][0]
}

func (l *overloadLane) wake() {
	if first := l.head(); first != nil {
		select {
		case first.notify <- struct{}{}:
		default:
		}
	}
}

func (l *overloadLane) enqueue(w *overloadWaiter) {
	if l.pending == nil {
		l.pending = make(map[int64][]*overloadWaiter)
	}
	if len(l.pending[w.user]) == 0 {
		l.order = append(l.order, w.user)
	}
	l.pending[w.user] = append(l.pending[w.user], w)
	l.count++
	l.wake()
}

func (l *overloadLane) remove(w *overloadWaiter) {
	q := l.pending[w.user]
	for i, v := range q {
		if v == w {
			q = append(q[:i], q[i+1:]...)
			l.count--
			break
		}
	}
	if len(q) > 0 {
		l.pending[w.user] = q
	} else {
		delete(l.pending, w.user)
		for i, u := range l.order {
			if u == w.user {
				l.order = append(l.order[:i], l.order[i+1:]...)
				break
			}
		}
	}
	l.wake()
}

func (l *overloadLane) repeated(now time.Time) bool {
	// Require four recent rejections and at least two independent credential
	// owners. Aliased rows and a rotated token on a single row do not qualify.
	n := 0
	independent := false
	for _, s := range l.recent {
		if s.at.IsZero() || now.Sub(s.at) >= overloadSampleWindow {
			continue
		}
		n++
		if s.id != l.recent[0].id && s.credential != l.recent[0].credential {
			independent = true
		}
	}
	return n >= 4 && independent
}

func (g *openAIOverloadGate) observe(route overloadRoute, account *service.Account, overloaded, success bool) {
	if route.group <= 0 || account == nil || (!overloaded && !success) {
		return
	}
	var identity [32]byte
	if overloaded {
		identity = overloadIdentity(account)
		if identity == [32]byte{} {
			return
		}
	}
	now := time.Now()
	g.mu.Lock()
	defer g.mu.Unlock()
	l := g.lanes[route]
	if !overloaded {
		if l != nil {
			l.successes++
			if l.successes >= 2 {
				delete(g.lanes, route)
				l.wake()
			}
		}
		return
	}
	if l == nil {
		if len(g.lanes) >= overloadMaxRoutes {
			for k, v := range g.lanes {
				if v.count == 0 && now.Sub(v.recent[0].at) >= overloadSampleWindow {
					delete(g.lanes, k)
				}
			}
			if len(g.lanes) >= overloadMaxRoutes {
				return
			}
		}
		if g.lanes == nil {
			g.lanes = make(map[overloadRoute]*overloadLane)
		}
		l = &overloadLane{}
		g.lanes[route] = l
	}
	l.successes = 0
	copy(l.recent[1:], l.recent[:len(l.recent)-1])
	l.recent[0] = overloadSample{account.ID, identity, now}
	// Renewal requires the same recent cross-account evidence as activation.
	if l.repeated(now) {
		if !now.Before(l.until) {
			l.next = now.Add(overloadProbeInterval)
		}
		l.until = now.Add(overloadSampleWindow)
	}
}

func (g *openAIOverloadGate) result(c *gin.Context, start int, route overloadRoute, account *service.Account, result *service.OpenAIForwardResult, err error) {
	if route.group <= 0 {
		return
	}
	var f *service.UpstreamFailoverError
	if errors.As(err, &f) && f.RecoveryDenied {
		return
	}
	overload := (result != nil && result.ProviderOverloaded) || (f != nil && f.IsOpenAICapacityShed()) ||
		(err != nil && start >= 0 && service.OpenAIAttemptOverloaded(c, start, account.ID))
	if result != nil && strings.TrimSpace(result.UpstreamModel) != "" {
		route.model = strings.TrimSpace(result.UpstreamModel)
	}
	g.observe(route, account, overload, err == nil && result != nil && !result.ClientDisconnect && result.SucceededForScheduling())
}

// wait returns whether the caller must reacquire its slot and whether the
// request was admitted. Only the head waits on the probe timer. A canceled
// user cannot occupy a turn, and multiple API keys share a single FIFO.
func (g *openAIOverloadGate) wait(ctx context.Context, route overloadRoute, user int64, b *openAIOverloadWaitBudget, release func()) (bool, bool) {
	if route.group <= 0 || user <= 0 {
		return false, true
	}
	g.mu.Lock()
	l := g.lanes[route]
	start := time.Now()
	if l == nil || !start.Before(l.until) {
		g.mu.Unlock()
		return false, true
	}
	if ctx.Err() != nil || l.count >= overloadMaxWaiters {
		g.mu.Unlock()
		if release != nil {
			release()
		}
		return true, false
	}
	if l.count == 0 && !start.Before(l.next) {
		l.lastUser = user
		l.next = start.Add(overloadProbeInterval)
		g.mu.Unlock()
		return false, true
	}
	w := &overloadWaiter{user: user, notify: make(chan struct{}, 1)}
	l.enqueue(w)
	g.mu.Unlock()
	defer func() {
		g.mu.Lock()
		l.remove(w)
		g.mu.Unlock()
		b.ChargeQueue(time.Since(start))
	}()
	end := start.Add(b.QueueAllowance(start))
	if release != nil {
		release()
	}
	for {
		g.mu.Lock()
		now := time.Now()
		if ctx.Err() != nil || !now.Before(end) {
			g.mu.Unlock()
			return true, false
		}
		if g.lanes[route] != l || !now.Before(l.until) {
			g.mu.Unlock()
			return true, true
		}
		wake := end
		if l.head() == w {
			if !now.Before(l.next) {
				l.next = now.Add(overloadProbeInterval)
				l.lastUser = user
				g.mu.Unlock()
				return true, true
			}
			if l.next.Before(wake) {
				wake = l.next
			}
		}
		g.mu.Unlock()
		timer := time.NewTimer(time.Until(wake))
		select {
		case <-ctx.Done():
			timer.Stop()
			return true, false
		case <-w.notify:
			timer.Stop()
		case <-timer.C:
		}
	}
}

// A queued request goes through selection and authorization again after
// releasing its slot. A permit is valid once and only for that exact target.
func (h *OpenAIGatewayHandler) admitOverload(ctx context.Context, route overloadRoute, user int64, b *openAIOverloadWaitBudget, release func(), log *zap.Logger) (bool, bool) {
	if b.permit.group > 0 {
		same := route == b.permit
		b.permit = overloadRoute{}
		if same {
			return false, true
		}
	}
	start := time.Now()
	released, ok := h.pressure.wait(ctx, route, user, b, release)
	if released {
		elapsed := time.Since(start)
		service.RecordOpenAIOverloadQueue(elapsed, ok, ctx.Err() != nil)
		if ok && release != nil {
			b.permit = route
		}
		if log != nil {
			log.Info("openai.overload_queue", zap.Int64("group_id", route.group), zap.String("protocol", route.protocol), zap.Duration("wait", elapsed), zap.Bool("admitted", ok))
		}
	}
	return released, ok
}

func (h *OpenAIGatewayHandler) overloadTimeout(c *gin.Context, stream, anthropic bool) {
	if c.Request.Context().Err() != nil {
		return
	}
	if !c.Writer.Written() {
		c.Header("Retry-After", "1")
	}
	if anthropic {
		h.anthropicStreamingAwareError(c, http.StatusServiceUnavailable, "overloaded_error", overloadQueueMessage, stream)
		return
	}
	h.handleStreamingAwareError(c, http.StatusServiceUnavailable, "server_error", overloadQueueMessage, stream)
}
