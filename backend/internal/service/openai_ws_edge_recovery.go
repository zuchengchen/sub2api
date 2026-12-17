package service

import (
	"errors"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
)

const (
	OpenAIWSEdgeCooldown            = "ws_edge_cooldown"
	OpenAIWSEdgeProbePending        = "ws_edge_probe_pending"
	OpenAIWSEdgeConfirmationTimeout = "ws_edge_confirmation_timeout"
	OpenAIWSEdgeConfirmationPending = "ws_edge_confirmation_pending"
)

// OpenAIWSRecoveryDetail belongs to one handshake or one local admission
// decision. Only fixed codes and timing evidence may enter the ops trail.
// retryAt retains the monotonic deadline for delivery, not a second timer.
type OpenAIWSRecoveryDetail struct {
	Cause        string `json:"cause"`
	BridgeDenied string `json:"bridge_denied,omitempty"`
	HTTPBackoff  string `json:"http_backoff,omitempty"`
	RetryAfterMS int64  `json:"retry_after_ms,omitempty"`
	Probe        bool   `json:"probe,omitempty"`
	retryAt      time.Time
}

func (d *OpenAIWSRecoveryDetail) captureDelay(now time.Time) {
	if left := d.retryAt.Sub(now); left > 0 {
		d.RetryAfterMS = int64((left + time.Millisecond - 1) / time.Millisecond)
	}
}

func (d *OpenAIWSRecoveryDetail) RetryAfterSeconds(now time.Time) int64 {
	if d == nil || !d.retryAt.After(now) {
		return 0
	}
	return int64((d.retryAt.Sub(now) + time.Second - 1) / time.Second)
}

// An established backoff or independently authorized HTTP confirmation
// can return this sentinel. A confirmation timeout cannot authorize a bridge.
type openAIWSEdgeBlocked struct{ detail *OpenAIWSRecoveryDetail }

func (*openAIWSEdgeBlocked) Error() string { return errOpenAIWSEdgeBackoff.Error() }
func (*openAIWSEdgeBlocked) Unwrap() error { return errOpenAIWSEdgeBackoff }

// An HTTP request can fall back independently of whether its WS handshake
// contributes to a cooldown. Do not infer a native bridge decision or publish
// a local cooldown as a client retry deadline.
func (e *openAIWSDialError) setHTTPEdgeRecovery(lease *openAIWSEdgeDialLease) {
	if e.StatusCode != http.StatusForbidden || !openAIWSDialForbiddenIsEdge(e) {
		return
	}
	d := &OpenAIWSRecoveryDetail{Cause: "ws_edge_handshake", Probe: lease != nil && lease.probe}
	switch {
	case lease == nil || lease.registry == nil:
		d.HTTPBackoff = "unscoped"
	case lease.tripped:
		d.HTTPBackoff = "cooldown_started"
	case lease.observed:
		d.HTTPBackoff = "observed"
	default:
		d.HTTPBackoff = "ignored"
	}
	e.edgeRecovery = d
}

func (e *openAIWSDialError) setEdgeRecovery(lease *openAIWSEdgeDialLease) {
	if e.StatusCode != http.StatusForbidden || !openAIWSDialForbiddenIsEdge(e) {
		return
	}
	d := &OpenAIWSRecoveryDetail{Cause: "ws_edge_handshake"}
	switch {
	case lease == nil || lease.registry == nil:
		d.BridgeDenied = "unscoped"
	case e.ResponseHeaders.Get("Retry-After") != "":
		d.BridgeDenied = "upstream_retry_after"
	case !lease.tripped:
		d.BridgeDenied = "confirmation_required"
	default:
		d.retryAt = lease.blockedUntil
		d.captureDelay(time.Now())
		e.edgeBackoffActivated = true
	}
	d.Probe = lease != nil && lease.probe
	e.edgeRecovery = d
}

// A local skip never contributes a fabricated upstream status. A real
// rejection already has exactly one ws_dial_rejected event from the dialer.
func recordOpenAIWSLocalRecovery(c *gin.Context, account *Account, d *OpenAIWSRecoveryDetail) {
	if d == nil || c == nil || account == nil {
		return
	}
	id, name := opsUpstreamWSProxyAttribution(account)
	appendOpsUpstreamError(c, OpsUpstreamErrorEvent{Platform: account.Platform, AccountID: account.ID, AccountName: account.Name, ProxyID: id, ProxyName: name,
		Kind: "ws_edge_backoff", Stage: "ws_recovery", Scope: string(GatewayFailureScopeRequest), Reason: d.Cause, Message: "WebSocket handshake deferred locally", WSRecovery: d})
}

func openAIWSNativeEdgeFailure(c *gin.Context, account *Account, err error) *UpstreamFailoverError {
	var blocked *openAIWSEdgeBlocked
	if errors.As(err, &blocked) {
		recordOpenAIWSLocalRecovery(c, account, blocked.detail)
		return openAIWSNativeEdgeBackoffError(blocked.detail)
	}
	var f *UpstreamFailoverError
	if !errors.As(err, &f) || f.WSRecovery == nil || f.Reason != OpenAIWSEdgeForbiddenReason {
		return nil
	}
	if f.StatusCode == http.StatusServiceUnavailable {
		recordOpenAIWSLocalRecovery(c, account, f.WSRecovery)
	}
	return f
}
