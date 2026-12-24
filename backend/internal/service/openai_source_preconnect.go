package service

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"

	"github.com/Wei-Shaw/sub2api/internal/pkg/codextransport"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/tidwall/gjson"
	"golang.org/x/net/http/httpguts"
)

// The caller has not accepted the downstream WebSocket yet. Returning the
// actual 426 lets Codex rebuild its first request using its HTTP transport.
var ErrCodexSourceUpgradeRequired = errors.New("upstream rejected the Codex WebSocket upgrade")

const sourcePreconnectionKey = "openai_codex_source_preconnection"

// CodexSourcePreconnectModel returns an untrusted routing hint, never an
// authorization. Only the original root thread's first speculative handshake
// can use this path. Ordinary clients still start with first-frame admission.
func (s *OpenAIGatewayService) CodexSourcePreconnectModel(c *gin.Context) string {
	if s == nil || s.cfg == nil || !s.cfg.Gateway.OpenAIWS.SourcePreconnectEnabled || !s.cfg.Gateway.OpenAIWS.ModeRouterV2Enabled || c == nil || c.Request == nil {
		return ""
	}
	r := c.Request
	h := r.Header
	if r.Method != http.MethodGet || r.ProtoMajor != 1 || r.ProtoMinor != 1 || len(h.Values("Origin")) != 0 ||
		!httpguts.HeaderValuesContainsToken(h.Values("Connection"), "upgrade") ||
		len(h.Values("Upgrade")) != 1 || !strings.EqualFold(h.Get("Upgrade"), "websocket") ||
		len(h.Values("Sec-WebSocket-Version")) != 1 || h.Get("Sec-WebSocket-Version") != "13" ||
		len(h.Values("Sec-WebSocket-Key")) != 1 ||
		(!IsCodexSourceBuildHTTPIdentity(h) && !codexReleasePreconnectIdentity(h)) {
		return ""
	}
	key, err := base64.StdEncoding.DecodeString(h.Get("Sec-WebSocket-Key"))
	if err != nil || len(key) != 16 {
		return ""
	}
	for _, name := range []string{openAIWSTurnStateHeader, "x-openai-subagent", "x-openai-memgen-request", "x-codex-parent-thread-id", "conversation_id", "session_id"} {
		if len(h.Values(name)) != 0 {
			return ""
		}
	}
	for _, name := range []string{openAIWSTurnMetadataHeader, "session-id", "thread-id", openAIWSWindowIDHeader} {
		if len(h.Values(name)) != 1 || h.Get(name) == "" {
			return ""
		}
	}
	session := h.Get("session-id")
	if len(session) != 36 || uuid.Validate(session) != nil || session != h.Get("thread-id") {
		return ""
	}
	raw := h.Get(openAIWSTurnMetadataHeader)
	// Bound the optional early handshake. Larger metadata is still
	// accepted by the ordinary first-frame path.
	if len(raw) > 8*1024 || !gjson.Valid(raw) {
		return ""
	}
	meta := gjson.Parse(raw)
	seen := map[string]bool{}
	unique := true
	meta.ForEach(func(k, v gjson.Result) bool {
		if seen[k.Str] {
			unique = false
			return false
		}
		seen[k.Str] = true
		return true
	})
	if !unique || !meta.IsObject() || meta.Get("request_kind").Str != "prewarm" ||
		meta.Get("history_initialization").Str != "new" || meta.Get("thread_source").Str != "user" ||
		meta.Get("turn_id").Raw != `""` || meta.Get("agent_name").Str != "/root" ||
		meta.Get("window_number").Raw != "0" || meta.Get("window_id").Str != h.Get(openAIWSWindowIDHeader) ||
		meta.Get("session_id").Str != session || meta.Get("thread_id").Str != session ||
		meta.Get("previous_response_id").Exists() || meta.Get("parent_thread_id").Exists() ||
		meta.Get("parent_turn_id").Exists() || meta.Get("forked_from_thread_id").Exists() ||
		meta.Get("forked_from_ordinal_exclusive").Exists() {
		return ""
	}
	model := meta.Get("model").Str
	if h.Get("Version") == "0.180.0" && (meta.Get("sampling_request_id").Exists() || meta.Get("predecessor_response_ids").Exists()) {
		return ""
	}
	if strings.TrimSpace(model) != model {
		return ""
	}
	return model
}

type sourceHandshakeBinding struct {
	scope                openAIWSSessionScope
	keyID, userID        int64
	model, mode, session string
	tlsProfile           string
	owner                openAIOAuthOwner
	digest               [sha256.Size]byte
}

