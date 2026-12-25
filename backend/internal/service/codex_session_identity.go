package service

import (
	"crypto/sha256"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/codextransport"
	"github.com/gin-gonic/gin"
)

const codexSessionIdentityIdleTTL = 24 * time.Hour
const codexSessionIdentityLimit = 8192

type codexSessionIdentitySnapshot struct {
	identity codexOutboundIdentity
	profile  codexWireProfile
	lastUsed time.Time
	cacheKey string
}

var codexSessionIdentities = struct {
	sync.Mutex
	entries map[string]codexSessionIdentitySnapshot
}{entries: make(map[string]codexSessionIdentitySnapshot)}

// Resolve this before rewriting client IDs. The context snapshot is reused by
// later header builders, including WS reconnects with already rewritten bodies.
func (s *OpenAIGatewayService) codexSessionIdentity(c *gin.Context, account *Account, rawBody []byte) codexSessionIdentitySnapshot {
	source := codexAccountIdentitySource(c, account)
	namespace := codexAccountIdentityNamespace(source)
	if namespace == "" && source != nil {
		namespace = fmt.Sprintf("account:%d", source.ID)
	}
	namespace = fmt.Sprintf("%s:key:%d", namespace, getAPIKeyIDFromContext(c))
	var headers http.Header
	if c != nil && c.Request != nil {
		headers = c.Request.Header
	}
	eligible := s.usesPinnedCodexProfile(account)
	sourceIdentity, sourceBuild := codexSourceBuildIdentityFromHeaders(headers, account)
	if eligible {
		sourceBuild = false
		namespace += ":release:" + codextransport.Version
	} else if sourceBuild {
		// A source-build claim must not pin an ordinary client's same session to
		// 0.0.0, nor inherit an earlier canonical identity from that session.
		namespace += fmt.Sprintf(":source-build:%x", sha256.Sum256([]byte(sourceIdentity.userAgent)))
	}
	macOS := usesMacOSCodexIdentity(source)
	if macOS {
		// Keep app identity snapshots distinct without changing the upstream
		// session identifiers or persisted transport ownership.
		namespace += ":macos"
	}
	contextKey := "codex_session_identity:" + namespace
	// A single handler context can fail over between local rows for one
	// ChatGPT identity. The deployment selects those rows independently.
	// Scope only this per-attempt lookup. Shared device/session identities
	// and the upstream namespace must never contain a local row ID.
	if account != nil {
		contextKey += fmt.Sprintf(":route:%d:%t", account.ID, eligible)
	}
	if c != nil {
		if cached, ok := c.Get(contextKey); ok {
			if snapshot, ok := cached.(codexSessionIdentitySnapshot); ok {
				if snapshot.cacheKey != "" {
					codexSessionIdentities.Lock()
					if entry, exists := codexSessionIdentities.entries[snapshot.cacheKey]; exists {
						entry.lastUsed = time.Now()
						codexSessionIdentities.entries[snapshot.cacheKey] = entry
					}
					codexSessionIdentities.Unlock()
				}
				return snapshot
			}
		}
	}
	parsed := openAIRequestPayloadView(rawBody)
	evidence := collectCodexTurnEvidence(parsed.Get("client_metadata"), headers, parsed)
	// A cache key or a prompt is not proof that requests share a session.
	session, thread := strings.TrimSpace(evidence.ClientSessionID), strings.TrimSpace(evidence.ClientThreadID)
	if session == "" {
		session = thread
	}
	key := ""
	anonymous := c != nil && c.GetString("codex_anonymous_http_session") != "" && c.GetString("codex_anonymous_http_session") == session
	if eligible {
		// Reserve the route exactly once, including legacy Go pins. A policy
		// change can change transport ownership but never the wire contract.
		scoped := codexTransportSession(c, account, session)
		if _, reserved := reservedCodexProfile(c, account.ID, scoped); !reserved {
			codextransport.ReleaseProfile(account.ID, scoped)
		}
	}
	if session != "" && !anonymous {
		key = fmt.Sprintf("%x", sha256.Sum256([]byte(namespace+"\x00"+session+"\x00"+thread)))
	}
	now := time.Now()
	codexSessionIdentities.Lock()
	defer codexSessionIdentities.Unlock()
	snapshot, found := codexSessionIdentities.entries[key]
	if !found || now.Sub(snapshot.lastUsed) >= codexSessionIdentityIdleTTL {
		// Resolving settings may hit the database. Do not hold the shared cache
		// lock while it runs; concurrent first requests converge below.
		codexSessionIdentities.Unlock()
		override := ""
		if source != nil {
			override = s.codexIdentityOverrideUA(source)
		}
		identity := resolveCodexOutboundIdentity(override)
		profileVersion := identity.version
		if sourceBuild {
			identity = sourceIdentity
		}
		if macOS {
			identity = identity.withMacOSPlatform()
		}
		mode := codexWireProfileModeAuto
		if s != nil && s.cfg != nil {
			mode = s.cfg.Gateway.CodexWire.Profile
		}
		// 0.0.0 says nothing about release feature ordering. Keep the configured
		// wire profile while preserving the observed source-build identity.
		profile, _ := resolveCodexWireProfile(profileVersion, mode)
		if eligible {
			identity = releaseCodexIdentity(identity)
			profile = codexPinnedWireProfile
		}
		snapshot = codexSessionIdentitySnapshot{identity: identity, profile: profile}
		codexSessionIdentities.Lock()
		if existing, ok := codexSessionIdentities.entries[key]; ok && now.Sub(existing.lastUsed) < codexSessionIdentityIdleTTL {
			snapshot, found = existing, true
		}
	}
	snapshot.lastUsed = now
	snapshot.cacheKey = key
	if key != "" {
		if len(codexSessionIdentities.entries) >= codexSessionIdentityLimit {
			oldestKey := ""
			oldestTime := now
			for candidate, entry := range codexSessionIdentities.entries {
				if now.Sub(entry.lastUsed) >= codexSessionIdentityIdleTTL {
					delete(codexSessionIdentities.entries, candidate)
				} else if entry.lastUsed.Before(oldestTime) {
					oldestKey, oldestTime = candidate, entry.lastUsed
				}
			}
			if len(codexSessionIdentities.entries) >= codexSessionIdentityLimit && !found {
				delete(codexSessionIdentities.entries, oldestKey)
			}
		}
		codexSessionIdentities.entries[key] = snapshot
	}
	if c != nil {
		c.Set(contextKey, snapshot)
	}
	return snapshot
}

