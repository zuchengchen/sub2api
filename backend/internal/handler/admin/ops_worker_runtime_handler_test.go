//go:build unit

package admin

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/Wei-Shaw/sub2api/internal/workerruntime"
	"github.com/stretchr/testify/require"
)

func TestOpsHandlerWorkerRuntimeStatusUnavailable(t *testing.T) {
	h := NewOpsHandler(newMonitoringEnabledOpsService())
	r := newOpsSystemLogTestRouter(h, true)

	response := httptest.NewRecorder()
	r.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/workers/status", nil))

	require.Equal(t, http.StatusServiceUnavailable, response.Code)
}

func TestOpsHandlerWorkerRuntimeStatusUnavailableWithoutOpsService(t *testing.T) {
	h := NewOpsHandler(nil)
	h.SetWorkerRuntime(newStartedRuntimeForHandler(t))
	r := newOpsSystemLogTestRouter(h, true)

	response := httptest.NewRecorder()
	r.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/workers/status", nil))

	require.Equal(t, http.StatusServiceUnavailable, response.Code)
}

func TestOpsHandlerWorkerRuntimeStatusMonitoringDisabled(t *testing.T) {
	h := NewOpsHandler(service.NewOpsService(nil, nil, &config.Config{
		Ops: config.OpsConfig{Enabled: false},
	}, nil, nil, nil, nil, nil, nil))
	h.SetWorkerRuntime(newStartedRuntimeForHandler(t))
	r := newOpsSystemLogTestRouter(h, true)

	response := httptest.NewRecorder()
	r.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/workers/status", nil))

	require.Equal(t, http.StatusNotFound, response.Code)
	require.NotContains(t, response.Body.String(), "codex_transport")
}

func TestOpsHandlerWorkerRuntimeStatusCodexTransport(t *testing.T) {
	h := NewOpsHandler(newMonitoringEnabledOpsService())
	h.SetWorkerRuntime(newStartedRuntimeForHandler(t))
	r := newOpsSystemLogTestRouter(h, true)
	dir := t.TempDir()
	t.Setenv("SUB2API_CODEX_RUST_SOCKET", filepath.Join(dir, "unavailable.sock"))
	for _, tc := range []struct {
		mode, config string
		selected     int
	}{
		{"off", "", 0},
		{"selected", `{"mode":"selected","accounts":[92361475,92361476]}`, 2},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			var file string
			if tc.config != "" {
				file = filepath.Join(dir, "rollout.json")
				require.NoError(t, os.WriteFile(file, []byte(tc.config), 0600))
			}
			t.Setenv("SUB2API_CODEX_RUST_ROLLOUT_FILE", file)
			response := httptest.NewRecorder()
			r.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/workers/status", nil))
			require.Equal(t, http.StatusOK, response.Code)
			var body struct {
				Data struct {
					Transport map[string]any `json:"codex_transport"`
				} `json:"data"`
			}
			require.NoError(t, json.Unmarshal(response.Body.Bytes(), &body))
			s := body.Data.Transport
			require.Equal(t, tc.mode, s["mode"])
			require.Equal(t, float64(tc.selected), s["selected_accounts"])
			require.Equal(t, "0.177.3", s["target_version"])
			require.Equal(t, false, s["healthy"])
			require.NotContains(t, s, "protocol_version")
			require.NotContains(t, s, "build")
			confirmed, ok := s["confirmed"].(map[string]any)
			require.True(t, ok)
			require.Len(t, confirmed, 5)
			for _, key := range []string{"http_unary", "http_sse", "http_via_ws", "ws_ctx_pool", "ws_passthrough"} {
				require.IsType(t, float64(0), confirmed[key])
			}
			for _, key := range []string{"http", "ws", "in_flight", "fallbacks", "blocked_replays", "recoveries", "degraded_ms", "degraded"} {
				require.Contains(t, s, key)
			}
			for _, private := range []string{"92361475", "92361476", "rollout.json", "unavailable.sock", dir} {
				require.NotContains(t, response.Body.String(), private)
			}
		})
	}
}

func TestOpsHandlerWorkerRuntimeStatusOmitsRawRuntimeErrors(t *testing.T) {
	runtime := workerruntime.NewRuntime(workerruntime.NewRegistry())
	require.NoError(t, runtime.Register(workerRuntimeSnapshotFixture{snapshot: workerruntime.Snapshot{
		Descriptor: workerruntime.Descriptor{
			Name:             "error-bearing-worker",
			Kind:             workerruntime.KindPeriodic,
			CoordinationMode: workerruntime.CoordinationPerInstance,
		},
		Lifecycle: workerruntime.LifecycleSnapshot{
			State:     workerruntime.LifecycleFailed,
			UpdatedAt: time.Date(2026, time.August, 2, 3, 4, 5, 0, time.UTC),
			LastError: "lifecycle-secret-token=do-not-serialize stack=raw-stack payload=raw-payload",
		},
		Status: workerruntime.PeriodicStatus{
			LastOutcome: workerruntime.OutcomeError,
			LastError:   "periodic-secret-token=do-not-serialize upstream-response=raw-content",
			RunCount:    7,
			ErrorCount:  1,
		},
	}}))

	h := NewOpsHandler(newMonitoringEnabledOpsService())
	h.SetWorkerRuntime(runtime)
	r := newOpsSystemLogTestRouter(h, true)

	response := httptest.NewRecorder()
	r.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/workers/status", nil))

	require.Equal(t, http.StatusOK, response.Code)
	body := response.Body.String()
	require.NotContains(t, body, "lifecycle-secret-token")
	require.NotContains(t, body, "periodic-secret-token")
	require.NotContains(t, body, "stack=raw-stack")
	require.NotContains(t, body, "payload=raw-payload")
	require.NotContains(t, body, "upstream-response")
	require.NotContains(t, body, "LastError")
}

