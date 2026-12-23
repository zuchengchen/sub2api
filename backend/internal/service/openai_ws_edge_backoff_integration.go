package service

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/codexwire"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/tidwall/gjson"
)

// This view exists only during the actual fresh dial, after HeadersFactory.
// It must never be stored in the registry or in a delayed prewarm snapshot.
type openAIWSFreshDialInfo struct {
	native          bool
	nativeModel     string
	credentialOwner *Account
	Request         openAIWSAcquireRequest
	Headers         http.Header
	Config          *config.Config
	Dialer          openAIWSClientDialer
}

type openAIWSFreshDialHook func(context.Context, openAIWSFreshDialInfo) (*openAIWSEdgeDialLease, error)

func (s *OpenAIGatewayService) getOpenAIWSEdgeBackoff() *openAIWSEdgeBackoff {
	if s == nil {
		return nil
	}
	s.openaiWSEdgeBackoffOnce.Do(func() {
		if s.openaiWSEdgeBackoff == nil {
			s.openaiWSEdgeBackoff = newOpenAIWSEdgeBackoff(openAIWSEdgeBackoffSettings{ProbeTimeout: s.openAIWSDialTimeout()})
		}
	})
	return s.openaiWSEdgeBackoff
}

// The socket pool and the dial registry must agree on the authenticated
// group. A genuinely ungrouped key has neither a group FK nor a group object.
// An ambiguous identity cannot authorize reuse or local handshake suppression.
func openAIWSEffectiveGroupID(key *APIKey) (int64, bool) {
	if key == nil {
		return 0, false
	}
	if key.GroupID != nil {
		id := *key.GroupID
		return id, id > 0 && (key.Group == nil || key.Group.ID == id)
	}
	if key.Group != nil {
		return key.Group.ID, key.Group.ID > 0
	}
	return 0, true
}