func sourceHandshakeDigest(headers http.Header, url, proxy string, account *Account) [sha256.Size]byte {
	if account == nil {
		return [sha256.Size]byte{}
	}
	// Do not retain bearer tokens or proxy credentials in the waiting handle.
	b, err := json.Marshal([]any{headers, url, proxy, account.ProxyID, openAIRefreshFingerprint(account), account.GetCredentialAsInt64("_token_version")})
	if err != nil {
		return [sha256.Size]byte{}
	}
	return sha256.Sum256(b)
}

func sourceHandshakeIdentity(c *gin.Context, account *Account, model, mode string, frame []byte) sourceHandshakeBinding {
	raw, _ := c.Get("api_key")
	key, ok := raw.(*APIKey)
	if !ok || key == nil || key.ID <= 0 || key.UserID <= 0 || key.User == nil || key.User.ID != key.UserID {
		return sourceHandshakeBinding{}
	}
	scope := resolveOpenAIWSSessionScope(c, account, frame)
	identity := openAIWSExecutionIdentity(c, frame)
	if scope.Ephemeral || identity.ClientThreadID == "" || identity.ClientThreadID != identity.ClientSessionID || identity.ClientThreadID != c.GetHeader("thread-id") {
		return sourceHandshakeBinding{}
	}
	return sourceHandshakeBinding{scope: scope, keyID: key.ID, userID: key.UserID, model: model, mode: mode, session: identity.ClientThreadID,
		tlsProfile: codexWireTLSProfileName(account), owner: openAIOAuthOwnerForAccount(account)}
}

// CodexSourcePreconnection owns a handshake only. There is no request body
// or writer on this handle. Cancel, timeout, rejection and handoff race for
// exclusive ownership. A late Close cannot touch a transferred connection.
type CodexSourcePreconnection struct {
	once     sync.Once
	pending  *sync.Map
	lifetime context.Context
	cancel   context.CancelFunc
	binding  sourceHandshakeBinding
	dial     openAIWSPassthroughDialResult
	lease    *openAIWSConnLease
}

func (p *CodexSourcePreconnection) releaseScope() {
	if p.pending != nil {
		p.pending.CompareAndDelete(p.binding.scope, p)
	}
}

func (p *CodexSourcePreconnection) discard() {
	if p.lease != nil {
		p.lease.MarkBroken()
		p.lease.Release()
	}
	if p.dial.conn != nil {
		_ = p.dial.conn.Close()
	}
}

func (p *CodexSourcePreconnection) Close() {
	if p != nil {
		p.once.Do(func() {
			defer p.releaseScope()
			if p.cancel != nil {
				p.cancel()
			}
			p.discard()
		})
	}
}

func (s *OpenAIGatewayService) sourcePreconnectAvailable(scope openAIWSSessionScope) bool {
	if scope.Session == "" || scope.Ephemeral {
		return false
	}
	openAIWSSessionRegistryMu.Lock()
	defer openAIWSSessionRegistryMu.Unlock()
	state := s.openAIWSSessionStateLocked(scope)
	return state.reason == "" && !state.prewarmStarted && state.generation == 0
}

