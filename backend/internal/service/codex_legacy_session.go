package service

import (
	"context"
	"errors"
	"net"
	"net/http"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/pkg/codextransport"
	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"go.uber.org/zap"
)

// ReserveCodexSession runs after final admission, before credential or wire
// profile selection. Only the original scheduler decision can attest to a
// pre-existing binding. A fresh lookup would see our own admission write.
func (s *OpenAIGatewayService) ReserveCodexSession(c *gin.Context, d OpenAIAccountScheduleDecision, account *Account, hash string, body []byte) error {
	if !codextransport.SessionStoreEnabled() || s == nil || s.pluginManager.ShouldRouteOpenAIOAuth(account) {
		return nil
	}
	err := d.reserveCodexSession(c, account, hash, body, func(id int64, scoped string) error {
		legacy, err := confirmedCodexBinding(c, hash, id)
		if err != nil {
			return err
		}
		return reserveCodexProfile(c, legacy)(id, scoped)
	}, reserveCodexProfile(c, false))
	if err != nil {
		// Transport errors are fixed codes. A binding observer can return a
		// raw Redis error containing connection or session details.
		reason := "binding lookup failed"
		var timeout net.Error
		switch {
		case codextransport.IsTransportError(err):
			reason = err.Error()
		case errors.As(err, &timeout) && timeout.Timeout():
			reason = "binding lookup timeout"
		case errors.Is(err, context.Canceled):
			reason = "binding lookup canceled"
		}
		logger.FromContext(c.Request.Context()).Error("openai.codex_session_reservation_failed",
			zap.Int64("account_id", account.ID), zap.String("reason", reason))
	}
	return err
}

func (d OpenAIAccountScheduleDecision) reserveCodexSession(c *gin.Context, account *Account, hash string, body []byte, retain, reserve func(int64, string) error) error {
	if c == nil || c.Request == nil || !RustCodexEligible(account) || account.ID <= 0 {
		return nil
	}
	key := getAPIKeyFromContext(c)
	if key == nil || key.ID <= 0 || key.UserID <= 0 || key.User == nil || key.User.ID != key.UserID {
		return nil
	}
	// Refresh the identity before deriving the scoped session. A previous
	// account attempt can have left its own source on this handler context.
	c.Set(codexAccountIdentitySourceContextKey, account)
	// A retry can observe its own admission write. It must still verify the
	// route for the final account, but never import its own binding as old.
	const considered = "codex_legacy_route_considered"
	original := !c.GetBool(considered)
	c.Set(considered, true)
	// A previous response only establishes account affinity. Its downstream
	// owner and credentials are validated separately in the forwarding path.
	legacy := original && d.SelectedAccountID == account.ID && d.StickySessionHit &&
		d.Layer != openAIAccountScheduleLayerGuardianParent && hash != ""

	session, seed := codexIngressSession(c, key, body)
	if session == "" {
		return nil
	}
	legacy = legacy && seed != "" && hash == DeriveSessionHashFromSeed(seed)
	scoped := codexTransportSession(c, account, session)
	if scoped == "" {
		return nil
	}
	if legacy {
		// Also reserves the route atomically. Never replace an existing pin.
		return retain(account.ID, scoped)
	}
	return reserve(account.ID, scoped)
}

