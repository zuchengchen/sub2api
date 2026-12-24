package service

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
)

// openAIWSUpstreamForbiddenReason classifies a 403 on the upstream WebSocket
// handshake. It is deliberately distinct from auth_failed (401):
//
//   - 401 has an in-place recovery (token refresh) and is a credential signal.
//   - A handshake 403 from chatgpt.com is usually issued by the edge in front
//     of the Codex backend (Cloudflare challenge / bot-management), scoped to
//     the egress IP and transport fingerprint rather than the account. The same
//     account routinely keeps succeeding on other connections and over HTTP.
//
// Treating it as auth_failed returned the 403 straight to the client with no
// HTTP fallback and no account switch.
const openAIWSUpstreamForbiddenReason = "upstream_forbidden"

const (
	OpenAIWSEdgeForbiddenReason    GatewayFailureReason = "edge_forbidden"
	OpenAIWSUnknownForbiddenReason GatewayFailureReason = "unknown_forbidden"
)

// IsOpenAIWSHandshakeRejection excludes explicit credential, model and
// account rejections. A plain 403 alone cannot identify the edge.
func (e *UpstreamFailoverError) IsOpenAIWSHandshakeRejection() bool {
	if e == nil || e.Stage == GatewayFailureStageAccountAuth {
		return false
	}
	// During local backoff there is no upstream status to attribute to a dial.
	return (e.StatusCode == http.StatusServiceUnavailable && e.Reason == OpenAIWSEdgeForbiddenReason) ||
		(e.StatusCode == http.StatusForbidden && (e.Reason == OpenAIWSEdgeForbiddenReason || e.Reason == OpenAIWSUnknownForbiddenReason))
}

const openAIWSDialRejectBodyMaxBytes = 1024

// openAIWSDialForbidden returns the dial error when err is an upstream
// WebSocket handshake rejected with 403.
func openAIWSDialForbidden(err error) (*openAIWSDialError, bool) {
	var dialErr *openAIWSDialError
	if err == nil || !errors.As(err, &dialErr) || dialErr == nil || dialErr.StatusCode != http.StatusForbidden {
		return nil, false
	}
	return dialErr, true
}

// A handshake rejection is an edge signal only with positive, consistent
// transport evidence. An unidentified 403 is not an account strike either.
func openAIWSDialForbiddenIsEdge(dialErr *openAIWSDialError) bool {
	return openAIWSEdgeBackoffEligibleFailure(dialErr)
}

func openAIWSDialRejectClass(dialErr *openAIWSDialError) string {
	if dialErr != nil && isOpenAIRequestScopedModelError(dialErr.StatusCode, dialErr.ResponseBody) {
		return string(OpenAIModelUnavailableReason)
	}
	if dialErr != nil && dialErr.StatusCode == http.StatusForbidden {
		if openAIWSDialForbiddenIsEdge(dialErr) {
			return string(OpenAIWSEdgeForbiddenReason)
		}
		// Account penalties require an actual structured rejection. An arbitrary
		// JSON object, a clipped response or bare text cannot identify its issuer.
		if openAIUnambiguousJSONObject(dialErr.ResponseBody) {
			err := parseRawJSONView(dialErr.ResponseBody).Get("error")
			if openAIStream403AccountFailure(dialErr.ResponseBody, "") || err.Get("type").Str == "permission_error" || err.Get("code").Str == "account_forbidden" || err.Get("code").Str == "account_deactivated" {
				return "account_forbidden"
			}
		}
		return string(OpenAIWSUnknownForbiddenReason)
	}
	return "handshake_rejected"
}

// recordOpenAIWSDialRejected keeps the upstream handshake evidence (status,
// edge headers, body prefix) on the request's ops attempt trail. Production
// runs at error log level, so the info-level acquire_fail line is not enough
// to tell an edge block from an account rejection after the fact.
func recordOpenAIWSDialRejected(c *gin.Context, account *Account, err error) {
	var dialErr *openAIWSDialError
	if c == nil || account == nil || !errors.As(err, &dialErr) || dialErr == nil {
		return
	}
	status := dialErr.StatusCode
	reason := openAIWSDialRejectClass(dialErr)
	if status == 0 {
		status = incompleteOpenAIWSRejectionStatus(err)
		reason = "ws_rejection_incomplete"
	}
	if status < http.StatusBadRequest {
		return
	}
	headers := dialErr.ResponseHeaders
	detail := []string{}
	for _, name := range []string{"server", "cf-ray", "cf-mitigated", "content-type"} {
		if value := strings.TrimSpace(headers.Get(name)); value != "" {
			detail = append(detail, name+"="+truncateString(value, 128))
		}
	}
	body := strings.TrimSpace(string(dialErr.ResponseBody))
	if body != "" {
		detail = append(detail, "body="+sanitizeUpstreamErrorMessage(truncateString(body, openAIWSDialRejectBodyMaxBytes)))
	}
	proxyID, proxyName := opsUpstreamWSProxyAttribution(account)
	appendOpsUpstreamError(c, OpsUpstreamErrorEvent{
		ProxyID:            proxyID,
		ProxyName:          proxyName,
		Platform:           account.Platform,
		AccountID:          account.ID,
		AccountName:        account.Name,
		UpstreamStatusCode: status,
		UpstreamRequestID:  strings.TrimSpace(headers.Get("x-request-id")),
		Kind:               "ws_dial_rejected",
		WSRecovery:         dialErr.edgeRecovery,
		Stage:              "ws_handshake",
		Reason:             reason,
		Message:            strings.TrimSpace(err.Error()),
		Detail:             strings.Join(detail, " "),
	})
}

// newOpenAIWSDialForbiddenFailoverError switches a not-yet-started WebSocket
// session to another account. Only a structured (account-level) 403 is fed to
// the account 403 policy; edge blocks never consume the account strike budget.
func (s *OpenAIGatewayService) newOpenAIWSDialForbiddenFailoverError(ctx context.Context, account *Account, canonicalModel string, dialErr *openAIWSDialError) *UpstreamFailoverError {
	shouldDisable := false
	reason := GatewayFailureReason(openAIWSDialRejectClass(dialErr))
	if reason == "account_forbidden" {
		shouldDisable = s.handleOpenAIAccountUpstreamError(ctx, account, dialErr.StatusCode, dialErr.ResponseHeaders, dialErr.ResponseBody, canonicalModel)
	}
	message := "upstream websocket handshake forbidden"
	if dialErr.Err != nil {
		message = sanitizeUpstreamErrorMessage(strings.TrimSpace(dialErr.Err.Error()))
	}
	failure := s.newOpenAIAccountFailoverError(account, dialErr.StatusCode, dialErr.ResponseHeaders, dialErr.ResponseBody, message, shouldDisable, false)
	if failure.Reason == "" && !failure.RequestScopedTransient && (reason == OpenAIWSEdgeForbiddenReason || reason == OpenAIWSUnknownForbiddenReason) {
		failure.WSRecovery = dialErr.edgeRecovery
		failure.Reason = reason
		failure.Scope = GatewayFailureScopeRequest
	}
	return failure
}