// PreconnectCodexSourceWebSocket is called only after the caller has verified
// an exclusive route, eligibility and concurrent capacity. It never sends
// response.create. The original admission path must still process the frame.
func (s *OpenAIGatewayService) PreconnectCodexSourceWebSocket(ctx context.Context, c *gin.Context, account *Account, model string) (*CodexSourcePreconnection, error) {
	if model == "" || s.CodexSourcePreconnectModel(c) != model || !isCodexOAuthAccount(account) ||
		account.ID <= 0 || !account.IsSchedulable() || account.IsOpenAIAgentIdentity() ||
		account.GetChatGPTAccountID() == "" || account.GetChatGPTUserID() == "" ||
		s.openAICookieWSModeConfigured() || (s.pluginManager != nil && s.pluginManager.ShouldRouteOpenAIOAuth(account)) ||
		normalizeOpenAIModelForUpstream(account, account.GetMappedModel(model)) != model ||
		openAIModelCooldownFailure(account, model) != nil {
		return nil, nil
	}
	if _, ok := c.Get(sourcePreconnectionKey); ok {
		return nil, nil
	}
	// Only the exact 0.180.0 exec handshake may use either transport.
	// Keep 0.177.3 restricted to its existing Rust route. The header tuple
	// is a hint only, after the handler's authorization and capacity checks.
	switch c.GetHeader("Version") {
	case "0.180.0":
		if !s.usesPinnedCodexProfile(account) {
			return nil, nil
		}
	case "0.177.3":
		if !rustCodexTarget(account, http.Header{"Session-Id": {codexTransportSession(c, account, extractClientSessionID(c.Request.Header))}}) {
			return nil, nil
		}
	}
	// Sticky admission is also mandatory for the Go-only deployment.
	// Redis route ownership is an additional check when rollout is configured.
	if (c.GetHeader("Version") == "0.180.0" || codextransport.SessionStoreEnabled()) &&
		s.deferLegacyCodexPreconnect(ctx, c, account, codextransport.HasStoredSession) {
		return nil, nil
	}
	decision := s.getOpenAIWSProtocolResolver().Resolve(account)
	mode := account.ResolveOpenAIResponsesWebSocketV2Mode(s.cfg.Gateway.OpenAIWS.IngressModeDefault)
	if decision.Transport != OpenAIUpstreamTransportResponsesWebsocketV2 || (mode != OpenAIWSIngressModeCtxPool && mode != OpenAIWSIngressModePassthrough) {
		return nil, nil
	}
	view := c.Copy()
	view.Request = c.Request.Clone(ctx)
	defer stageCodexHTTPClientSession(view, account, nil)()
	p := &CodexSourcePreconnection{binding: sourceHandshakeIdentity(view, account, model, mode, nil)}
	if p.binding.keyID == 0 || !s.sourcePreconnectAvailable(p.binding.scope) {
		return nil, nil
	}
	// Two upgrades can pass the sticky lookup before either has a first
	// frame. Only one may hold a speculative connection for this scope.
	initial := c.GetHeader("Version") == "0.180.0"
	if initial {
		p.pending = &s.openaiWSPreconnecting
		if _, busy := p.pending.LoadOrStore(p.binding.scope, p); busy {
			return nil, nil
		}
		defer func() {
			if p.lifetime == nil {
				p.releaseScope()
			}
		}()
	}
	dialCtx, cancel := context.WithTimeout(ctx, s.openAIWSAcquireTimeout())
	defer cancel()
	token, _, err := s.GetAccessToken(dialCtx, account)
	if err != nil {
		return nil, err
	}
	url, err := s.buildOpenAIResponsesWSURL(account)
	if err != nil {
		return nil, err
	}
	if codextransport.SessionStoreEnabled() {
		reserve := reserveCodexProfile(view, false)
		if initial {
			// A different process or normal turn may win between the
			// read-only check and this point. Defer instead of reusing it.
			reserve = func(id int64, scoped string) error {
				release, err := codextransport.ReserveNewSession(dialCtx, id, scoped)
				if err == nil {
					view.Set(codexAdmissionKey, codexAdmissionProfile{account: id, session: scoped, release: release})
				}
				return err
			}
		}
		if !reserveCodexPreconnect(dialCtx, view, account, p.binding, reserve) {
			return nil, nil
		}
	}
	s.codexWireProfileForRequest(view, account, nil)
	// Apply the same per-account projection as the post-admission path,
	// using only the actual handshake evidence available at this point.
	if codexFingerprintConvergenceEnabled(codexAccountIdentitySource(view, account)) {
		stageCodexFingerprintIDs(view, resolveCodexFingerprintIDsForRawBody(view, account, nil, nil))
	}
	h, _, err := s.buildOpenAIWSHeaders(dialCtx, view, account, token, decision, true, "", view.GetHeader(openAIWSTurnMetadataHeader), view.GetHeader("session-id"), model, "")
	if err != nil {
		return nil, err
	}
	h.Del(openAIWSTurnStateHeader)
	var rejection *openAIWSDialError
	switch mode {
	case OpenAIWSIngressModePassthrough:
		p.dial, err = s.dialOpenAIWSPassthrough(dialCtx, view, account, url, h, model, model, nil, nil)
		rejection = p.dial.dialErr
		p.binding.digest = p.dial.handshakeDigest
	case OpenAIWSIngressModeCtxPool:
		proxy := resolveAccountProxyURL(account)
		req := openAIWSAcquireRequest{reuseModelProtocol: hashOpenAIWSEdgeDialParts(model, mode), oauthReuseScope: openAIWSOAuthReuseScope(c, account, url, proxy, model, mode), preconnect: true, ForceNewConn: true, Account: account, WSURL: url, ProxyURL: proxy, Headers: h,
			captureUnauthorizedAttempt: &openAIWSUnauthorizedAttemptCapture{resolve: s.openAIInferenceAuthAttemptAccount},
			HeadersFactory: func(ctx context.Context, headers http.Header) (http.Header, *Account, error) {
				sent, owner, e := s.refreshOpenAIWSAuthHeaders(ctx, account, headers)
				if e == nil {
					p.binding.digest = sourceHandshakeDigest(sent, url, proxy, owner)
				}
				return sent, owner, e
			}}
		p.lease, err = s.acquireOpenAIWSWithAuthRecovery(dialCtx, s.getOpenAIWSConnPool(), &req)
		errors.As(err, &rejection)
	}
	if err != nil {
		p.Close()
		if errors.Is(err, errOpenAIWSConnQueueFull) {
			return nil, nil
		}
		if rejection != nil && rejection.StatusCode == http.StatusUpgradeRequired {
			s.markOpenAIWSSessionDisabled(p.binding.scope, "upgrade_required")
			return nil, ErrCodexSourceUpgradeRequired
		}
		return nil, err
	}
	if err = ctx.Err(); err != nil {
		p.Close()
		return nil, err
	}

	// Bound ownership even if a client never sends a first frame. The request
	// context remains live for the downstream WS, unlike the dial context.
	p.lifetime, p.cancel = context.WithTimeout(ctx, ResolveOpenAIWSClientFirstMessageTimeout(s.cfg))
	context.AfterFunc(p.lifetime, p.Close)
	c.Set(sourcePreconnectionKey, p)
	return p, nil
}

