package service

import (
	"context"
	"crypto/sha256"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
)

const (
	OpenAIWSNewPoolExtraKey = "openai_ws_new_pool"
	openAIWSReuseIdleTTL    = 5 * time.Minute
)

// Default to the reserve pool for OpenAI OAuth, independent of plan metadata.
func (a *Account) useOpenAIWSNewPool() bool {
	if a == nil || !a.IsOpenAI() || (!a.IsOpenAIOAuthLike() && !a.IsOpenAIApiKey()) ||
		a.IsOpenAIAgentIdentity() || a.IsOpenAIPersonalAccessToken() || a.IsOpenAIWSForceHTTPEnabled() {
		return false
	}
	if enabled, ok := a.Extra[OpenAIWSNewPoolExtraKey].(bool); ok {
		return enabled
	}
	return a.IsOpenAIOAuth()
}

// Only the authenticated upstream route is common to unassigned sockets.
// The upgrade cannot be edited later. Keep stable session data in the normal
// response.create metadata and bind the pool's full identity on first checkout.
func (r *openAIWSAcquireRequest) enableReserve(c *gin.Context, session string) {
	r.reserveRoute, r.reserveSession = "", ""
	if !r.Account.useOpenAIWSNewPool() || c == nil || session == "" || r.CookieWarmup ||
		r.Account.ResolveOpenAIResponsesWebSocketV2Mode(OpenAIWSIngressModeCtxPool) != OpenAIWSIngressModeCtxPool ||
		r.Headers.Get(openAICookieWSGenerationHeader) != "" || r.Headers.Get("Cookie") != "" ||
		r.Headers.Get("X-Oai-Attestation") != "" || r.Account.IsHeaderOverrideEnabled() {
		return
	}
	key := getAPIKeyFromContext(c)
	group, ok := openAIWSEffectiveGroupID(key)
	if !ok || key == nil || key.ID <= 0 || key.UserID <= 0 {
		return
	}
	r.reserveRoute = r.reserveRouteKey(r.Headers)
	if r.reserveRoute == "" {
		return
	}
	r.reserveSession = hashOpenAIWSEdgeDialParts(strconv.FormatInt(key.UserID, 10), strconv.FormatInt(key.ID, 10), strconv.FormatInt(group, 10), session)
}

func (r openAIWSAcquireRequest) reserveRouteKey(h http.Header) string {
	auth := h.Get("Authorization")
	if !strings.HasPrefix(auth, "Bearer ") || strings.TrimSpace(auth[7:]) == "" {
		return ""
	}
	workspace := h.Get("Chatgpt-Account-Id")
	if r.Account.IsOpenAIOAuthLike() && (workspace == "" || workspace != r.Account.GetChatGPTAccountID()) {
		return ""
	}
	revision := openAICredentialAttemptDigest(r.Account)
	if revision == ([sha256.Size]byte{}) {
		return ""
	}
	return hashOpenAIWSEdgeDialParts(strconv.FormatInt(r.Account.ID, 10), r.Account.Type, r.WSURL, r.ProxyURL, string(revision[:]),
		auth, workspace, h.Get("OpenAI-Beta"), h.Get("X-OpenAI-Fedramp"), codexWireTLSProfileName(r.Account))
}

// Preserve only connection-wide protocol choices, including explicit empty
// exclusion fields. No request callbacks or session headers survive here.
func (r openAIWSAcquireRequest) reserveTemplate() *openAIWSAcquireRequest {
	h := make(http.Header)
	for _, name := range []string{"OpenAI-Beta", "X-OpenAI-Fedramp", "X-Codex-Beta-Features", codexExcludeStreamFields, codexExcludeResponse} {
		for _, value := range r.Headers.Values(name) {
			h.Add(name, value)
		}
	}
	return &openAIWSAcquireRequest{Account: r.Account, WSURL: r.WSURL, ProxyURL: r.ProxyURL,
		Headers: h, reserveRoute: r.reserveRoute}
}

func (s *OpenAIGatewayService) loadWSReserveAccount(ctx context.Context, id int64) (*Account, error) {
	a, err := s.accountRepo.GetByID(ctx, id)
	if err != nil || a == nil || a.ID != id || !a.IsSchedulable() || !a.useOpenAIWSNewPool() ||
		a.ResolveOpenAIResponsesWebSocketV2Mode(OpenAIWSIngressModeCtxPool) != OpenAIWSIngressModeCtxPool ||
		a.IsOpenAITokenExpired() || a.IsHeaderOverrideEnabled() || a.IsSyntheticUITest() ||
		s.getOpenAIWSProtocolResolver().Resolve(a).Transport != OpenAIUpstreamTransportResponsesWebsocketV2 {
		return nil, errors.New("ws reserve unavailable")
	}
	return a, nil
}

func (p *openAIWSConnPool) dialReserve(ctx context.Context, r openAIWSAcquireRequest) (*openAIWSConn, error) {
	if p.loadReserveAccount != nil {
		a, err := p.loadReserveAccount(ctx, r.Account.ID)
		if err != nil {
			return nil, err
		}
		if !sameOpenAIModelAttemptRoute(r.Account, a) || resolveAccountProxyURL(a) != r.ProxyURL ||
			p.effectiveMaxConnsByAccount(a) < p.effectiveMaxConnsByAccount(r.Account) {
			return nil, errors.New("ws reserve route changed")
		}
		r.Account = a
	}
	if r.Account.ProxyID != nil && (r.Account.Proxy == nil || !r.Account.Proxy.IsActive() || r.Account.Proxy.IsExpired(time.Now())) {
		return nil, errors.New("ws reserve proxy unavailable")
	}
	token := r.Account.GetOpenAIAccessToken()
	if r.Account.IsOpenAIApiKey() {
		token = r.Account.GetOpenAIApiKey()
	}
	if token == "" {
		return nil, errors.New("ws reserve missing credentials")
	}
	r.Headers.Set("Authorization", "Bearer "+token)
	setOpenAIChatGPTAccountHeaders(r.Headers, r.Account)
	if r.reserveRouteKey(r.Headers) != r.reserveRoute {
		return nil, errors.New("ws reserve credentials changed")
	}
	return p.dialConn(ctx, r)
}

