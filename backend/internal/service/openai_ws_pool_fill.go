package service

import (
	"context"
	"crypto/sha256"
	"errors"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/codextransport"
)

// Only the live checkout and its bounded worker need these digests. Neither
// the connection nor lastAcquire retains the model or group for this check.
type openAIWSFillEligibility struct {
	group, model [sha256.Size]byte
	ungrouped    bool
}

func newOpenAIWSFillEligibility(key *APIKey, model string) openAIWSFillEligibility {
	group, ok := openAIWSEffectiveGroupID(key)
	model = strings.TrimSpace(model)
	if !ok || key.ID <= 0 || key.UserID <= 0 || model == "" {
		return openAIWSFillEligibility{}
	}
	return openAIWSFillEligibility{
		group:     sha256.Sum256([]byte(strconv.FormatInt(group, 10))),
		model:     sha256.Sum256([]byte(model)),
		ungrouped: group == 0,
	}
}

func (e openAIWSFillEligibility) allows(s *OpenAIGatewayService, a *Account) bool {
	if e == (openAIWSFillEligibility{}) || a == nil || !a.IsSchedulable() || s.quotaCooldownFailure(a) != nil {
		return false
	}
	// The selected model has already been mapped. A denial is keyed by
	// the exact outbound name, including compact and passthrough aliases.
	limits, _ := a.Extra[modelRateLimitsKey].(map[string]any)
	for model := range limits {
		if sha256.Sum256([]byte(model)) == e.model && a.isRateLimitActiveForKey(model) {
			return false
		}
	}
	if s.cfg.UsesSharedSimpleModePool() {
		return true
	}
	if e.ungrouped {
		return a.matchesSchedulingGroup(nil)
	}
	// A full repository read includes the group edge. A stale binding
	// without a live group must not authorize a speculative connection.
	for _, binding := range a.AccountGroups {
		if sha256.Sum256([]byte(strconv.FormatInt(binding.GroupID, 10))) == e.group {
			return binding.AccountID == a.ID && binding.Group != nil && binding.Group.ID == binding.GroupID && binding.Group.IsActive()
		}
	}
	return false
}

// This is a read-only reference, never a lease. A background dial must
// neither confirm a first strike nor claim the next half-open probe.
type openAIWSFillGuard struct {
	registry *openAIWSEdgeBackoff
	key      openAIWSEdgeBackoffKey
}

func (g openAIWSFillGuard) blocked() bool {
	if g.registry == nil {
		return false
	}
	g.registry.mu.Lock()
	defer g.registry.mu.Unlock()
	entry := g.registry.entries[g.key]
	if entry == nil {
		return false
	}
	// Expired cooldowns and probes are still reserved for foreground
	// recovery. Only an isolated strike ages out without a live probe.
	if !entry.blockedUntil.IsZero() || !entry.probeUntil.IsZero() {
		return true
	}
	now := time.Now()
	return entry.failures > 0 && ((entry.inFlight > 0 && now.Before(entry.activeUntil)) ||
		(!now.Before(entry.windowStart) && now.Sub(entry.windowStart) < g.registry.settings.FailureWindow))
}

// One cancellable batch per account. Only the next concrete dial reserves
// capacity. The context is created by the pool and has no caller values.
type openAIWSFill struct {
	target string
	limit  int
	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{}
}

var (
	errOpenAIWSFillAuthChanged   = errors.New("websocket pool fill authentication changed")
	errOpenAIWSFillTargetChanged = errors.New("websocket pool fill target changed")
	errOpenAIWSFillNoDemand      = errors.New("websocket pool fill demand satisfied")
)

// The OAuth scope in the compatibility key includes the resolved credential
// version. Also bind the transport headers used by the edge registry. A soft
// routing hint is deliberately not a connection identity.
func (req openAIWSAcquireRequest) openAIWSFillTarget(k openAIWSHandshakeCompatibilityKey) string {
	if req.oauthReuseScope == "" {
		return ""
	}
	owner := k.oauthOwner
	return hashOpenAIWSEdgeDialParts(k.oauthReuseScope, req.WSURL, req.ProxyURL, strconv.FormatBool(k.rust),
		strconv.FormatInt(owner.accountID, 10), owner.platform, owner.kind, owner.workspace, owner.user,
		owner.authMode, owner.legacyAuthMode, string(owner.unknownCredentials[:]),
		strconv.FormatUint(k.sessionGeneration, 10), k.betaFeatures, k.excludeStreamFields, k.excludeResponse,
		k.codexInstallationID, k.sessionIDHyphen, k.sessionIDUnderscore, k.threadID, k.clientRequestID, k.codexWindowID,
		k.reportedIdentity, req.Headers.Get("User-Agent"), req.Headers.Get("Originator"), req.Headers.Get("Origin"),
		req.Headers.Get("Accept-Language"), req.Headers.Get("Version"), codexWireTLSProfileName(req.Account))
}

