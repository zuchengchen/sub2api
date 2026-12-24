package codextransport

import (
	"context"
	"sync/atomic"
	"time"
)

type counters struct {
	attempts, errors, success, goCount, micros, rustWrites, goWrites atomic.Uint64
}

var stats struct {
	http, ws                                                                            counters
	inflight                                                                            atomic.Int64
	outage                                                                              atomic.Int64
	fallback, blocked, recovered, duration, unavailable, held, beforeSend, streamErrors atomic.Uint64
}

func (c *counters) observe(start time.Time, err error) {
	c.attempts.Add(1)
	c.micros.Add(uint64(time.Since(start).Microseconds()))
	if err != nil {
		c.errors.Add(1)
		return
	}
	c.success.Add(1)
}

func RecordGo(ws bool) {
	if ws {
		stats.ws.goCount.Add(1)
	} else {
		stats.http.goCount.Add(1)
	}
}

// RecordWrite counts acknowledged application writes, excluding prewarm,
// control traffic, and attempts that failed before the upstream write.
func RecordWrite(rust bool) {
	if rust {
		stats.ws.rustWrites.Add(1)
	} else {
		stats.ws.goWrites.Add(1)
	}
}

type Metrics struct {
	RustWrites      uint64 `json:"rust_writes"`
	GoWrites        uint64 `json:"go_writes"`
	RustAttempts    uint64 `json:"rust_attempts"`
	RustResponses   uint64 `json:"rust_responses"`
	GoAttempts      uint64 `json:"go_attempts"`
	TransportErrors uint64 `json:"transport_errors"`
	HeaderTimeUS    uint64 `json:"header_time_us"`
}

func (c *counters) snapshot() Metrics {
	return Metrics{RustWrites: c.rustWrites.Load(), GoWrites: c.goWrites.Load(), RustAttempts: c.attempts.Load(), RustResponses: c.success.Load(), GoAttempts: c.goCount.Load(), TransportErrors: c.errors.Load(), HeaderTimeUS: c.micros.Load()}
}

type Status struct {
	Resources
	Mode              string  `json:"mode"`
	Selected          int     `json:"selected_accounts"`
	Version           string  `json:"target_version"`
	Protocol          string  `json:"protocol_version,omitempty"`
	Build             string  `json:"build,omitempty"`
	Healthy           bool    `json:"healthy"`
	HTTP              Metrics `json:"http"`
	WS                Metrics `json:"ws"`
	InFlight          int64   `json:"in_flight"`
	StreamErrors      uint64  `json:"stream_errors"`
	Fallback          uint64  `json:"fallbacks"`
	SocketUnavailable uint64  `json:"socket_unavailable"`
	Held              uint64  `json:"recovery_holds"`
	BeforeSend        uint64  `json:"connect_failures"`
	Blocked           uint64  `json:"blocked_replays"`
	Recoveries        uint64  `json:"recoveries"`
	OutageMS          uint64  `json:"degraded_ms"`
	Degraded          bool    `json:"degraded"`
}

// Snapshot is for the authorized operations endpoint only. An observation
// never changes the rollout, establishes a session or resets the circuit.
func Snapshot(ctx context.Context) Status {
	p := current()
	s := Status{Mode: p.Mode, Selected: len(p.Accounts), Version: Version, HTTP: stats.http.snapshot(), WS: stats.ws.snapshot(),
		InFlight: stats.inflight.Load(), StreamErrors: stats.streamErrors.Load(), Fallback: stats.fallback.Load(),
		SocketUnavailable: stats.unavailable.Load(), Held: stats.held.Load(), BeforeSend: stats.beforeSend.Load(),
		Blocked: stats.blocked.Load(), Recoveries: stats.recovered.Load(), OutageMS: stats.duration.Load()}
	if since := stats.outage.Load(); since > 0 {
		s.Degraded = true
		s.OutageMS += uint64(max(int64(0), time.Now().UnixMilli()-since))
	}
	if p != disabled {
		probe, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
		defer cancel()
		if _, r, err := send(probe, Request{Op: "health", TimeoutMS: 250}, nil); err == nil {
			s.Resources = r.Resources
			s.Build = r.Build
			s.Protocol = r.Version
			s.Healthy = true
		}
	}
	return s
}
