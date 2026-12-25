package repository

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync/atomic"

	"github.com/Wei-Shaw/sub2api/internal/pkg/codextransport"
	"github.com/Wei-Shaw/sub2api/internal/pkg/codexwire"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/Wei-Shaw/sub2api/internal/service"
)

type codexOAuthAttemptKey struct{}

// One refresh or exchange owns this marker, including redirects and response
// decoding. An IPC error can otherwise look like a generic req or proxy error.
func trackCodexOAuthDelivery(ctx context.Context) (context.Context, *atomic.Bool) {
	flag := new(atomic.Bool)
	return context.WithValue(ctx, codexOAuthAttemptKey{}, flag), flag
}

// Only the OAuth client constructs these token bodies. Other registrations
// and unrelated uses of the privacy client stay on their original transports.
func (t *codexDeviceRoundTripper) rustAuxiliaryOwner(r *http.Request, body []byte) (int64, bool) {
	id := service.CodexAuxiliaryAccountFromContext(r.Context())
	if t.authCode || t.refresh {
		if r.Method != http.MethodPost || r.URL.Path != "/oauth/token" || r.URL.RawQuery != "" {
			return 0, false
		}
		if t.authCode {
			form, err := url.ParseQuery(string(body))
			owner, ok := service.CodexLoginOwner(r.Context())
			return owner, ok && err == nil && form.Get("grant_type") == "authorization_code" && form.Get("client_id") == openai.ClientID
		}
		var grant struct {
			Client string `json:"client_id"`
			Type   string `json:"grant_type"`
		}
		// Import has no account to enroll in a batch. Plan(0, ..., true)
		// can route it to Rust only under a valid all-accounts policy.
		owner := id > 0 || service.CodexRefreshImportFromContext(r.Context())
		return id, owner && json.Unmarshal(body, &grant) == nil &&
			grant.Type == "refresh_token" && grant.Client == openai.ClientID
	}
	// The POST redemption path has separate write and idempotency semantics.
	return id, id > 0 && r.Method == http.MethodGet && isCodexQuotaRequest(r)
}

func rustAuxiliaryHeaders(r *http.Request, ordered []codexwire.HeaderKV) [][2]string {
	// Rebuild the transport-owned field once after filtering hop-by-hop
	// names. Never inherit a browser or caller-supplied encoding list.
	blocked := map[string]bool{"accept-encoding": true}
	for name, values := range r.Header {
		if strings.EqualFold(name, "Connection") {
			for _, value := range values {
				for _, field := range strings.Split(value, ",") {
					blocked[strings.ToLower(strings.TrimSpace(field))] = true
				}
			}
		}
	}
	outbound := service.CodexTransportHeaders(ordered)
	kept := outbound[:0]
	for _, field := range outbound {
		if !blocked[field[0]] {
			kept = append(kept, field)
		}
	}
	return kept
}

// A nil response and nil error explicitly authorize exactly one original Go
// attempt. When non-nil, the second result must be claimed at the first
// application write. A failed dial or a refused stream consumes no grant.
func (t *codexDeviceRoundTripper) tryRustAuxiliary(r *http.Request, headers http.Header, ordered []codexwire.HeaderKV, body []byte, id int64, eligible bool) (*http.Response, *atomic.Bool, error) {
	ctx := r.Context()
	oauthAttempt, _ := ctx.Value(codexOAuthAttemptKey{}).(*atomic.Bool)
	if oauthAttempt != nil && oauthAttempt.Load() {
		return nil, nil, service.ErrCodexOAuthDeliveryUnknown
	}
	if !eligible {
		return nil, nil, nil
	}
	decision := codextransport.Plan(id, headers, true)
	if decision.Rust {
		if err := decision.Check(); err != nil {
			return nil, nil, err
		}
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		var key string
		if t.refresh || t.authCode {
			if oauthAttempt != nil && !oauthAttempt.CompareAndSwap(false, true) {
				return nil, nil, service.ErrCodexOAuthDeliveryUnknown
			}
			key = codexAuthPoolKey(ctx, r.URL.String(), headers, body)
		} else {
			key = codexQuotaPoolKey(ctx, headers)
		}
		scope := sha256.Sum256([]byte(key))
		outbound := rustAuxiliaryHeaders(r, ordered)
		outbound = append(outbound, [2]string{"accept-encoding", codexReleaseAcceptEncoding})
		response, err := decision.OpenHTTP(ctx, codextransport.Request{
			URL: r.URL.String(), Method: r.Method, Headers: outbound,
			Proxy: t.proxyURL, TimeoutMS: t.timeout.Milliseconds(), Scope: hex.EncodeToString(scope[:]),
		}, body, true)
		if err == nil {
			response.Request = r
			decompressResponseBody(response)
			return response, nil, nil
		}
		if !decision.Fallback(ctx, err, true) {
			return nil, nil, err
		}
		// Only positive proof of non-delivery can reach this handoff.
		// Release the Rust reservation before Go dials or negotiates TLS.
		if oauthAttempt != nil {
			oauthAttempt.Store(false)
		}
	}
	codextransport.RecordGo(false)
	if (t.refresh || t.authCode) && os.Getenv(codextransport.RolloutEnv) != "" {
		return nil, oauthAttempt, nil
	}
	return nil, nil, nil
}