// Codex may claim the prewarm upgrade for an actual turn during an OAuth
// refresh. A turn that started after the handshake must not be projected onto
// the earlier upgrade. Retain the real frame's device, session, thread and
// window for full binding verification. Never edit the staged frame identity.
func (s *OpenAIGatewayService) applyCodexWSHandshakeIdentity(c *gin.Context, account *Account, model string, headers http.Header) {
	ids := stagedCodexFingerprintIDs(c, account)
	if ids != nil && !ids.prewarmWithoutTurn && model != "" {
		if p := pendingSourcePreconnection(c); p != nil && p.lifetime.Err() == nil &&
			p.binding.scope.AccountID == account.ID && p.binding.model == model && s.CodexSourcePreconnectModel(c) == model {
			handshake := *ids
			handshake.prewarmWithoutTurn = true
			handshake.turnID = ""
			handshake.turnStartedAtUnixMs = 0
			ids = &handshake
		}
	}
	applyCodexFingerprintHeaders(headers, ids)
}

func pendingSourcePreconnection(c *gin.Context) *CodexSourcePreconnection {
	if c == nil {
		return nil
	}
	raw, _ := c.Get(sourcePreconnectionKey)
	p, _ := raw.(*CodexSourcePreconnection)
	return p
}

func (s *OpenAIGatewayService) takeSourcePoolPreconnection(ctx context.Context, c *gin.Context, req openAIWSAcquireRequest, model string, frame []byte) *openAIWSConnLease {
	// A stale affinity hint may force a regular acquisition. A private
	// reservation must not consume the last slot while we wait for it.
	if req.ForceNewConn || req.ForcePreferredConn || req.PreferredConnID != "" {
		pendingSourcePreconnection(c).Close()
		return nil
	}
	pre := s.takeSourcePreconnection(ctx, c, req.Account, model, OpenAIWSIngressModeCtxPool, req.WSURL, req.Headers, frame)
	if pre == nil {
		return nil
	}
	return pre.lease
}

// Called at the ordinary dial site only after validation, routing and slot
// acquisition. A mismatch consumes and closes the provisional socket, then
// falls through to the normal dial with the selected account's credentials.
func (s *OpenAIGatewayService) takeSourcePreconnection(ctx context.Context, c *gin.Context, account *Account, model, mode, url string, h http.Header, frame []byte) *CodexSourcePreconnection {
	p := pendingSourcePreconnection(c)
	if p == nil {
		return nil
	}
	var taken *CodexSourcePreconnection
	p.once.Do(func() {
		defer p.releaseScope()
		defer p.cancel()
		binding := sourceHandshakeIdentity(c, account, model, mode, frame)
		binding.digest = sourceHandshakeDigest(h, url, resolveAccountProxyURL(account), account)
		if p.lifetime.Err() != nil || ctx.Err() != nil || openAIWSSessionGeneration(ctx) != 0 || !s.sourcePreconnectAvailable(binding.scope) ||
			binding != p.binding || binding.digest == ([sha256.Size]byte{}) ||
			gjson.GetBytes(frame, "previous_response_id").Exists() || gjson.GetBytes(frame, "background").Bool() ||
			gjson.GetBytes(frame, "model").Str != model || (p.lease != nil && !p.lease.commitPreconnect()) {
			p.discard()
			return
		}
		taken = p
	})
	return taken
}
