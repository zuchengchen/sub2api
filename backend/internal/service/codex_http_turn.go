package service

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"net/http"
	"os"
	"strconv"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/pkg/codextransport"
	"github.com/Wei-Shaw/sub2api/internal/pkg/codexwire"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

// A pool key is private to the gateway. It is never a credential, a routing
// decision, an outgoing header or a substitute for an explicit client turn.
type codexTurnAdmission struct {
	clientDone <-chan struct{}
	afterAuth  bool
	account    int64
	identity   string
}
type codexTurnAdmissionKey struct{}
type codexTurnTransportKey struct{}
type codexTurnResponseKey struct{}

func codexTurnDigest(fields ...string) string {
	h := sha256.New()
	var size [8]byte
	for _, field := range fields {
		binary.BigEndian.PutUint64(size[:], uint64(len(field)))
		h.Write(size[:])
		h.Write([]byte(field))
	}
	return hex.EncodeToString(h.Sum(nil))
}

// Both the original and projected identities must be explicit. Never recover
// a missing turn from a prompt, a request nonce, a routing hint or a clock.
func codexTurnHeaderID(h http.Header) string {
	for _, name := range []string{"session-id", "thread-id", openAIWSTurnMetadataHeader} {
		if len(h.Values(name)) != 1 || strings.TrimSpace(h.Get(name)) == "" {
			return ""
		}
	}
	raw := h.Get(openAIWSTurnMetadataHeader)
	if len(raw) > 32<<10 || !openAIUnambiguousJSONObject([]byte(raw)) {
		return ""
	}
	var ev codexTurnEvidence
	codexTurnEvidenceFromMetadataString(raw, &ev)
	if ev.RequestKind != "turn" || ev.ClientSessionID != h.Get("session-id") || ev.ClientThreadID != h.Get("thread-id") || ev.ClientTurnID == "" ||
		len(h.Values("turn-id")) > 1 || (h.Get("turn-id") != "" && h.Get("turn-id") != ev.ClientTurnID) ||
		len(h.Values("session_id")) != 0 {
		return ""
	}
	meta := gjson.Parse(raw)
	return codexTurnDigest(ev.ClientSessionID, ev.ClientThreadID, ev.ClientTurnID, ev.RootTurnID, ev.ParentThreadID, ev.ParentTurnID,
		ev.ForkedThreadID, meta.Get("installation_id").Str, meta.Get("window_id").Str, meta.Get("context_window_id").Str)
}

func (s *OpenAIGatewayService) admitCodexHTTPTurn(c *gin.Context, req *http.Request, a *Account, model string) *http.Request {
	if c == nil || c.Request == nil || c.Request.URL == nil || c.Request.Method != http.MethodPost ||
		c.Request.Context().Err() != nil || c.IsAborted() || model == "" || !s.usesPinnedCodexProfile(a) || a.ID <= 0 ||
		a.Type != AccountTypeOAuth || a.IsOpenAIPersonalAccessToken() {
		return req
	}
	switch c.Request.URL.EscapedPath() {
	case "/v1/responses", "/responses", "/backend-api/codex/responses":
	default:
		return req
	}
	key := getAPIKeyFromContext(c)
	if key == nil || key.ID <= 0 || key.UserID <= 0 || key.User == nil || key.User.ID != key.UserID ||
		key.GroupID == nil || *key.GroupID <= 0 || (key.Group != nil && key.Group.ID != *key.GroupID) {
		return req
	}
	client := codexTurnHeaderID(c.Request.Header)
	source := codexAccountIdentitySource(c, a)
	if client == "" || source == nil || source.ID <= 0 || !RustCodexEligible(source) || codexAccountIdentityNamespace(source) == "" {
		return req
	}
	id := func(n int64) string { return strconv.FormatInt(n, 10) }
	seed, _ := codexFingerprintSeed(source.Extra)
	admission := codexTurnAdmission{account: a.ID, clientDone: c.Request.Context().Done(), identity: codexTurnDigest(
		"codex-http-turn-v1", codextransport.Version, id(key.UserID), id(key.ID), id(*key.GroupID), id(a.ID),
		id(source.ID), codexAccountIdentityNamespace(source), string(a.GetCodexFingerprintMode()), seed,
		c.Request.URL.EscapedPath(), client, model)}
	return req.WithContext(context.WithValue(req.Context(), codexTurnAdmissionKey{}, admission))
}