// Both observations must use the same explicit conversation evidence.
func codexIngressSession(c *gin.Context, key *APIKey, body []byte) (string, string) {
	// Match codexSessionIdentity. Never reserve a route using a prompt,
	// response ID, generated anonymous session or WS fallback seed.
	h := c.Request.Header
	payload := openAIRequestPayloadView(body)
	evidence := collectCodexTurnEvidence(payload.Get("client_metadata"), h, gjson.Result{})
	session, thread := strings.TrimSpace(evidence.ClientSessionID), strings.TrimSpace(evidence.ClientThreadID)
	if session == "" {
		session = thread
	}
	claude := session == "" && evidence.ClientTurnID == "" && c.Request.Method == http.MethodPost &&
		c.Request.URL != nil && strings.HasSuffix(strings.TrimRight(c.Request.URL.Path, "/"), "/messages")
	if claude {
		// stageCodexHTTPClientSession can use a Claude carrier here. Require
		// an unambiguous identity and match the exact session it would stage.
		session = validatedResponsesClaudeSession(c, body)
		if session == "" || session != extractClaudeCodeSessionID(c, body) {
			return "", ""
		}
	}
	if session == "" || session == c.GetString("codex_anonymous_http_session") {
		return "", ""
	}
	if claude {
		// Mirror resolveOpenAIMessagesMetadataSession only for a verified
		// session. Shared prompt and content affinity cannot prove ownership.
		seed := ClaudeCodeSessionIDFromHeader(c)
		if seed == "" {
			seed = payload.Get("model").Str + "-" + strings.TrimSpace(payload.Get("metadata.user_id").Str)
		}
		if explicitOpenAIRequestSessionID(c, body) == "" {
			return session, seed
		}
	} else if header := extractClientSessionID(h); header != "" {
		if header != session {
			return "", ""
		}
		return session, header
	} else {
		// A thread can identify a new route, but an old binding must also
		// match the authenticated scheduler seed rather than body affinity.
		if thread == "" {
			thread = session
		}
		if explicitOpenAIHeaderSessionID(c) == "" && payload.Get("prompt_cache_key").String() == "" {
			return session, gptAccountThreadSeed(key, session, thread)
		}
	}
	return session, ""
}

// A speculative socket precedes normal scheduling. A positive sticky hit
// without a stored route must wait for first-frame admission. A cache failure
// is not proof of a new session. Do not create a pin or bind an account here.
func (s *OpenAIGatewayService) deferLegacyCodexPreconnect(ctx context.Context, c *gin.Context, account *Account, stored func(int64, string) (bool, error)) bool {
	if !RustCodexEligible(account) {
		return false
	}
	if s == nil || s.cache == nil || c == nil || c.Request == nil {
		return true
	}
	key := getAPIKeyFromContext(c)
	if key == nil || key.ID <= 0 || key.UserID <= 0 || key.GroupID == nil {
		return true
	}
	session := extractClientSessionID(c.Request.Header)
	hash, legacy := deriveOpenAISessionHashes(session)
	if hash == "" {
		return true
	}
	// The regular best-effort sticky lookup hides legacy fallback errors.
	// Check both independently here and defer on uncertainty.
	lookup := func(hash string) (int64, error) {
		id, err := s.cache.GetSessionAccountID(ctx, *key.GroupID, s.openAISessionCacheKey(hash))
		if errors.Is(err, ErrStickySessionNotFound) {
			return 0, nil
		}
		// Only an explicit miss proves that no sticky owner exists.
		if c.GetHeader("Version") == "0.180.0" && err == nil && id <= 0 {
			return 0, errors.New("invalid sticky session owner")
		}
		return id, err
	}
	id, err := lookup(hash)
	if err == nil && id == 0 && s.openAISessionHashReadOldFallbackEnabled() {
		id, err = lookup(legacy)
	}
	if err != nil {
		return true
	}
	// The 0.180.0 exception is for new sessions only. An existing
	// sticky binding or a durable route requires first-frame admission.
	if c.GetHeader("Version") == "0.180.0" {
		if id > 0 {
			return true
		}
		scoped := codexTransportSession(c, account, session)
		if scoped == "" {
			return true
		}
		found, err := stored(account.ID, scoped)
		return err != nil || found
	}
	if id <= 0 || id != account.ID {
		return false
	}
	// A durable route is authoritative, including a reconnect to Rust.
	found, err := stored(id, codexTransportSession(c, account, session))
	return err != nil || !found
}

// Called only after admission of a concrete, credentialed handshake.
func reserveCodexPreconnect(ctx context.Context, c *gin.Context, account *Account, binding sourceHandshakeBinding, reserve func(int64, string) error) bool {
	if !RustCodexEligible(account) {
		return true
	}
	if ctx.Err() != nil || c == nil || c.Request == nil || binding.session == "" ||
		binding.keyID <= 0 || binding.userID <= 0 || binding.scope.AccountID != account.ID ||
		binding.session != extractClientSessionID(c.Request.Header) {
		return false
	}
	key := getAPIKeyFromContext(c)
	if key == nil || key.ID != binding.keyID || key.UserID != binding.userID || key.User == nil || key.User.ID != binding.userID {
		return false
	}
	scoped := codexTransportSession(c, account, binding.session)
	return scoped != "" && reserve(account.ID, scoped) == nil && ctx.Err() == nil
}