func (p *openAIWSConnPool) afterOpenAIWSCheckout(accountID int64, generation uint64, req openAIWSAcquireRequest, lease *openAIWSConnLease) (*openAIWSConnLease, error) {
	req.rustTarget = lease.conn.handshakeCompatibility.rust
	if lease.reused {
		if req.rustTarget {
			if err := codextransport.ConfirmRustReuse(accountID, req.Headers); err != nil {
				lease.Release()
				return nil, err
			}
		}
		p.metrics.acquireReuseTotal.Add(1)
	}
	req.fillGuard = lease.conn.fillGuard
	req.fillTarget = lease.conn.fillTarget
	p.recordLastSuccessfulAcquire(accountID, generation, req)
	if req.fillTarget == "" || req.ForceNewConn || req.ForcePreferredConn || req.preconnect || req.CookieWarmup {
		return lease, nil
	}
	p.ensureTargetIdleAsync(accountID, req)
	return lease, nil
}

// The per-account minimum is a shared floor, never multiplied by scope.
// Other users' busy sockets cannot create speculative demand in this scope.
// reserved is one only while revalidating our own in-flight creation.
func (p *openAIWSConnPool) openAIWSScopedFillNeedLocked(ap *openAIWSAccountPool, scope string, limit, reserved int) int {
	creating := ap.creating - reserved
	total := len(ap.conns) + creating
	if total >= limit || creating > 0 {
		return 0
	}
	demand, count, waiting := 0, 0, 0
	for _, c := range ap.conns {
		if c == nil || c.fillTarget != scope || c.isClosed() || c.isUnusable() {
			continue
		}
		count++
		if c.isLeased() {
			demand++
		}
		waiting += int(c.waiters.Load())
	}
	demand += waiting
	if waiting == 0 {
		limit = min(limit, p.maxIdlePerAccount())
	}
	if demand == 0 {
		return 0
	}
	target := 1
	if demand > 1 {
		target = int(math.Ceil(float64(demand) / p.targetUtilization()))
	}
	need := max(target-count, p.minIdlePerAccount()-total)
	return max(0, min(need, limit-total))
}

func (p *openAIWSConnPool) fillNeedLocked(ap *openAIWSAccountPool, target string, limit, reserved int) int {
	if target != "" {
		return p.openAIWSScopedFillNeedLocked(ap, target, limit, reserved)
	}
	return max(0, p.targetConnCountLocked(ap, limit)-len(ap.conns)-ap.creating+reserved)
}

// Do not copy turn state, request metadata, tickets, Cookie, arbitrary
// overrides or user-defined headers into a worker. If the handshake relies on
// any of these, only a foreground request can reproduce it faithfully.
func openAIWSFillHeadersAllowed(headers http.Header) bool {
	for name := range headers {
		switch strings.ToLower(name) {
		case "authorization":
			if name != "Authorization" || len(headers[name]) != 1 {
				return false
			}
		case "version", "user-agent", "origin", "originator", "accept-language", "chatgpt-account-id",
			"openai-beta", "x-codex-beta-features", codexExcludeResponse, codexExcludeStreamFields,
			"x-codex-installation-id", "x-codex-window-id", "session-id", "session_id", "thread-id",
			"x-client-request-id", "x-responsesapi-include-timing-metrics", openAICodexRoutingHintHeader:
		default:
			return false
		}
	}
	return true
}

// A rejected background handshake suppresses only its own target. Keep
// these entries separate from the foreground strike and probe registry.
const openAIWSMaxFillRejections = 64