// HTTP-originated requests must already permit a safe fallback. Native callers
// must check bridge eligibility after the dial and return a retry hint otherwise.
// Capture only authenticated numeric scope and the resolved model, never
// gin.Context, a body, or client-supplied IDs.
func (s *OpenAIGatewayService) openAIWSEdgeDialHook(apiKey *APIKey, finalModel string, eligibleHTTPFallback bool) openAIWSFreshDialHook {
	if s == nil || !eligibleHTTPFallback || apiKey == nil || apiKey.ID <= 0 || apiKey.UserID <= 0 || strings.TrimSpace(finalModel) == "" {
		return nil
	}
	groupID, ok := openAIWSEffectiveGroupID(apiKey)
	if !ok {
		return nil
	}
	userID, apiKeyID := apiKey.UserID, apiKey.ID
	return func(ctx context.Context, info openAIWSFreshDialInfo) (*openAIWSEdgeDialLease, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		req := info.Request
		if req.Account == nil || !req.Account.IsOpenAIOAuth() || req.Account.IsOpenAIAgentIdentity() ||
			req.CookieWarmup || req.ForcePreferredConn || req.Headers.Get(openAICookieWSGenerationHeader) != "" {
			return nil, nil
		}
		owner, err := s.openAIOAuthCredentialOwner(ctx, req.Account)
		if err != nil || owner == nil || !owner.IsOpenAIOAuth() {
			return nil, nil // missing attribution must not deny an existing path
		}
		if actual := info.credentialOwner; actual != nil && actual != owner {
			if !sameOpenAIModelAttemptRoute(owner, actual) || !openAIInferenceBearerMatches(actual, info.Headers) {
				return nil, nil
			}
			owner = actual
		}
		key, ok := openAIWSEdgeDialKey(ctx, info, owner, userID, apiKeyID, groupID, finalModel)
		if !ok {
			return nil, nil
		}
		registry := s.getOpenAIWSEdgeBackoff()
		var decision OpenAIWSRecoveryDetail
		safeHTTP := !info.native && req.httpOrigin && req.safeHTTPConfirmation
		adaptive := safeHTTP && req.adaptiveEligible && s.cfg != nil && s.cfg.Gateway.OpenAIWS.AdaptiveHTTPEnabled
		lease, bypass, wait := registry.acquireTransport(ctx, key, time.Now(), info.native, adaptive, &decision)
		// An auth refresh can change only the credential revision, leaving
		// the bearer unchanged. A deferred checkout otherwise rescans with
		// the entry identity or bridges using its superseded credentials.
		if (bypass || wait != nil) && req.oauthReuseScope != "" && req.compatibilityAtDial(owner, info.Headers) != req.handshakeCompatibility() {
			decision.BridgeDenied = "account_ineligible"
			recordOpenAIWSRecoveryEvent("backoff")
			return nil, (&openAIWSEdgeWait{http: !info.native}).failure(&decision)
		}
		if !info.native && wait != nil && !safeHTTP {
			opts, ok := ctx.Value(openAIWSEdgeWaitKey{}).(openAIWSEdgeWaitOptions)
			if !ok {
				// Without a turn-scoped marker a repeated checkout could
				// create a fresh allowance. Do not infer replay permission.
				return nil, (&openAIWSEdgeWait{http: true, decision: decision}).blocked(false)
			}
			return nil, &openAIWSEdgeWait{opts: opts, changed: wait, decision: decision, http: true,
				recheck: s.openAIWSResumeCheck(req.Account, owner, groupID, finalModel)}
		}
		if info.native && (wait != nil || (decision.Cause == OpenAIWSEdgeCooldown && time.Until(decision.retryAt) <= openAIWSEdgeWaitLimit)) {
			// Production callers release dial reservations before waiting and
			// restart normal checkout, including auth refresh, on notification.
			if opts, ok := ctx.Value(openAIWSEdgeWaitKey{}).(openAIWSEdgeWaitOptions); ok {
				return nil, &openAIWSEdgeWait{opts: opts, changed: wait, decision: decision,
					recheck: s.openAIWSResumeCheck(req.Account, owner, groupID, info.nativeModel)}
			}
			if !bypass {
				// Direct hook callers without a checkout loop can wait only for
				// the original confirmation. Never infer a bridge on one strike.
				w := openAIWSEdgeWait{opts: newOpenAIWSEdgeWaitOptions(ctx), changed: wait, decision: decision}
				if err := w.resume(ctx); err != nil {
					return nil, err
				}
				lease, bypass, wait = registry.acquireForDial(ctx, key, time.Now(), true, &decision)
				if wait != nil && !bypass {
					return nil, w.blocked(false)
				}
			}
		}
		if err := ctx.Err(); err != nil {
			lease.Finish(err, time.Now())
			return nil, err
		}
		if bypass {
			if decision.Cause == OpenAIWSEdgeConfirmationPending {
				recordOpenAIWSEdgeAction("http_confirmation_shared")
			}
			if decision.HTTPBackoff == "adaptive" {
				recordOpenAIWSEdgeAction("adaptive_hit")
			}
			recordOpenAIWSRecoveryEvent("backoff")
			return nil, &openAIWSEdgeBlocked{detail: &decision}
		}
		if lease != nil && lease.probe {
			recordOpenAIWSRecoveryEvent("probe")
		}
		return lease, nil
	}
}

// Leave a scheduling margin inside the 250ms per-turn ceiling. There is
// only one notification wait, even across auth retries and account changes.
const openAIWSEdgeWaitLimit = 240 * time.Millisecond

type openAIWSEdgeWaitKey struct{}

type openAIWSEdgeWaitOptions struct {
	budget      *OpenAIRecoveryBudget
	client      context.Context
	firstOutput time.Time
}

func newOpenAIWSEdgeWaitOptions(ctx context.Context) openAIWSEdgeWaitOptions {
	budget, _ := ctx.Value(openAIRecoveryKey{}).(*OpenAIRecoveryBudget)
	if budget == nil {
		if previous, ok := ctx.Value(openAIWSEdgeWaitKey{}).(openAIWSEdgeWaitOptions); ok {
			budget = previous.budget
		}
	}
	if budget == nil {
		budget = &OpenAIRecoveryBudget{}
	}
	return openAIWSEdgeWaitOptions{budget: budget, client: ctx}
}

