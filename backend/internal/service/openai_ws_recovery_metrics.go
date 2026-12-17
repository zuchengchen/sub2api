package service

import (
	"sync/atomic"
	"time"
)

// Fixed process counters. A dial, a lease and a completed request have
// different denominators. Never key these counters by an identity or an error.
var openAIWSRecoveryCounters = map[string]*atomic.Uint64{
	"dial": {}, "forbidden": {}, "reused": {},
	"backoff": {}, "probe": {},
	"bridge_attempt": {}, "bridge_success": {}, "bridge_failure": {},
	"terminal_edge": {}, "output_turns": {}, "first_output_ms": {},
}

func recordOpenAIWSRecoveryEvent(event string) {
	if counter := openAIWSRecoveryCounters[event]; counter != nil {
		counter.Add(1)
	}
}

// RecordOpenAIWSTerminalEdge counts a client-visible failure, after recovery
// options have been exhausted. It is not incremented by a failed attempt.
func RecordOpenAIWSTerminalEdge(detail *OpenAIWSRecoveryDetail) {
	if detail != nil && detail.BridgeDenied != "" {
		recordOpenAIWSEdgeAction("native_denied_" + detail.BridgeDenied)
	}
	recordOpenAIWSRecoveryEvent("terminal_edge")
}

// SnapshotOpenAIWSRecovery returns a copy for the authenticated Ops surface.
func SnapshotOpenAIWSRecovery() map[string]uint64 {
	result := make(map[string]uint64, len(openAIWSRecoveryCounters))
	for name, counter := range openAIWSRecoveryCounters {
		result[name] = counter.Load()
	}
	return result
}

// Record the first usable payload once per upstream turn. This signal is
// independent of the configured semantic/visible TTFT and replay boundary.
func observeOpenAIWSFirstOutput(event string, payload []byte, elapsed time.Duration) bool {
	if elapsed < 0 || event == "error" || event == "response.failed" {
		return false
	}
	if !openAIStreamDataStartsVisibleOutput(string(payload), event) {
		return false
	}
	openAIWSRecoveryCounters["first_output_ms"].Add(uint64(elapsed.Milliseconds()))
	recordOpenAIWSRecoveryEvent("output_turns")
	return true
}