// Only a single Retry-After on the original handshake can extend the
// background rejection window. Foreground recovery has its own policy.
func openAIWSFillRejectionDelay(err error, now time.Time) time.Duration {
	const ceiling = 5 * time.Minute
	dial, ok := openAIWSDialForbidden(err)
	var timeout interface{ Timeout() bool }
	if !ok || !openAIWSDialAuthAttemptUnchanged(err) || (errors.As(err, &timeout) && timeout.Timeout()) {
		return openAIWSPrewarmFailureWindow
	}
	var raw string
	for name, values := range dial.ResponseHeaders {
		if !strings.EqualFold(name, "Retry-After") {
			continue
		}
		if len(values) != 1 || raw != "" {
			return openAIWSPrewarmFailureWindow
		}
		raw = strings.Trim(values[0], " \t")
		if raw == "" {
			return openAIWSPrewarmFailureWindow
		}
	}
	if raw == "" {
		return openAIWSPrewarmFailureWindow
	}
	if raw[0] < '0' || raw[0] > '9' {
		at, err := http.ParseTime(raw)
		if err != nil {
			return openAIWSPrewarmFailureWindow
		}
		return max(openAIWSPrewarmFailureWindow, min(ceiling, at.Sub(now)))
	}
	// Saturate before multiplication, but still validate every remaining digit.
	seconds := 0
	for i := 0; i < len(raw); i++ {
		if raw[i] < '0' || raw[i] > '9' {
			return openAIWSPrewarmFailureWindow
		}
		seconds = min(int(ceiling/time.Second), seconds*10+int(raw[i]-'0'))
	}
	return max(openAIWSPrewarmFailureWindow, time.Duration(seconds)*time.Second)
}

func (req openAIWSAcquireRequest) fillRejectionKey() openAIWSEdgeBackoffKey {
	if req.fillGuard.key != (openAIWSEdgeBackoffKey{}) {
		return req.fillGuard.key
	}
	return sha256.Sum256([]byte(req.fillTarget))
}

func (ap *openAIWSAccountPool) fillRestrictedLocked(req openAIWSAcquireRequest, now time.Time) bool {
	for key, until := range ap.rejectedFillUntil {
		if !now.Before(until) {
			delete(ap.rejectedFillUntil, key)
		}
	}
	// At capacity defer speculative work, never a foreground checkout.
	return len(ap.rejectedFillUntil) >= openAIWSMaxFillRejections || now.Before(ap.rejectedFillUntil[req.fillRejectionKey()])
}

// A scoped snapshot in lastAcquire contains no dialable headers. Only a
// successful live checkout can supply a scoped fill candidate.
func (p *openAIWSConnPool) ensureTargetIdleAsync(accountID int64, live ...openAIWSAcquireRequest) {
	if p == nil || accountID <= 0 || p.closed.Load() {
		return
	}
	ap, ok := p.getAccountPool(accountID)
	if !ok || ap == nil {
		return
	}
	ap.mu.Lock()
	defer ap.mu.Unlock()
	if p.closed.Load() || ap.lastAcquire == nil || ap.prewarmActive {
		return
	}
	req := *ap.lastAcquire
	if len(live) > 0 {
		req = live[0]
	} else if req.fillTarget != "" {
		return
	}
	if req.Account == nil || req.Account.ID != accountID || req.WSURL == "" || !openAIWSFillHeadersAllowed(req.Headers) {
		return
	}
	now := time.Now()
	if now.Before(ap.prewarmUntil) || p.shouldSuppressPrewarmLocked(ap, now) {
		return
	}
	if !sameOpenAIWSPrewarmTarget(req, *ap.lastAcquire) {
		recordOpenAIWSEdgeAction("fill_target_changed")
		return
	}
	limit := p.effectiveMaxConnsByAccount(req.Account)
	need := p.fillNeedLocked(ap, req.fillTarget, limit, 0)
	if need == 0 {
		return
	}
	if req.fillTarget != "" {
		// Unknown/private identities, stale credentials and OAuth without
		// precise attribution are never used for speculative work.
		if p.fillService == nil || p.fillService.accountRepo == nil || len(req.oauthReuseScope) != 2*sha256.Size ||
			req.openAIWSFillTarget(req.localHandshakeCompatibility()) != req.fillTarget ||
			(req.Account.IsOpenAIOAuth() && (req.fillGuard.registry == nil || req.fillGuard.key == (openAIWSEdgeBackoffKey{}))) {
			recordOpenAIWSEdgeAction("fill_auth_changed")
			return
		}
		if ap.fillRestrictedLocked(req, now) || req.fillGuard.blocked() {
			recordOpenAIWSEdgeAction("fill_blocked")
			return
		}
	}
	req = cloneOpenAIWSAcquireRequest(req)
	req.BeforeFreshDial = nil
	req.HeadersFactory = nil
	req.captureUnauthorizedAttempt = nil
	req.onUnauthorized = nil
	req.backgroundFill = true
	req.edgeConfirm, req.edgeProbe = false, false
	if req.fillTarget != "" {
		req.PreferredConnID = ""
		route := NewOpenAIWSProtocolResolver(p.cfg).Resolve(req.Account)
		if route.Transport != OpenAIUpstreamTransportResponsesWebsocketV2 {
			recordOpenAIWSEdgeAction("fill_target_changed")
			return
		}
		req.fillRoute = route.Reason
		// Never retain a request's bearer in the worker. The authenticated
		// service supplies current credentials immediately before each dial.
		req.Headers.Del("Authorization")
		req.Account = &Account{ID: accountID, Type: req.Account.Type, Platform: req.Account.Platform, Concurrency: req.Account.Concurrency}
	}
	ctx, cancel := context.WithCancel(context.Background())
	ap.fill = &openAIWSFill{target: req.fillTarget, limit: limit, ctx: ctx, cancel: cancel, done: make(chan struct{})}
	ap.prewarmActive = true
	ap.prewarmUntil = now.Add(p.prewarmCooldown())
	ap.creating++
	p.metrics.scaleUpTotal.Add(1)
	go p.prewarmConns(accountID, req, need, ap.generation)
}

