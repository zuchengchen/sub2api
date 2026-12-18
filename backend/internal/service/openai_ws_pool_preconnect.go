package service

import (
	"context"
	"errors"
	"time"
)

// A preconnect occupies a creating slot until first-frame admission. It never
// enters the search, eviction or prewarm paths while private. The caller owns
// the first-frame deadline and must Release even when admission fails.
func (p *openAIWSConnPool) acquirePreconnect(ctx context.Context, req openAIWSAcquireRequest) (*openAIWSConnLease, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	key := req.handshakeCompatibility()
	if req.ForcePreferredConn || req.PreferredConnID != "" || req.CookieWarmup || key.cookieGeneration != "" ||
		key.cookieProbe || key.cookieScope != "" || req.Headers.Get(openAICookieWSExpiresHeader) != "" ||
		req.Headers.Get(openAICookieWSSlotHeader) != "" {
		return nil, errors.New("invalid ws preconnect request")
	}

	start := time.Now()
	ap := p.getOrCreateAccountPool(req.Account.ID)
	lease := &openAIWSConnLease{pool: p, accountID: req.Account.ID, preconnect: ap}
	ap.mu.Lock()
	if p.closed.Load() {
		ap.mu.Unlock()
		return nil, errOpenAIWSConnClosed
	}
	if p.cookieRequestAtCapacityLocked(ap, key, p.effectiveMaxConnsByAccount(req.Account)) {
		ap.mu.Unlock()
		return nil, errOpenAIWSConnQueueFull
	}
	if ap.preconnects == nil {
		ap.preconnects = make(map[*openAIWSConnLease]context.CancelFunc)
	}
	dialCtx, cancel := context.WithCancel(ctx)
	ap.preconnects[lease] = cancel
	ap.creating++
	ap.mu.Unlock()

	lease.connPick = time.Since(start)
	p.recordConnPickDuration(lease.connPick)
	// Keep the normal factory, edge admission and 401 accounting on every
	// attempt. No pool state or request headers survive a failed dial.
	conn, err := p.dialConn(dialCtx, req)
	cancel()
	if err == nil && !conn.tryAcquire() {
		err = errOpenAIWSConnClosed
	}
	ap.mu.Lock()
	if _, present := ap.preconnects[lease]; !present || p.closed.Load() {
		err = errOpenAIWSConnClosed
	} else if err == nil {
		err = ctx.Err()
	}
	if err != nil {
		ap.removePreconnectLocked(lease)
		ap.mu.Unlock()
		conn.abort()
		return nil, err
	}
	lease.conn = conn
	ap.preconnects[lease] = nil // don't retain the dial context or its values
	ap.mu.Unlock()
	p.metrics.acquireCreateTotal.Add(1)
	return lease, nil
}

// The reservation itself is the generation guard. ClearAccount or Close
// removes it under the same lock used to publish a successful dial.
func (ap *openAIWSAccountPool) removePreconnectLocked(l *openAIWSConnLease) bool {
	cancel, present := ap.preconnects[l]
	if !present {
		return false
	}
	delete(ap.preconnects, l)
	ap.creating--
	if cancel != nil {
		cancel()
	}
	ap.signalChangedLocked()
	return true
}

func (ap *openAIWSAccountPool) clearPreconnectsLocked() []*openAIWSConn {
	var pending []*openAIWSConn
	for l := range ap.preconnects {
		ap.removePreconnectLocked(l)
		if l.conn != nil {
			pending = append(pending, l.conn)
		}
	}
	return pending
}

// Return false only if commit won the race and Release must return a regular
// lease token. A detached, rejected connection cannot enter the idle pool.
func (l *openAIWSConnLease) discardPreconnect() bool {
	ap := l.preconnect
	ap.mu.Lock()
	removed := ap.removePreconnectLocked(l)
	ap.mu.Unlock()
	if removed {
		l.conn.abort()
	}
	return !l.committed.Load()
}

func (l *openAIWSConnLease) commitPreconnect() bool {
	if l == nil || l.preconnect == nil || l.conn == nil {
		return false
	}
	ap, conn := l.preconnect, l.conn
	ap.mu.Lock()
	if !ap.removePreconnectLocked(l) {
		ap.mu.Unlock()
		return false
	}
	now := time.Now()
	if l.released.Load() || l.pool.closed.Load() || conn.isClosed() || conn.isUnusable() ||
		conn.readerLoopClosedByPeer() || conn.readerLoopPending() || conn.cookieExpired(now) ||
		conn.age(now) >= l.pool.maxConnAge() {
		ap.mu.Unlock()
		conn.abort()
		return false
	}
	// Keep the token throughout the handoff. Only a subsequent Release can
	// make this connection available to a compatible request.
	ap.conns[conn.id] = conn
	l.committed.Store(true)
	ap.mu.Unlock()
	processOpenAIWSPool.checkout(l, nil, 0)
	return true
}
