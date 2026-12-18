package service

import (
	"context"
	"errors"
	"net/http"
	"sync/atomic"
)

// The key space is fixed at startup. Neither an incoming label nor a response
// string may extend it. Snapshots are process-local, concurrent samples.
type openAIWSCounters map[string]*atomic.Uint64

func newOpenAIWSCounters(names ...string) openAIWSCounters {
	counters := make(openAIWSCounters, len(names))
	for _, name := range names {
		counters[name] = &atomic.Uint64{}
	}
	return counters
}

func (c openAIWSCounters) add(key string) {
	if counter := c[key]; counter != nil {
		counter.Add(1)
	}
}

func (c openAIWSCounters) snapshot() map[string]uint64 {
	out := make(map[string]uint64, len(c))
	for key, counter := range c {
		out[key] = counter.Load()
	}
	return out
}

var openAIWSReuseMisses = newOpenAIWSCounters("forced_new", "identity", "model_protocol",
	"credential_revision", "stale", "busy", "capacity", "target_changed", "empty", "routing_affinity")

var openAIWSEdgeActions = newOpenAIWSCounters(
	"adaptive_extend", "adaptive_hit", "adaptive_recovered", "http_confirmation_shared", "http_inflight_at_first_rejection",
	"native_wait", "native_resumed", "native_wait_timeout", "native_wait_canceled",
	"http_wait", "http_resumed", "http_wait_timeout", "http_wait_canceled",
	"fill_blocked", "fill_no_demand", "fill_target_changed", "fill_auth_changed", "fill_canceled",
	"fill_failed", "fill_edge_rejected", "fill_admitted",
	"http_allowed", "http_attempt", "http_not_sent", "http_success", "http_failure",
	"http_denied_disabled", "http_denied_reason", "http_denied_output", "http_denied_continuation",
	"http_denied_deadline", "http_denied_marshal",
	"native_allowed", "native_denied_unscoped", "native_denied_upstream_retry_after", "native_denied_confirmation_required",
	"native_denied_replay_unsafe", "native_denied_account_ineligible", "native_denied_continuation", "native_denied_prewarm",
	"native_denied_retry_or_preconnect", "native_denied_bridge_disabled", "native_denied_tool_history",
	"native_denied_unproven_history", "native_denied_protocol_mismatch", "native_denied_execution_evidence",
	"native_denied_budget_exhausted", "native_denied_retry_or_continuation",
	"http_stream_first", "http_stream_subsequent", "http_unary_first", "http_unary_subsequent",
	"ctx_pool_first", "ctx_pool_subsequent", "passthrough_first", "passthrough_subsequent",
)

func recordOpenAIWSReuseMiss(reason string)  { openAIWSReuseMisses.add(reason) }
func recordOpenAIWSEdgeAction(reason string) { openAIWSEdgeActions.add(reason) }

func recordOpenAIWSBusinessWrite(count *atomic.Uint64, origin string) {
	if count.Add(1) == 1 {
		recordOpenAIWSEdgeAction(origin + "_first")
	} else {
		recordOpenAIWSEdgeAction(origin + "_subsequent")
	}
}

var openAIWSDials = func() map[string]openAIWSCounters {
	dials := make(map[string]openAIWSCounters)
	for _, origin := range []string{"http_stream", "http_unary", "ctx_pool", "passthrough", "live"} {
		for _, purpose := range []string{"initial", "reconnect", "fill", "confirmation", "probe", "preconnect"} {
			dials[origin+"/"+purpose] = newOpenAIWSCounters("started", "success", "edge_403", "unknown_403",
				"account_403", "model_403", "model_other", "unauthorized", "canceled", "other_error")
		}
	}
	return dials
}()

func openAIWSDialOrigin(ctx context.Context, req openAIWSAcquireRequest) string {
	switch {
	case openAIWSCompressionDisabled(ctx):
		return "live"
	case req.httpOrigin && req.httpStream:
		return "http_stream"
	case req.httpOrigin:
		return "http_unary"
	case req.passthrough:
		return "passthrough"
	default:
		return "ctx_pool"
	}
}

func startOpenAIWSDial(ctx context.Context, req openAIWSAcquireRequest) openAIWSCounters {
	purpose := "initial"
	switch {
	case req.backgroundFill || req.CookieWarmup:
		purpose = "fill"
	case req.preconnect:
		purpose = "preconnect"
	case req.edgeProbe:
		purpose = "probe"
	case req.edgeConfirm:
		purpose = "confirmation"
	case req.reconnecting:
		purpose = "reconnect"
	}
	row := openAIWSDials[openAIWSDialOrigin(ctx, req)+"/"+purpose]
	row.add("started")
	recordOpenAIWSRecoveryEvent("dial")
	return row
}

func (row openAIWSCounters) finish(status int, headers http.Header, err error) {
	if status == http.StatusForbidden {
		recordOpenAIWSRecoveryEvent("forbidden")
	}
	if err == nil && status < 400 {
		row.add("success")
		return
	}
	dial := &openAIWSDialError{StatusCode: status, ResponseHeaders: headers, Err: err}
	var handshake *openAIWSHandshakeError
	if errors.As(err, &handshake) {
		dial.ResponseBody = handshake.Body
	}
	switch {
	case status == http.StatusForbidden:
		switch openAIWSDialRejectClass(dial) {
		case string(OpenAIWSEdgeForbiddenReason):
			row.add("edge_403")
		case string(OpenAIModelUnavailableReason):
			row.add("model_403")
		case "account_forbidden":
			row.add("account_403")
		default:
			row.add("unknown_403")
		}
	case status == http.StatusUnauthorized:
		row.add("unauthorized")
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		row.add("canceled")
	case isOpenAIRequestScopedModelError(status, dial.ResponseBody):
		row.add("model_other")
	default:
		row.add("other_error")
	}
}

type OpenAIWSTransportSnapshot struct {
	Pool                OpenAIWSPoolObservationSnapshot `json:"pool"`
	AdaptiveHTTPEnabled bool                            `json:"adaptive_http_enabled"`
	Dials               map[string]map[string]uint64    `json:"dials"`
	ReuseMisses         map[string]uint64               `json:"reuse_misses"`
	Actions             map[string]uint64               `json:"actions"`
}

func (s *OpsService) SnapshotOpenAIWSTransport() OpenAIWSTransportSnapshot {
	snapshot := OpenAIWSTransportSnapshot{
		Pool:                processOpenAIWSPool.snapshot(),
		AdaptiveHTTPEnabled: s != nil && s.cfg != nil && s.cfg.Gateway.OpenAIWS.AdaptiveHTTPEnabled,
		Dials:               make(map[string]map[string]uint64, len(openAIWSDials)),
		ReuseMisses:         openAIWSReuseMisses.snapshot(), Actions: openAIWSEdgeActions.snapshot(),
	}
	for name, counters := range openAIWSDials {
		snapshot.Dials[name] = counters.snapshot()
	}
	return snapshot
}