func withOpenAIWSEdgeHTTPWait(ctx context.Context, firstOutputDeadline time.Time) context.Context {
	opts := newOpenAIWSEdgeWaitOptions(ctx)
	opts.firstOutput = firstOutputDeadline
	return context.WithValue(ctx, openAIWSEdgeWaitKey{}, opts)
}

func withOpenAIWSEdgeWait(ctx context.Context, s *OpenAIGatewayService, hooks *OpenAIWSIngressHooks, admitted []byte) context.Context {
	opts := newOpenAIWSEdgeWaitOptions(ctx)
	start := time.Now()
	if hooks != nil {
		if !hooks.InitialTurnStartedAt.IsZero() {
			start = hooks.InitialTurnStartedAt
		}
		if hooks.ClientLifecycleContext != nil {
			opts.client = hooks.ClientLifecycleContext
		}
	}
	if timeout := s.openAIFirstOutputTimeout(gjson.GetBytes(admitted, "reasoning.effort").Str); timeout > 0 {
		opts.firstOutput = start.Add(timeout)
	}
	return context.WithValue(ctx, openAIWSEdgeWaitKey{}, opts)
}

// A notification is not a lease. Waiters can neither execute business
// requests nor adopt a socket, an identity or a reply from the notifying dial.
type openAIWSEdgeWait struct {
	http     bool
	recheck  func(context.Context) bool
	opts     openAIWSEdgeWaitOptions
	changed  <-chan struct{}
	decision OpenAIWSRecoveryDetail
}

// A notification may lead straight to a pooled socket, without calling a
// header factory. Revalidate the admitted route before resuming. The check
// belongs only to this waiter, never to the registry or a pooled connection.
func (s *OpenAIGatewayService) openAIWSResumeCheck(selected, owner *Account, groupID int64, model string) func(context.Context) bool {
	if s.accountRepo == nil {
		return nil
	}
	revision := openAICredentialAttemptDigest(owner)
	profile := codexWireTLSProfileName(selected)
	proxy := resolveAccountProxyURL(selected)
	resolver := NewOpenAIWSProtocolResolver(s.cfg)
	original := resolver.Resolve(selected)
	var group *int64
	if groupID > 0 {
		group = &groupID
	}
	return func(ctx context.Context) bool {
		fresh, err := s.accountRepo.GetByID(ctx, selected.ID)
		if err != nil || fresh == nil || !fresh.IsSchedulable() || fresh.Concurrency != selected.Concurrency ||
			!sameOpenAIModelAttemptRoute(selected, fresh) ||
			!s.openAIAccountMatchesSchedulingGroup(fresh, group) || !fresh.IsOpenAIOAuth() ||
			owner.ID != selected.ID || revision == ([sha256.Size]byte{}) || openAICredentialAttemptDigest(fresh) != revision ||
			openAICredentialAttemptDigest(selected) != revision || codexWireTLSProfileName(fresh) != profile ||
			resolveAccountProxyURL(fresh) != proxy || (fresh.ProxyID != nil && fresh.Proxy == nil) ||
			s.quotaCooldownFailure(fresh) != nil || openAIModelCooldownFailure(fresh, model) != nil {
			return false
		}
		return original.Transport == OpenAIUpstreamTransportResponsesWebsocketV2 && resolver.Resolve(fresh) == original
	}
}

func (*openAIWSEdgeWait) Error() string { return "pending websocket recovery check" }

func (w *openAIWSEdgeWait) blocked(timeout bool) error {
	d := w.decision
	recordOpenAIWSRecoveryEvent("backoff")
	if d.Cause == OpenAIWSEdgeConfirmationPending {
		if timeout {
			d.Cause = OpenAIWSEdgeConfirmationTimeout
		}
		d.BridgeDenied = "confirmation_required"
		return w.failure(&d)
	}
	return &openAIWSEdgeBlocked{detail: &d}
}

