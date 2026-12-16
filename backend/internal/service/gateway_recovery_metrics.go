package service

import (
	"sync/atomic"
	"time"
)

// Only process totals go to the existing monitoring-gated endpoint. Keep
// names fixed. Do not label by user, account, model, error or credential.
var gatewayRecoveryCounters = map[string]*atomic.Uint64{
	"openai_first_send": {}, "openai_extra_send": {}, "openai_recovery_send": {},
	"queue_admitted": {}, "queue_denied": {}, "queue_canceled": {}, "queue_wait_us": {},
	"usage_request_timeout": {}, "usage_request_canceled": {},
	"usage_query_timeout": {}, "usage_query_canceled": {},
	"usage_user_unavailable": {}, "usage_unknown": {},
}

// Count a budgeted business write at the last admission check, independently
// of whether the provider received it. Auth resends and dials do not count.
func recordOpenAIBusinessSend(ordinal int, recovering bool) {
	if ordinal == 1 {
		gatewayRecoveryCounters["openai_first_send"].Add(1)
	} else {
		gatewayRecoveryCounters["openai_extra_send"].Add(1)
		if recovering {
			gatewayRecoveryCounters["openai_recovery_send"].Add(1)
		}
	}
}

// RecordOpenAIOverloadQueue measures decisions that interrupted selection,
// including a full lane or a cancellation. Immediate passes are excluded.
func RecordOpenAIOverloadQueue(elapsed time.Duration, admitted, canceled bool) {
	gatewayRecoveryCounters["queue_wait_us"].Add(uint64(max(0, elapsed.Microseconds())))
	switch {
	case admitted:
		gatewayRecoveryCounters["queue_admitted"].Add(1)
	case canceled:
		gatewayRecoveryCounters["queue_canceled"].Add(1)
	default:
		gatewayRecoveryCounters["queue_denied"].Add(1)
	}
}

// RecordUsageBalanceFailure accepts only the handler's classified reasons.
func RecordUsageBalanceFailure(reason string) {
	switch reason {
	case "request_timeout", "request_canceled", "query_timeout", "query_canceled", "user_unavailable":
		gatewayRecoveryCounters["usage_"+reason].Add(1)
	default:
		gatewayRecoveryCounters["usage_unknown"].Add(1)
	}
}

// SnapshotGatewayRecovery returns a private copy of monotonic process counters.
func SnapshotGatewayRecovery() map[string]uint64 {
	values := make(map[string]uint64, len(gatewayRecoveryCounters))
	for name, counter := range gatewayRecoveryCounters {
		values[name] = counter.Load()
	}
	return values
}