func (s *OpenAIGatewayService) codexWireProfileForRequest(c *gin.Context, account *Account, rawBody []byte) (codexWireProfile, bool) {
	if !isCodexOAuthAccount(account) {
		return codexWireProfile{}, false
	}
	return s.codexSessionIdentity(c, account, rawBody).profile, true
}

func (s *OpenAIGatewayService) codexSessionClientVersion(c *gin.Context, account *Account, rawBody []byte) string {
	return s.codexSessionIdentity(c, account, rawBody).identity.version
}

func (s *OpenAIGatewayService) applyCodexSessionIdentity(c *gin.Context, account *Account, rawBody []byte, headers http.Header) {
	if headers == nil || !isCodexOAuthAccount(account) {
		return
	}
	if !codexIdentityEnforcement.Load() && (!RustCodexEligible(account) || s.codexSessionIdentity(c, account, rawBody).profile.Name != codexPinnedWireProfile.Name) {
		if c == nil || c.Request == nil {
			return
		}
		// The legacy min-version pairing may run while enforcement is disabled;
		// restore a proven source-build value without changing other clients.
		identity, ok := codexSourceBuildIdentityFromHeaders(c.Request.Header, account)
		if ok {
			if usesMacOSCodexIdentity(account) {
				identity = identity.withMacOSPlatform()
			}
			headers.Set("User-Agent", identity.userAgent)
			headers.Set("originator", identity.originator)
			headers.Set("version", identity.version)
		}
		return
	}
	identity := s.codexSessionIdentity(c, account, rawBody).identity
	headers.Set("User-Agent", identity.userAgent)
	headers.Set("originator", identity.originator)
	headers.Set("version", identity.version)
}

// Use the same credential and API-key namespace as outbound HTTP and WS.
// Never look up a transport pin with an untrusted inbound session ID.
func codexTransportSession(c *gin.Context, account *Account, session string) string {
	if session == "" {
		return ""
	}
	source := codexAccountIdentitySource(c, account)
	key := getAPIKeyIDFromContext(c)
	if account.GetCodexFingerprintMode() == codexFingerprintSession && (c == nil || c.GetString("codex_anonymous_http_session") != session) {
		if _, ok := codexFingerprintSeed(account.Extra); ok {
			return resolveConvergedSessionID(fmt.Sprintf("%s:user:%d", codexAccountIdentityNamespace(source), key))
		}
	}
	if codexAccountIdentityNamespace(source) == "" || (c != nil && c.Request != nil && c.Request.Header.Get("session-id") == "" && c.Request.Header.Get("session_id") != "") {
		if _, ok := codexFingerprintSeed(account.Extra); !ok || account.GetCodexFingerprintMode() != codexFingerprintFull {
			return canonicalCodexSessionHeaderValue(isolateOpenAIUpstreamSessionID(key, source, session))
		}
	}
	return scopeCodexAccountIdentityValue(source, key, "session", session)
}

// Keep the admission result on this attempt. A second Redis read while
// constructing headers could fail and change a previously frozen profile.
type codexAdmissionProfile struct {
	account int64
	session string
	release bool
}

const codexAdmissionKey = "codex_admitted_profile"

func reserveCodexProfile(c *gin.Context, legacy bool) func(int64, string) error {
	return func(account int64, scoped string) error {
		release, err := codextransport.ReserveProfile(account, scoped, legacy)
		if err == nil {
			c.Set(codexAdmissionKey, codexAdmissionProfile{account: account, session: scoped, release: release})
		}
		return err
	}
}

func reservedCodexProfile(c *gin.Context, account int64, scoped string) (bool, bool) {
	if c == nil || scoped == "" {
		return false, false
	}
	v, _ := c.Get(codexAdmissionKey)
	p, ok := v.(codexAdmissionProfile)
	if !ok || p.account != account || p.session != scoped {
		return false, false
	}
	return p.release, true
}