func (w *openAIWSEdgeWait) failure(d *OpenAIWSRecoveryDetail) error {
	f := openAIWSNativeEdgeBackoffError(d)
	if w.http {
		f.NextAccountAction = NextAccountStop
		f.ClientStatusCode = http.StatusServiceUnavailable
		f.ClientMessage = "upstream websocket unavailable, please retry later"
	}
	return f
}

func (w *openAIWSEdgeWait) record(action string) {
	if w.http {
		recordOpenAIWSEdgeAction("http_" + action)
	} else {
		recordOpenAIWSEdgeAction("native_" + action)
	}
}

// resume runs outside the connection pool and the registry. Reserve at most
// the remaining turn allowance, stop on the original client even if the
// transport context has been detached, and settle actual wait once.
func (w *openAIWSEdgeWait) resume(ctx context.Context) error {
	b := w.opts.budget
	b.mu.Lock()
	client := b.client
	if client == nil {
		client = ctx
	}
	lifecycle := w.opts.client
	if lifecycle == nil {
		lifecycle = ctx
	}
	start := time.Now()
	allowance := min(openAIWSEdgeWaitLimit, openAIRecoveryWait-b.waited)
	var sameAccountDeadline time.Time
	if b.failure != nil {
		sameAccountDeadline = b.failure.SameAccountRetryDeadline
	}
	for _, deadline := range []time.Time{w.opts.firstOutput, b.deadline, sameAccountDeadline} {
		if !deadline.IsZero() {
			allowance = min(allowance, deadline.Sub(start))
		}
	}
	for _, parent := range []context.Context{ctx, client, lifecycle} {
		if err := parent.Err(); err != nil {
			b.mu.Unlock()
			return err
		}
		if deadline, ok := parent.Deadline(); ok {
			allowance = min(allowance, deadline.Sub(start))
		}
	}
	if allowance <= 0 || b.denied(ctx, start) != nil {
		b.mu.Unlock()
		return w.exhausted()
	}
	cooldown := w.decision.Cause == OpenAIWSEdgeCooldown
	if b.edgeWaitUsed || (cooldown && w.decision.retryAt.Sub(start) >= allowance) {
		b.mu.Unlock()
		return w.blocked(false)
	}
	limit := start.Add(allowance)
	reserved := allowance
	if cooldown {
		allowance = max(0, w.decision.retryAt.Sub(start))
	}
	b.edgeWaitUsed = true
	turn := b.edgeWaitTurn
	b.waited += reserved
	b.mu.Unlock()

	w.record("wait")
	wake := start.Add(allowance)
	probe := w.decision.Cause == OpenAIWSEdgeProbePending
	if probe && w.recheck != nil {
		// Even a probe timeout can lead to an already permitted bridge.
		// Reserve part of the same allowance to verify it is still safe.
		wake = wake.Add(-min(20*time.Millisecond, allowance/2))
	}
	timer := time.NewTimer(time.Until(wake))
	defer timer.Stop()
	ready := false
	select {
	case <-ctx.Done():
	case <-client.Done():
	case <-lifecycle.Done():
	case <-w.changed:
		ready = true
	case <-timer.C:
		ready = cooldown
	}

	// Include a fresh account read in the same turn budget. Never hold the
	// budget or pool locks while reading. A detached ingress still observes
	// both the admitted client's cancellation and the socket lifetime.
	valid := true
	if (ready || probe) && w.recheck != nil {
		checkCtx, cancel := context.WithDeadline(ctx, limit)
		stopClient := context.AfterFunc(client, cancel)
		stopLifecycle := context.AfterFunc(lifecycle, cancel)
		valid = client.Err() == nil && lifecycle.Err() == nil && checkCtx.Err() == nil && w.recheck(checkCtx) && checkCtx.Err() == nil
		stopClient()
		stopLifecycle()
		cancel()
	}
	b.mu.Lock()
	now := time.Now()
	if b.edgeWaitTurn != turn {
		b.mu.Unlock()
		w.record("wait_canceled")
		return context.Canceled
	}
	b.waited -= max(0, reserved-now.Sub(start))
	exhausted := b.denied(ctx, now) != nil ||
		(!w.opts.firstOutput.IsZero() && !now.Before(w.opts.firstOutput)) ||
		(!sameAccountDeadline.IsZero() && !now.Before(sameAccountDeadline))
	b.mu.Unlock()
	for _, parent := range []context.Context{ctx, client, lifecycle} {
		if err := parent.Err(); err != nil {
			w.record("wait_canceled")
			return err
		}
		if deadline, ok := parent.Deadline(); ok && !now.Before(deadline) {
			w.record("wait_canceled")
			return context.DeadlineExceeded
		}
	}
	if !valid {
		d := w.decision
		d.BridgeDenied = "account_ineligible"
		w.record("wait_canceled")
		recordOpenAIWSRecoveryEvent("backoff")
		return w.failure(&d)
	}
	if exhausted || !ready || (!cooldown && now.Sub(start) >= allowance) {
		w.record("wait_timeout")
		if exhausted {
			return w.exhausted()
		}
		return w.blocked(true)
	}
	w.record("resumed")
	return nil
}