func TestOpsHandlerWorkerRuntimeStatusReturnsProcessLocalSnapshots(t *testing.T) {
	runtime := newStartedRuntimeForHandler(t)
	h := NewOpsHandler(newMonitoringEnabledOpsService())
	h.SetWorkerRuntime(runtime)
	r := newOpsSystemLogTestRouter(h, true)

	response := httptest.NewRecorder()
	r.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/workers/status", nil))

	require.Equal(t, http.StatusOK, response.Code)

	var body struct {
		Code int `json:"code"`
		Data struct {
			OpenAIWS        map[string]uint64          `json:"openai_ws"`
			Transport       map[string]json.RawMessage `json:"openai_ws_transport"`
			GatewayRecovery map[string]uint64          `json:"gateway_recovery"`
			Scope           string                     `json:"scope"`
			Workers         []json.RawMessage          `json:"workers"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &body))
	require.Equal(t, 0, body.Code)
	require.Equal(t, "process", body.Data.Scope)
	require.ElementsMatch(t, []string{"adaptive_http_enabled", "dials", "reuse_misses", "actions", "pool"}, slices.Collect(maps.Keys(body.Data.Transport)))
	var pool map[string]map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(body.Data.Transport["pool"], &pool))
	require.ElementsMatch(t, []string{"foreground", "fill", "latency_ms"}, slices.Collect(maps.Keys(pool)))
	require.ElementsMatch(t, []string{"admitted", "used", "pending", "unused_closed"}, slices.Collect(maps.Keys(pool["fill"])))
	require.ElementsMatch(t, []string{"delivered", "reused", "failed", "canceled"}, slices.Collect(maps.Keys(pool["foreground"])))
	require.ElementsMatch(t, []string{"foreground_dial_success", "foreground_dial_failure", "background_dial_success", "background_dial_failure", "foreground_queue"}, slices.Collect(maps.Keys(pool["latency_ms"])))
	for name, raw := range pool["latency_ms"] {
		var distribution struct {
			Count   *uint64  `json:"count"`
			Bounds  []int    `json:"bounds_ms"`
			Buckets []uint64 `json:"buckets"`
		}
		require.NoError(t, json.Unmarshal(raw, &distribution), name)
		require.NotNil(t, distribution.Count, name)
		require.NotEmpty(t, distribution.Bounds, name)
		require.Zero(t, distribution.Bounds[0], name)
		require.Len(t, distribution.Buckets, len(distribution.Bounds)+1, name)
		var samples uint64
		for _, n := range distribution.Buckets {
			samples += n
		}
		require.Equal(t, *distribution.Count, samples, name)
	}
	require.ElementsMatch(t, []string{"dial", "reused", "forbidden", "backoff", "probe",
		"bridge_attempt", "bridge_success", "bridge_failure", "terminal_edge", "output_turns", "first_output_ms"}, slices.Collect(maps.Keys(body.Data.OpenAIWS)))
	require.ElementsMatch(t, []string{"openai_first_send", "openai_extra_send", "openai_recovery_send", "queue_admitted", "queue_denied", "queue_canceled", "queue_wait_us", "usage_request_timeout", "usage_request_canceled", "usage_query_timeout", "usage_query_canceled", "usage_user_unavailable", "usage_unknown"}, slices.Collect(maps.Keys(body.Data.GatewayRecovery)))
	require.Len(t, body.Data.Workers, 1)

	var worker struct {
		Descriptor struct {
			Name string `json:"Name"`
			Kind string `json:"Kind"`
		} `json:"Descriptor"`
		Lifecycle struct {
			State string `json:"State"`
		} `json:"Lifecycle"`
	}
	require.NoError(t, json.Unmarshal(body.Data.Workers[0], &worker))
	require.Equal(t, "worker-status-test", worker.Descriptor.Name)
	require.Equal(t, "periodic", worker.Descriptor.Kind)
	require.Equal(t, "running", worker.Lifecycle.State)
	require.NotContains(t, response.Body.String(), "stack")
	require.NotContains(t, response.Body.String(), "payload")
	require.NotContains(t, response.Body.String(), "pid")
}

type workerRuntimeSnapshotFixture struct {
	snapshot workerruntime.Snapshot
}

func (f workerRuntimeSnapshotFixture) Descriptor() workerruntime.Descriptor {
	return f.snapshot.Descriptor
}
func (f workerRuntimeSnapshotFixture) Start(context.Context) error      { return nil }
func (f workerRuntimeSnapshotFixture) Stop(context.Context) error       { return nil }
func (f workerRuntimeSnapshotFixture) Snapshot() workerruntime.Snapshot { return f.snapshot }

func newMonitoringEnabledOpsService() *service.OpsService {
	return service.NewOpsService(nil, nil, nil, nil, nil, nil, nil, nil, nil)
}

func newStartedRuntimeForHandler(t *testing.T) *workerruntime.Runtime {
	t.Helper()

	worker, err := workerruntime.NewPeriodicJob(workerruntime.PeriodicJobSpec{
		Descriptor: workerruntime.Descriptor{
			Name:             "worker-status-test",
			Kind:             workerruntime.KindPeriodic,
			CoordinationMode: workerruntime.CoordinationPerInstance,
		},
		Interval: time.Hour,
		Timeout:  time.Second,
		Run:      func(context.Context) error { return nil },
	})
	require.NoError(t, err)

	runtime := workerruntime.NewRuntime(workerruntime.NewRegistry())
	require.NoError(t, runtime.Register(worker))
	require.NoError(t, runtime.StartAll(context.Background()))
	t.Cleanup(func() {
		_, _ = runtime.StopAll(context.Background())
	})
	return runtime
}