// A verified 401 permits the existing reload/refresh sequence. Each retry
// must use a fresh socket even if the credential was unchanged. Keep the
// turn admission so that the new write still has delivery protection.
func cloneOpenAIAuthRetry(req *http.Request) *http.Request {
	ctx := req.Context()
	if a, ok := ctx.Value(codexTurnAdmissionKey{}).(codexTurnAdmission); ok {
		a.afterAuth = true
		ctx = context.WithValue(ctx, codexTurnAdmissionKey{}, a)
	}
	return req.Clone(ctx)
}

// Resolve after the final credential, proxy and TLS profile are known. A
// changed bearer invalidates reuse even if the account row stayed the same.
func withCodexTurnTransport(req *http.Request, owner *Account, proxy string, profile *tlsfingerprint.Profile) *http.Request {
	a, ok := req.Context().Value(codexTurnAdmissionKey{}).(codexTurnAdmission)
	if !ok || owner == nil || a.account != owner.ID || !CodexHTTPReleaseEligible(req) || req.Method != http.MethodPost ||
		req.URL == nil || req.URL.String() != "https://chatgpt.com/backend-api/codex/responses" ||
		(req.Host != "" && req.Host != req.URL.Host) || req.Context().Err() != nil ||
		req.Header.Get("Version") != codextransport.Version {
		return req
	}
	// An empty key protects a dedicated exchange without pool eligibility.
	req = req.WithContext(context.WithValue(req.Context(), codexTurnTransportKey{}, ""))
	if a.afterAuth || req.Close || profile == nil || !profile.H1 || profile.H2 || profile.RootCAs != nil || profile.RootCAID != "" || profile.InsecureSkipVerify ||
		profile.Name != codexwire.NativeHTTPProfile().Name || codexwire.CodexCustomCAConfigured() || os.Getenv("SSL_CERT_DIR") != "" {
		return req
	}
	h := req.Header
	for _, name := range []string{"Authorization", "User-Agent", "Originator", "Version", "chatgpt-account-id", "Accept"} {
		if len(h.Values(name)) != 1 || h.Get(name) == "" {
			return req
		}
	}
	if h.Get("Accept") != "text/event-stream" ||
		h.Get("chatgpt-account-id") != owner.GetChatGPTAccountID() || !openAIInferenceBearerMatches(owner, h) ||
		h.Get("Connection") != "" || h.Get("Cookie") != "" || h.Get("Upgrade") != "" {
		return req
	}
	projected := codexTurnHeaderID(h)
	if projected == "" {
		return req
	}
	key := codexTurnDigest(a.identity, projected, req.URL.String(), proxy, profile.Name,
		strconv.FormatInt(valueOrZero(owner.ProxyID), 10), strconv.FormatInt(owner.ID, 10),
		strconv.FormatInt(owner.GetCredentialAsInt64("_token_version"), 10),
		h.Get("Authorization"), h.Get("chatgpt-account-id"), h.Get("Originator"), h.Get("User-Agent"),
		h.Get("x-codex-window-id"), h.Get("x-codex-installation-id"), h.Get("x-codex-beta-features"), h.Get("x-openai-fedramp"))
	return req.WithContext(context.WithValue(req.Context(), codexTurnTransportKey{}, key))
}

// The billing drain can deliberately outlive the client. Its detached
// context alone cannot authorize reuse when the response body is closed.
func CodexTurnClientActive(req *http.Request) bool {
	a, ok := req.Context().Value(codexTurnAdmissionKey{}).(codexTurnAdmission)
	if !ok {
		return false
	}
	select {
	case <-a.clientDone:
		return false
	default:
		return true
	}
}

func CodexTurnHTTPProtected(req *http.Request) bool {
	_, ok := req.Context().Value(codexTurnTransportKey{}).(string)
	return ok
}

func CodexTurnHTTPKey(req *http.Request) string {
	key, _ := req.Context().Value(codexTurnTransportKey{}).(string)
	return key
}