func (w *openAIWSEdgeWait) exhausted() error {
	d := w.decision
	d.BridgeDenied = "budget_exhausted"
	recordOpenAIWSRecoveryEvent("backoff")
	return w.failure(&d)
}

// This function derives only hashes from the actual auth/route/transport inputs.
// Unknown custom dialers opt out: an empty ProxyURL is not evidence that such a
// dialer is direct. The known built-in lanes explicitly bypass environment
// proxies when ProxyURL is empty. A configured-but-unresolved proxy opts out.
func openAIWSEdgeDialKey(ctx context.Context, info openAIWSFreshDialInfo, owner *Account, userID, apiKeyID, groupID int64, model string) (openAIWSEdgeBackoffKey, bool) {
	req := info.Request
	if req.Account == nil || owner == nil || owner.ID <= 0 || strings.TrimSpace(model) == "" {
		return openAIWSEdgeBackoffKey{}, false
	}
	target, err := url.Parse(strings.TrimSpace(req.WSURL))
	if err != nil || target.Hostname() == "" || target.User != nil || target.Fragment != "" || (target.Scheme != "ws" && target.Scheme != "wss" && target.Scheme != "http" && target.Scheme != "https") {
		return openAIWSEdgeBackoffKey{}, false
	}
	authorization := info.Headers.Get("Authorization")
	if !strings.HasPrefix(authorization, "Bearer ") || strings.TrimSpace(strings.TrimPrefix(authorization, "Bearer ")) == "" {
		return openAIWSEdgeBackoffKey{}, false
	}
	transport, ok := openAIWSEdgeTransportFingerprint(ctx, info, target)
	if !ok {
		return openAIWSEdgeBackoffKey{}, false
	}
	proxyURL := strings.TrimSpace(req.ProxyURL)
	egress := "builtin-direct"
	if proxyURL == "" {
		if req.Account.ProxyID != nil { // unavailable configured route is not direct
			return openAIWSEdgeBackoffKey{}, false
		}
	} else {
		proxy, parseErr := url.Parse(proxyURL)
		if parseErr != nil || proxy.Hostname() == "" {
			return openAIWSEdgeBackoffKey{}, false
		}
		switch strings.ToLower(proxy.Scheme) {
		case "http", "https", "socks5", "socks5h":
		default:
			return openAIWSEdgeBackoffKey{}, false
		}
		egress = hashOpenAIWSEdgeDialParts("explicit-proxy", proxyURL)
	}
	// A reauthorization may leave the bearer unchanged. Never carry a
	// denial or an in-flight probe into another credential revision.
	revision := openAICredentialAttemptDigest(owner)
	if revision == ([sha256.Size]byte{}) {
		return openAIWSEdgeBackoffKey{}, false
	}
	return makeOpenAIWSEdgeBackoffKey(openAIWSEdgeBackoffScope{
		AccountID: req.Account.ID, CredentialOwnerID: owner.ID,
		CredentialNamespace: hashOpenAIWSEdgeDialParts(owner.Platform, owner.Type, owner.GetChatGPTAccountID(), owner.GetChatGPTUserID(), owner.GetCredential("client_id"), owner.GetCredential(openAIAuthModeCredentialKey), owner.GetCredential(openAIAuthModeLegacyCredentialKey)),
		UserID:              userID, APIKeyID: apiKeyID, GroupID: groupID,
		Egress: egress, Target: hashOpenAIWSEdgeDialParts(target.String(), strings.TrimSpace(model), strconv.FormatBool(info.native)),
		CredentialGeneration: hashOpenAIWSEdgeDialParts(string(revision[:]), authorization, info.Headers.Get("Cookie"), info.Headers.Get("Chatgpt-Account-Id")),
		Transport:            transport,
	})
}