// A background checkout never runs a foreground authentication closure.
// Resolve from the current durable account, then require the actual dial key
// (including the credential revision) to still match the admitted socket.
func (p *openAIWSConnPool) openAIWSFillAuth(ctx context.Context, req openAIWSAcquireRequest, headers http.Header) (http.Header, *Account, error) {
	s := p.fillService
	if s == nil {
		return nil, nil, errOpenAIWSFillAuthChanged
	}
	if headers == nil {
		headers = make(http.Header)
	}
	a := req.Account
	if a.Type == AccountTypeAPIKey {
		key := a.GetCredential("api_key")
		if key == "" {
			return nil, nil, errOpenAIWSFillAuthChanged
		}
		headers.Set("Authorization", "Bearer "+key)
		return headers, a, nil
	}
	if !a.IsOpenAIOAuth() || !canRecoverOpenAIOAuth(a) || s.openAITokenProvider == nil {
		return nil, nil, errOpenAIWSFillAuthChanged
	}
	updated, owner, err := s.refreshOpenAIWSAuthHeaders(ctx, a, headers)
	if err != nil {
		return nil, nil, err
	}
	// The token provider may have read a more recent account during auth.
	if !req.fillEligibility.allows(s, owner) || !sameOpenAIModelAttemptRoute(a, owner) ||
		codexWireTLSProfileName(a) != codexWireTLSProfileName(owner) {
		return nil, nil, errOpenAIWSFillAuthChanged
	}
	return updated, owner, nil
}

func (p *openAIWSConnPool) openAIWSFillAccount(ctx context.Context, req openAIWSAcquireRequest) (*Account, error) {
	s := p.fillService
	if req.fillTarget == "" {
		return req.Account, nil
	}
	if s == nil || s.accountRepo == nil {
		return nil, errOpenAIWSFillAuthChanged
	}
	a, err := s.accountRepo.GetByID(ctx, req.Account.ID)
	if err != nil || a == nil || a.ID != req.Account.ID || a.Platform != req.Account.Platform ||
		a.Type != req.Account.Type || !req.fillEligibility.allows(s, a) || a.Concurrency != req.Account.Concurrency ||
		resolveAccountProxyURL(a) != req.ProxyURL || (a.ProxyID != nil && a.Proxy == nil) {
		return nil, errOpenAIWSFillAuthChanged
	}
	route := NewOpenAIWSProtocolResolver(p.cfg).Resolve(a)
	if route.Transport != OpenAIUpstreamTransportResponsesWebsocketV2 || route.Reason != req.fillRoute {
		return nil, errOpenAIWSFillTargetChanged
	}
	url, err := s.buildOpenAIResponsesWSURL(a)
	if err != nil || url != req.WSURL {
		return nil, errOpenAIWSFillTargetChanged
	}
	return a, nil
}