// MarkCodexTurnResponse binds one completion callback to one response. A Go
// response must never count as a confirmed Rust exchange. A nil callback
// still prohibits replay after a scoped request has reached the upstream.
func MarkCodexTurnResponse(resp *http.Response, complete func(int64)) {
	resp.Request = resp.Request.WithContext(context.WithValue(resp.Request.Context(), codexTurnResponseKey{}, complete))
}

func codexHTTPNoReplay(resp *http.Response) bool {
	return codextransport.IsResponse(resp) || isCodexTurnResponse(resp)
}

func isCodexTurnResponse(resp *http.Response) bool {
	if resp == nil || resp.Request == nil {
		return false
	}
	_, turn := resp.Request.Context().Value(codexTurnResponseKey{}).(func(int64))
	return turn
}

func completedCodexTurn(resp *http.Response, data []byte, id string) func(int64) {
	if resp == nil || resp.Request == nil || resp.StatusCode != http.StatusOK {
		return nil
	}
	done, _ := resp.Request.Context().Value(codexTurnResponseKey{}).(func(int64))
	if done == nil || len(data) > 64<<10 || !openAIUnambiguousJSONObject(data) {
		return nil
	}
	root := parseRawJSONView(data)
	result := root.Get("response")
	if root.Get("type").Str != "response.completed" || root.Get("error").Type != gjson.Null ||
		result.Get("status").Str != "completed" || result.Get("id").Str == "" ||
		id != "" && result.Get("id").Str != id || result.Get("error").Type != gjson.Null ||
		result.Get("incomplete_details").Type != gjson.Null {
		return nil
	}
	return done
}

// A Scanner can prefetch a second event in the same Read. Capture the wire
// offset of an actual empty line, not an EOF token or a synthetic delimiter.
// Only the scanner goroutine touches this cursor. The consumer takes the
// offset with its line, and Close checks it against the underlying reads.
type codexTurnCursor struct {
	read, boundary int64
}

func (p *codexTurnCursor) split(resp *http.Response, next bufio.SplitFunc) bufio.SplitFunc {
	if !isCodexTurnResponse(resp) {
		return next
	}
	return func(data []byte, atEOF bool) (int, []byte, error) {
		advance, token, err := next(data, atEOF)
		p.read += int64(advance)
		p.boundary = 0
		if err == nil && token != nil && len(token) == 0 && advance == len(data) &&
			(advance == 1 && data[0] == '\n' || advance == 2 && data[0] == '\r' && data[1] == '\n') {
			p.boundary = p.read
		}
		return advance, token, err
	}
}

// A completed rejection can carry execution evidence. The same test runs
// before credential recovery and before any field, model or account retry.
// A usage-shaped field can prevent replay without being billable.
func codexTurnRejectionBlocksReplay(resp *http.Response, body []byte) bool {
	if !isCodexTurnResponse(resp) || resp.StatusCode < 400 {
		return false
	}
	if !gjson.ValidBytes(body) {
		// An incomplete JSON document or a stream on the error path cannot
		// establish a pre-execution rejection. A plain edge refusal still can.
		raw := bytes.TrimSpace(body)
		return bodyHasSSEFraming(raw) || len(raw) > 0 && (raw[0] == '{' || raw[0] == '[')
	}
	if !openAIUnambiguousJSONObject(body) {
		return true
	}
	var guard openAIResponseReplayGuard
	guard.Observe(body, "response.failed")
	if !guard.CanReplay(nil) {
		return true
	}
	for _, path := range []string{"usage", "response.usage", "data.usage", "data.response.usage", "tool_usage", "response.tool_usage"} {
		if gjson.GetBytes(body, path).Exists() {
			return true
		}
	}
	return false
}

// Use only the provider's unambiguous error envelope. In particular an
// echoed request, malformed count or tool output alone is not a fee.
func codexTurnRejectionUsage(account *Account, body []byte) *OpenAIUsage {
	if !openAIUnambiguousJSONObject(body) {
		return nil
	}
	billing := newOpenAIOverloadBilling(account)
	billing.observeUsage(body, "response.failed")
	if billing.source != "upstream" {
		return nil
	}
	return &billing.metered
}