// All transitions between unassigned, leased and reusable occur in the
// account pool. An adopted socket is never returned to the unassigned set.
func (ap *openAIWSAccountPool) takeReserveLocked(req openAIWSAcquireRequest, key openAIWSHandshakeCompatibilityKey, now time.Time) *openAIWSConn {
	if req.reserveRoute == "" || req.reserveSession == "" || req.skipReserve || req.ForcePreferredConn || req.sessionGeneration != 0 {
		return nil
	}
	for _, conn := range ap.conns {
		if conn == nil || !conn.reserveFree {
			continue
		}
		dial := conn.handshakeCompatibility
		if dial.reserveRoute != req.reserveRoute || dial.betaFeatures != key.betaFeatures ||
			dial.excludeStreamFields != key.excludeStreamFields || dial.excludeResponse != key.excludeResponse ||
			conn.age(now) >= openAIWSConnMaxAge || !conn.tryAcquire() {
			continue
		}
		conn.reserveFree = false
		conn.reserveBinding = &key
		conn.routingAffinity = normalizeOpenAIWSRoutingAffinity(req.Headers)
		return conn
	}
	return nil
}

func (ap *openAIWSAccountPool) spareCountLocked(route string) int {
	n := 0
	for _, conn := range ap.conns {
		if conn != nil && conn.reserveFree && conn.handshakeCompatibility.reserveRoute == route && !conn.isClosed() && !conn.isUnusable() {
			n++
		}
	}
	return n
}

func (ap *openAIWSAccountPool) pauseReserveLocked(err error, now time.Time) {
	delay := time.Minute
	var dial *openAIWSDialError
	if errors.As(err, &dial) {
		if suggested := retryAfter(dial.ResponseHeaders, now); suggested > delay {
			delay = suggested
		}
	}
	if until := now.Add(delay); until.After(ap.reservePauseUntil) {
		ap.reservePauseUntil = until
	}
}

func (p *openAIWSConnPool) reserveLimits() (int, int) {
	if p.cfg == nil {
		return 0, 0
	}
	ws := &p.cfg.Gateway.OpenAIWS
	return min(ws.ReserveMinIdle, ws.ReserveMaxIdle), ws.ReserveMaxIdle
}

func (p *openAIWSConnPool) reserveExpired(c *openAIWSConn, now time.Time) bool {
	if c.handshakeCompatibility.reserveRoute == "" {
		return false
	}
	if c.reserveFree {
		return c.age(now) >= openAIWSConnMaxAge
	}
	ttl := openAIWSReuseIdleTTL
	if p.cfg != nil && p.cfg.Gateway.OpenAIWS.ReuseIdleSeconds > 0 {
		ttl = time.Duration(p.cfg.Gateway.OpenAIWS.ReuseIdleSeconds) * time.Second
	}
	return c.idleDuration(now) >= ttl
}

// One speculative handshake at a time. A rejection stops the whole fill,
// even when the remaining deficit is large. Only actual traffic can refresh
// the remembered target after the account is cleared.
func (p *openAIWSConnPool) fillReserve(ap *openAIWSAccountPool, gen uint64, route string) {
	defer func() {
		ap.mu.Lock()
		ap.prewarmActive = false
		ap.signalChangedLocked()
		ap.mu.Unlock()
	}()
	minimum, maximum := p.reserveLimits()
	for range minimum {
		ap.mu.Lock()
		last := ap.lastAcquire
		if p.reserveCtx.Err() != nil || ap.generation != gen || last == nil || last.reserveRoute != route ||
			time.Now().Before(ap.reservePauseUntil) || ap.spareCountLocked(route) >= minimum ||
			len(ap.conns)+ap.creating >= p.effectiveMaxConnsByAccount(last.Account) {
			ap.mu.Unlock()
			return
		}
		req := cloneOpenAIWSAcquireRequest(*last)
		ap.creating++
		ap.mu.Unlock()
		ctx, cancel := context.WithTimeout(p.reserveCtx, p.dialTimeout())
		conn, err := p.dialReserve(ctx, req)
		cancel()
		ap.mu.Lock()
		ap.creating--
		ap.signalChangedLocked()
		current := p.reserveCtx.Err() == nil && ap.generation == gen && ap.lastAcquire != nil && ap.lastAcquire.reserveRoute == route
		failed := err != nil || conn == nil || conn.isClosed() || conn.readerLoopPending()
		if current && failed {
			ap.pauseReserveLocked(err, time.Now())
			recordOpenAIWSRecoveryEvent("reserve_failed")
		}
		if failed || !current || time.Now().Before(ap.reservePauseUntil) || ap.spareCountLocked(route) >= maximum ||
			len(ap.conns)+ap.creating >= p.effectiveMaxConnsByAccount(req.Account) {
			ap.mu.Unlock()
			if conn != nil {
				conn.close()
			}
			return
		}
		conn.reserveFree = true
		ap.conns[conn.id] = conn
		p.metrics.scaleUpTotal.Add(1)
		recordOpenAIWSRecoveryEvent("reserve_created")
		ap.mu.Unlock()
	}
}