func (p *openAIWSConnPool) checkFillLocked(ap *openAIWSAccountPool, req openAIWSAcquireRequest, generation uint64, reserved int) error {
	if p.closed.Load() || ap.generation != generation || ap.lastAcquire == nil ||
		!sameOpenAIWSPrewarmTarget(req, *ap.lastAcquire) {
		return errOpenAIWSFillTargetChanged
	}
	if req.fillGuard.blocked() {
		return errOpenAIWSEdgeBackoff
	}
	if p.fillNeedLocked(ap, req.fillTarget, p.effectiveMaxConnsByAccount(req.Account), reserved) == 0 {
		return errOpenAIWSFillNoDemand
	}
	return nil
}

func (p *openAIWSConnPool) prewarmConns(accountID int64, req openAIWSAcquireRequest, total int, generations ...uint64) {
	ap, ok := p.getAccountPool(accountID)
	if !ok || ap == nil {
		return
	}
	ap.mu.Lock()
	run := ap.fill
	generation := ap.generation
	if len(generations) > 0 {
		generation = generations[0]
	}
	base := context.Background()
	if run != nil {
		base = run.ctx
	}
	reserved := ap.creating > 0
	ap.mu.Unlock()
	defer func() {
		ap.mu.Lock()
		if reserved {
			ap.creating--
		}
		if run != nil {
			run.cancel()
			ap.fill = nil
			close(run.done)
		}
		ap.prewarmActive = false
		ap.signalChangedLocked()
		ap.mu.Unlock()
	}()
	req.backgroundFill = true
	for i := 0; i < total; i++ {
		ap.mu.Lock()
		invalid := ap.generation != generation || ap.lastAcquire == nil || !sameOpenAIWSPrewarmTarget(req, *ap.lastAcquire)
		if invalid && ap.lastAcquire == nil && ap.generation == generation && reserved {
			ap.prewarmFails++
			ap.prewarmFailAt = time.Now()
		}
		ap.mu.Unlock()
		if invalid {
			recordOpenAIWSReuseMiss("target_changed")
			recordOpenAIWSEdgeAction("fill_target_changed")
			return
		}
		if base.Err() != nil || p.closed.Load() {
			recordOpenAIWSEdgeAction("fill_canceled")
			return
		}
		if req.fillGuard.blocked() {
			recordOpenAIWSEdgeAction("fill_blocked")
			return
		}
		ctx, cancel := context.WithTimeout(base, p.dialTimeout()+openAIWSConnPrewarmExtraDelay)
		actual, err := p.openAIWSFillAccount(ctx, req)
		var conn *openAIWSConn
		if err == nil {
			dialReq := req
			dialReq.Account = actual
			conn, err = p.dialConnBeforeOpen(ctx, dialReq, func(dialCtx context.Context) error {
				ap.mu.Lock()
				defer ap.mu.Unlock()
				if err := dialCtx.Err(); err != nil {
					return err
				}
				return p.checkFillLocked(ap, req, generation, 1)
			})
		}
		// Parse upstream input outside the pool lock. Only the confirmed
		// edge-rejection branch below can apply this deadline.
		var retryUntil time.Time
		if err != nil && req.fillTarget != "" && ctx.Err() == nil {
			now := time.Now()
			retryUntil = now.Add(openAIWSFillRejectionDelay(err, now))
		}
		ap.mu.Lock()
		if reserved {
			ap.creating--
			reserved = false
		}
		if err == nil {
			if err = ctx.Err(); err == nil {
				err = p.checkFillLocked(ap, req, generation, 0)
			}
			if err == nil && (conn.isClosed() || conn.isUnusable()) {
				err = errOpenAIWSConnClosed
			}
		}
		cancel()
		if base.Err() != nil {
			err = base.Err()
		}
		if ap.generation != generation || ap.lastAcquire == nil || !sameOpenAIWSPrewarmTarget(req, *ap.lastAcquire) {
			err = errOpenAIWSFillTargetChanged
		}
		if err != nil {
			switch {
			case errors.Is(err, errOpenAIWSFillTargetChanged):
				recordOpenAIWSReuseMiss("target_changed")
				recordOpenAIWSEdgeAction("fill_target_changed")
			case errors.Is(err, errOpenAIWSFillAuthChanged):
				recordOpenAIWSEdgeAction("fill_auth_changed")
			case errors.Is(err, errOpenAIWSEdgeBackoff):
				recordOpenAIWSEdgeAction("fill_blocked")
			case errors.Is(err, errOpenAIWSFillNoDemand):
				recordOpenAIWSEdgeAction("fill_no_demand")
			case errors.Is(err, context.Canceled):
				recordOpenAIWSEdgeAction("fill_canceled")
			case openAIWSEdgeBackoffEligibleFailure(err):
				if req.fillTarget != "" {
					if ap.rejectedFillUntil == nil {
						ap.rejectedFillUntil = make(map[openAIWSEdgeBackoffKey]time.Time)
					}
					key := req.fillRejectionKey()
					until := time.Now().Add(openAIWSPrewarmFailureWindow)
					if retryUntil.After(until) {
						until = retryUntil
					}
					if until.After(ap.rejectedFillUntil[key]) {
						ap.rejectedFillUntil[key] = until
					}
				}
				recordOpenAIWSEdgeAction("fill_edge_rejected")
			default:
				ap.prewarmFails++
				ap.prewarmFailAt = time.Now()
				recordOpenAIWSEdgeAction("fill_failed")
			}
			ap.mu.Unlock()
			if conn != nil {
				conn.abort()
			}
			return
		}
		conn.observeFillAdmission(&processOpenAIWSPool)
		ap.conns[conn.id] = conn
		ap.prewarmFails = 0
		ap.prewarmFailAt = time.Time{}
		recordOpenAIWSEdgeAction("fill_admitted")
		if i+1 < total && p.checkFillLocked(ap, req, generation, 0) == nil {
			ap.creating++
			p.metrics.scaleUpTotal.Add(1)
			reserved = true
		}
		ap.signalChangedLocked()
		ap.mu.Unlock()
		if !reserved {
			return
		}
	}
}

