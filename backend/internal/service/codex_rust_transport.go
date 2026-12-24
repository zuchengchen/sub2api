package service

import (
	"context"
	"net/http"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/pkg/codextransport"
	"github.com/Wei-Shaw/sub2api/internal/pkg/codexwire"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
)

// RustCodexEligible applies to the credential owner. A shared TLS profile or
// the use of an OpenAI-compatible endpoint is insufficient to grant access.
func RustCodexEligible(a *Account) bool {
	if !codexBusinessHTTPAccount(a) || a.Platform != PlatformOpenAI || a.HasManagedOpenAIConnections() || a.AuthConnectionID != "" {
		return false
	}
	id := strings.TrimSpace(a.GetCredential("client_id"))
	return (id == "" || id == openai.ClientID) && strings.TrimSpace(a.GetCredential("oauth_client_registration")) == ""
}

// The protocol is pinned for ordinary Codex OAuth regardless of the transport
// chosen for this session. Delegated requests keep their provider's contract.
func (s *OpenAIGatewayService) usesPinnedCodexProfile(a *Account) bool {
	return RustCodexEligible(a) && (s == nil || !s.pluginManager.ShouldRouteOpenAIOAuth(a))
}

func rustCodexTarget(a *Account, h http.Header) bool {
	return RustCodexEligible(a) && codextransport.Target(a.ID, h)
}

// The 0.180.0 release uses models-manager's catalog and core/src/client.rs
// request rules. Do not promote this version in the legacy sync allowlist.
var codexPinnedWireProfile = codexWireProfile{
	Name:                       codextransport.Version,
	BaseInstructionsInInput:    true,
	ClearContentItemMetadata:   true,
	DedupeConfigurationUpdates: true,
	PromptCacheKeyPolicy:       codexPromptCacheKeySessionDerived,
	DefaultBetaFeatures:        "remote_compaction_v2",
	AccessProgramsParam:        true, PreviousResponseIDParam: true, GenerateParam: true,
}

func releaseCodexIdentity(id codexOutboundIdentity) codexOutboundIdentity {
	id.version = codextransport.Version
	id.userAgent = openai.SetCodexUserAgentVersion(id.userAgent, id.version)
	return id
}

// PinCodexVersion updates only fields present on an eligible endpoint. OAuth
// exchange omits both fields and some auxiliary calls only send a user agent.
func PinCodexVersion(h http.Header) {
	if h.Get("Version") != "" {
		h.Set("Version", codextransport.Version)
	}
	if updated := openai.SetCodexUserAgentVersion(h.Get("User-Agent"), codextransport.Version); updated != "" {
		h.Set("User-Agent", updated)
	}
}

// Final transport guard for auxiliary clients that bypass the session builder.
// Do not insert fields that the endpoint omits (notably Live and OAuth).
func CodexTransportHeaders(ordered []codexwire.HeaderKV) [][2]string {
	out := make([][2]string, 0, len(ordered))
	for _, kv := range ordered {
		name := strings.ToLower(kv.Name)
		value := kv.Value
		switch name {
		case "host", "connection", "upgrade", "transfer-encoding", "content-length", "keep-alive", "te", "trailer", "proxy-authorization", "proxy-connection", "proxy-authenticate", "expect", "http2-settings", "sec-websocket-version", "sec-websocket-key", "sec-websocket-accept", "sec-websocket-extensions":
			continue
		case "version":
			value = codextransport.Version
		case "user-agent":
			if updated := openai.SetCodexUserAgentVersion(value, codextransport.Version); updated != "" {
				value = updated
			}
		}
		out = append(out, [2]string{name, value})
	}
	return out
}

type codexHTTPTransportKey struct{}
type codexFreshRequestKey struct{}
type codexImageRouteKey struct{}

// Images carry only a turn ID. Keep the admitted session local, even when
// the HTTP request is cloned for auth recovery or proxy selection.
func codexHTTPRouteHeaders(req *http.Request, owner int64) http.Header {
	if pin, ok := req.Context().Value(codexImageRouteKey{}).(codexAdmissionProfile); ok &&
		pin.account == owner && pin.session != "" {
		return http.Header{"Session-Id": {pin.session}}
	}
	return req.Header
}

type codexHTTPTransport struct {
	owner    int64
	eligible bool
	models   *codextransport.Decision
}

func withCodexHTTPTransport(req *http.Request, a *Account) *http.Request {
	return withCodexHTTPPlan(req, a, nil)
}

// A model read may cross a rollout change while obtaining a token or
// refreshing a stale catalog asynchronously. Its version, cache key and
// transport must all describe the same request. Never inherit this plan
// on a different owner, a different endpoint or a business session.
func withCodexHTTPPlan(req *http.Request, a *Account, models *codextransport.Decision) *http.Request {
	v := codexHTTPTransport{eligible: RustCodexEligible(a), models: models}
	if v.eligible {
		v.owner = a.ID
	}
	return req.WithContext(context.WithValue(req.Context(), codexHTTPTransportKey{}, v))
}

// CodexHTTPReleaseEligible reads the credential owner's admission snapshot.
// HTTP headers, a shared TLS profile and the business marker alone cannot
// enable the release. Do not re-plan the transport during a Go fallback.
func CodexHTTPReleaseEligible(req *http.Request) bool {
	if req == nil || !CodexBusinessHTTPFromContext(req.Context()) {
		return false
	}
	v, _ := req.Context().Value(codexHTTPTransportKey{}).(codexHTTPTransport)
	return v.eligible
}

// CodexHTTPDecision is resolved after destination validation. The recovery
// proof is set by the handler using both original and normalized input.
func CodexHTTPDecision(req *http.Request) (codextransport.Decision, bool, bool) {
	if req == nil || req.URL == nil {
		return codextransport.Decision{}, false, false
	}
	v, _ := req.Context().Value(codexHTTPTransportKey{}).(codexHTTPTransport)
	if !v.eligible {
		return codextransport.Decision{}, false, false
	}
	path := strings.TrimRight(req.URL.Path, "/")
	independent := req.Method == http.MethodGet && strings.HasSuffix(path, "/codex/models")
	if independent && v.models != nil {
		return *v.models, false, true
	}
	fresh := req.Method == http.MethodPost && strings.HasSuffix(path, "/codex/responses") &&
		req.Header.Get(openAIWSTurnStateHeader) == "" && req.Context().Value(codexFreshRequestKey{}) == true
	return codextransport.Plan(v.owner, codexHTTPRouteHeaders(req, v.owner), independent), fresh, true
}

func observeCodexWSWrite(conn any) {
	switch c := conn.(type) {
	case *codextransport.WS:
		codextransport.RecordWrite(true)
	case *codexWireClientConn:
		if c != nil && c.codexEligible {
			codextransport.RecordWrite(false)
		}
	case *coderOpenAIWSClientConn:
		if c != nil && c.codexEligible {
			codextransport.RecordWrite(false)
		}
	}
}