// Keep this selection aligned with dialOpenAIWSForAccount. Only built-in paths
// whose proxy and TLS behavior is known may participate in the backoff scope.
func openAIWSEdgeTransportFingerprint(ctx context.Context, info openAIWSFreshDialInfo, target *url.URL) (string, bool) {
	req := info.Request
	plaintextProxy := (target.Scheme == "ws" || target.Scheme == "http") && strings.TrimSpace(req.ProxyURL) != ""
	exact := !plaintextProxy && info.Config != nil && info.Config.Gateway.OpenAIWS.ExactFidelityEnabled && req.Account != nil && req.Account.UsesOpenAICodexProtocol()
	lane, profileID := "coder-websocket", "system-tls"
	if !exact {
		if _, known := info.Dialer.(*coderOpenAIWSClientDialer); !known {
			return "", false
		}
	} else {
		lane = "codexwire-websocket"
		var profile *tlsfingerprint.Profile
		if name := codexWireTLSProfileName(req.Account); name != "none" {
			profile = tlsfingerprint.BuiltinProfile(name)
			if profile == nil {
				profile = tlsfingerprint.BuiltinProfile("rustls")
			}
		}
		if isCodexOAuthAccount(req.Account) {
			var err error
			profile, err = codexwire.WithCodexCustomCA(profile)
			if err != nil {
				return "", false
			}
		}
		if profile != nil {
			encoded, err := json.Marshal(profile)
			if err != nil {
				return "", false
			}
			profileID = hashOpenAIWSEdgeDialParts(string(encoded), profile.RootCAID)
		}
	}
	return hashOpenAIWSEdgeDialParts(lane, profileID, strconv.FormatBool(openAIWSCompressionDisabled(ctx)),
		info.Headers.Get("User-Agent"), info.Headers.Get("Version"), info.Headers.Get("OpenAI-Beta"), normalizeOpenAIWSBetaFeatures(info.Headers),
		info.Headers.Get("Originator"), info.Headers.Get("Origin"), info.Headers.Get("Accept-Language"),
		codexExclusionKey(info.Headers.Values(codexExcludeStreamFields)), codexExclusionKey(info.Headers.Values(codexExcludeResponse)),
		req.Account.headerOverrideReportedIdentity(info.Headers), strconv.FormatUint(req.sessionGeneration, 10)), true
}

func hashOpenAIWSEdgeDialParts(parts ...string) string {
	hash := sha256.New()
	var length [8]byte
	for _, part := range parts {
		binary.BigEndian.PutUint64(length[:], uint64(len(part)))
		_, _ = hash.Write(length[:])
		_, _ = hash.Write([]byte(part))
	}
	return hex.EncodeToString(hash.Sum(nil))
}

// A checkout timeout is ordinarily eligible for fallback. An unresolved
// HTTP confirmation cannot grant that permission.
func (q *openAIWSAcquireQueueWait) resumeOpenAIWSCheckout(ctx context.Context, wait *openAIWSEdgeWait) error {
	err := wait.resume(ctx)
	if err == nil {
		err = ctx.Err()
	}
	if wait.http && (errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled)) {
		// The wait timer can observe the deadline before ctx.Err is set.
		q.maskedCause = err
		return wait.exhausted()
	}
	return err
}