// Classify a foreground miss once at checkout exit. More specific failures
// on otherwise compatible sockets win over co-resident unrelated users.
func openAIWSConnMismatch(conn *openAIWSConn, req openAIWSAcquireRequest, match openAIWSHandshakeCompatibilityKey) string {
	if conn == nil || conn.isClosed() || conn.isUnusable() || conn.cookieDraining.Load() || conn.cookieExpired(time.Now()) {
		return "stale"
	}
	got := conn.effectiveHandshakeCompatibility()
	switch {
	case conn.matchesHandshakeCompatibility(match):
		if conn.isLeased() {
			return "busy"
		}
		return "routing_affinity"
	case got.sessionGeneration != match.sessionGeneration:
		return "stale"
	case conn.reuseModelProtocol != "" && req.reuseModelProtocol != "" && req.reuseModelProtocol != conn.reuseModelProtocol:
		return "model_protocol"
	case got.cookieGeneration != match.cookieGeneration ||
		(conn.reuseScope != "" && conn.reuseScope == req.oauthReuseScope && got.oauthReuseScope != match.oauthReuseScope):
		return "credential_revision"
	default:
		return "identity"
	}
}

func openAIWSReuseMissLocked(ap *openAIWSAccountPool, req openAIWSAcquireRequest, match openAIWSHandshakeCompatibilityKey, evicted bool) string {
	if req.ForceNewConn {
		return "forced_new"
	}
	reason := "empty"
	if evicted {
		reason = "stale"
	}
	priority := func(s string) int {
		switch s {
		case "busy":
			return 6
		case "routing_affinity":
			return 5
		case "credential_revision":
			return 4
		case "model_protocol":
			return 3
		case "stale":
			return 2
		case "identity":
			return 1
		default:
			return 0
		}
	}
	for _, c := range ap.conns {
		why := openAIWSConnMismatch(c, req, match)
		if priority(why) > priority(reason) {
			reason = why
		}
		if reason == "busy" {
			break
		}
	}
	if reason == "empty" && ap.creating > 0 {
		return "busy"
	}
	return reason
}
