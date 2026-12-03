package service

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"time"
)

type openAICooldownAuthProbeKey struct{}

type openAICooldownAuthProbeRoute struct {
	proxyID  int64
	proxyURL string
}

func (route openAICooldownAuthProbeRoute) matchesAccountProxy(account *Account) bool {
	if account == nil || route.proxyID != valueOrZero(account.ProxyID) {
		return false
	}
	if route.proxyID == 0 {
		return account.ProxyID == nil
	}
	return account.Proxy != nil && account.Proxy.ID == route.proxyID && account.Proxy.URL() == route.proxyURL
}

// A real Responses request can identify an invalid credential during cooldown.
// Keep the existing 429 deadline, even if the request succeeds after recovery.
func (s *OpenAIGatewayService) probeOpenAICooldownAuth(ctx context.Context, accountID int64) {
	if s == nil || s.accountRepo == nil || s.httpUpstream == nil || s.openAITokenProvider == nil || ctx.Err() != nil {
		return
	}
	account, err := s.accountRepo.GetByID(ctx, accountID)
	if err != nil || !shouldProbeOpenAICooldownAuth(account, time.Now()) || account.ID != accountID {
		return
	}
	route := openAICooldownAuthProbeRoute{proxyID: valueOrZero(account.ProxyID), proxyURL: resolveAccountProxyURL(account)}
	if !route.matchesAccountProxy(account) {
		// A missing configured proxy must not send the account's token directly.
		return
	}

	ctx = context.WithValue(ctx, openAICooldownAuthProbeKey{}, route)
	req, err := newOpenAIAccessProbeRequest(ctx, account)
	if err != nil || s.prepareOpenAICodexProbeRequest(req, account) != nil ||
		!sentOpenAIAccessTokenMatches(account, openAITestResponseAuthorization(account, req)) {
		return
	}
	resp, err := s.doOpenAIInferenceUpstream(req, route.proxyURL, account)
	if resp != nil && resp.Body != nil {
		defer resp.Body.Close()
	}
	if err != nil || resp == nil || ctx.Err() != nil {
		slog.Debug("openai_cooldown_auth_probe_request_failed", "account_id", accountID)
		return
	}
	if resp.StatusCode != http.StatusUnauthorized {
		slog.Debug("openai_cooldown_auth_probe_result", "account_id", accountID, "status", resp.StatusCode)
		return
	}

	attempt, tracked := openAIInferenceUnauthorizedHTTPAttempt(resp)
	if !tracked || attempt.account == nil || attempt.account.ID != accountID ||
		!sentOpenAIAccessTokenMatches(attempt.account, openAITestResponseAuthorization(attempt.account, resp.Request)) {
		slog.Debug("openai_cooldown_auth_probe_unattributed_401", "account_id", accountID)
		return
	}
	var body []byte
	if resp.Body != nil {
		body, _ = io.ReadAll(io.LimitReader(resp.Body, openAIUpstreamErrorBodyReadLimitForConfig(s.cfg)))
	}
	if ctx.Err() != nil {
		return
	}
	s.recordOpenAIInferenceUnauthorized(ctx, attempt.account, body)
	slog.Info("openai_cooldown_auth_probe_upstream_401", "account_id", accountID, "status", resp.StatusCode)
}
