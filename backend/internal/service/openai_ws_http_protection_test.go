//go:build unit

package service

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestOpenAIWSHTTPFreshRequiresBothProofs(t *testing.T) {
	svc, account, _ := httpBridgeFixture(t, "http://fixture.invalid")
	c, _ := httpBridgeContext("test")
	body := []byte(`{"model":"gpt-5.5","input":"synthetic"}`)
	valid := func(body []byte) bool {
		return openAIWSHTTPRoot(body, AnalyzeOpenAIContinuationReplayProof(body))
	}
	require.True(t, valid(body))
	require.True(t, valid([]byte(`{"model":"gpt-5.5","stream":true,"input":[{"role":"user","content":"test"}],"tools":[{"type":"web_search"}]}`)))
	ctx := context.WithValue(t.Context(), openAIWSHTTPRootKey{}, true)
	require.True(t, openAIWSHTTPFresh(ctx, c, account, 1, body))
	require.False(t, openAIWSHTTPFresh(t.Context(), c, account, 1, body))
	require.False(t, openAIWSHTTPFresh(ctx, c, account, 2, body))
	for _, field := range []string{
		`"previous_response_id":"resp_1"`, `"previous_response_id":null`, `"conversation":"conv"`,
		`"usage":{"input_tokens":1}`, `"tool_usage":{}`, `"response":{"output":[]}`,
		`"usage":null`, `"output":[]`, `"background":true`, `"store":true`, `"generate":false`,
		`"type":"response.append"`, `"turn_state":"state"`, `"request_kind":"prewarm"`,
		`"client_metadata":{"x-codex-turn-state":"state"}`, `"stop":"end"`, `"stream":1`,
		`"input":"duplicate"`,
	} {
		raw := []byte(strings.TrimSuffix(string(body), "}") + "," + field + "}")
		require.False(t, valid(raw), field)
		require.False(t, openAIWSHTTPFresh(ctx, c, account, 1, raw), field)
	}
	for _, input := range []string{`""`, "null", "[]", "{}", "8",
		`[{"type":"function_call_output","call_id":"a","output":"ok"}]`,
		`[{"type":"function_call","call_id":"a","name":"f","arguments":"{}"},{"type":"function_call_output","call_id":"a","output":"ok"}]`,
		`[{"type":"item_reference","id":"a"}]`, `[{"type":"web_search_call","id":"ws_1"}]`,
		`[{"type":"reasoning","encrypted_content":"fixture"}]`} {
		require.False(t, valid([]byte(`{"model":"gpt-5.5","input":`+input+"}")), input)
	}
	c.Request.Header.Set(openAIWSTurnStateHeader, "non-portable")
	require.False(t, openAIWSHTTPFresh(ctx, c, account, 1, body))
	c.Request.Header.Del(openAIWSTurnStateHeader)
	budget := &OpenAIRecoveryBudget{}
	bound := budget.Bind(ctx)
	require.True(t, openAIWSHTTPFresh(bound, c, account, 1, body))
	require.NoError(t, beginOpenAIRecoverySend(bound))
	require.False(t, openAIWSHTTPFresh(bound, c, account, 1, body))
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	require.False(t, openAIWSHTTPFresh(canceled, c, account, 1, body))
	MarkResponseCommitted(c)
	require.False(t, openAIWSHTTPFresh(ctx, c, account, 1, body))
	require.False(t, (&OpsService{cfg: svc.cfg}).SnapshotOpenAIWSTransport().AdaptiveHTTPEnabled)
}

func TestOpenAIWSAdaptiveHTTPForwardRecovery(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		name := "off"
		if enabled {
			name = "on"
		}
		t.Run(name, func(t *testing.T) {
			var handshakes atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				handshakes.Add(1)
				w.Header().Set("Cf-Mitigated", "challenge")
				w.Header().Set("Content-Type", "text/html")
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte("<html>synthetic edge challenge</html>"))
			}))
			defer server.Close()
			svc, account, httpUpstream := oauthReliabilityEdgeBoundaryFixture(t, server.URL)
			svc.cfg.Gateway.OpenAIWS.AdaptiveHTTPEnabled = enabled
			ops := &OpsService{cfg: svc.cfg}
			before := ops.SnapshotOpenAIWSTransport()
			require.Equal(t, enabled, before.AdaptiveHTTPEnabled)
			call := func() string {
				c, rec := httpBridgeContext("adaptive")
				ctx := (&OpenAIRecoveryBudget{}).Bind(t.Context())
				c.Request = c.Request.WithContext(ctx)
				result, err := svc.Forward(ctx, c, account, []byte(`{"model":"gpt-5.5","stream":false,"input":[{"role":"user","content":"synthetic"}]}`))
				require.NoError(t, err)
				require.NotNil(t, result)
				require.Equal(t, http.StatusOK, rec.Code)
				return c.GetString("openai_ws_session_fallback_reason")
			}
			expireOrdinary := func() {
				registry := svc.getOpenAIWSEdgeBackoff()
				registry.mu.Lock()
				defer registry.mu.Unlock()
				require.Len(t, registry.entries, 1)
				for _, entry := range registry.entries {
					require.True(t, entry.blockedUntil.After(time.Now()))
					entry.blockedUntil = time.Now().Add(-time.Second)
				}
			}
			require.Equal(t, openAIWSUpstreamForbiddenReason, call())
			require.Equal(t, openAIWSUpstreamForbiddenReason, call())
			require.Equal(t, openAIWSEdgeBackoffReason, call())
			expireOrdinary()
			require.Equal(t, openAIWSUpstreamForbiddenReason, call())
			expireOrdinary()
			if enabled {
				require.Equal(t, openAIWSEdgeBackoffReason, call())
				require.EqualValues(t, 3, handshakes.Load())
			} else {
				require.Equal(t, openAIWSUpstreamForbiddenReason, call())
				require.EqualValues(t, 4, handshakes.Load())
			}
			require.Equal(t, 5, httpUpstream.callCount)
			after := ops.SnapshotOpenAIWSTransport()
			for _, key := range []string{"http_attempt", "http_allowed", "http_success"} {
				require.EqualValues(t, 5, after.Actions[key]-before.Actions[key], key)
			}
			for _, key := range []string{"adaptive_hit", "adaptive_extend"} {
				require.Equal(t, enabled, after.Actions[key]-before.Actions[key] == 1, key)
			}
			for _, purpose := range []string{"initial", "confirmation", "probe"} {
				row := "http_unary/" + purpose
				want := 1
				if !enabled && purpose == "probe" {
					want = 2
				}
				require.EqualValues(t, want, after.Dials[row]["edge_403"]-before.Dials[row]["edge_403"], row)
			}
		})
	}
}

func TestOpenAIWSTransportBoundedClassification(t *testing.T) {
	row := newOpenAIWSCounters("account_403", "unknown_403", "edge_403", "unauthorized", "canceled", "other_error", "success")
	for _, body := range []string{`{"error":{"type":"permission_error"}}`, "unknown", "<html>fixture</html>"} {
		row.finish(403, http.Header{"Cf-Mitigated": {"challenge"}}, &openAIWSHandshakeError{Body: []byte(body), Err: errors.New("synthetic")})
	}
	row.finish(401, nil, errors.New("unauthorized"))
	row.finish(0, nil, context.Canceled)
	row.finish(503, nil, errors.New("unavailable"))
	row.finish(101, nil, nil)
	row.add("untrusted")
	require.Len(t, row, 7)
	for key, count := range row.snapshot() {
		require.EqualValues(t, 1, count, key)
	}
	var writes atomic.Uint64
	s := &OpsService{}
	before := s.SnapshotOpenAIWSTransport()
	recordOpenAIWSBusinessWrite(&writes, "ctx_pool")
	recordOpenAIWSBusinessWrite(&writes, "ctx_pool")
	recordOpenAIWSBusinessWrite(&writes, "ctx_pool")
	recordOpenAIWSEdgeAction("unknown-untrusted")
	recordOpenAIWSReuseMiss("unknown-untrusted")
	after := s.SnapshotOpenAIWSTransport()
	require.EqualValues(t, 1, after.Actions["ctx_pool_first"]-before.Actions["ctx_pool_first"])
	require.EqualValues(t, 2, after.Actions["ctx_pool_subsequent"]-before.Actions["ctx_pool_subsequent"])
	require.NotContains(t, after.Actions, "unknown-untrusted")
	require.NotContains(t, after.ReuseMisses, "unknown-untrusted")
}

func TestOpenAIWSEdgeRedirectNeverArmsOriginalRoute(t *testing.T) {
	var initial, redirected atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/different-endpoint" {
			redirected.Add(1)
			oauthReliabilityEdgeBoundaryChallenge(w)
			return
		}
		initial.Add(1)
		http.Redirect(w, r, "/different-endpoint", http.StatusTemporaryRedirect)
	}))
	defer server.Close()
	s, account, upstream := oauthReliabilityEdgeBoundaryFixture(t, server.URL)
	s.cfg.Gateway.OpenAIWS.AdaptiveHTTPEnabled = true
	for range 3 {
		out := oauthReliabilityEdgeBoundaryForward(t.Context(), s, account, "redirect", []byte(oauthReliabilityEdgeBoundaryBody))
		require.NoError(t, out.err)
		require.NotNil(t, out.result)
		require.Equal(t, openAIWSUpstreamForbiddenReason, out.fallback)
	}
	require.EqualValues(t, 3, initial.Load())
	require.EqualValues(t, 3, redirected.Load())
	require.Equal(t, 3, upstream.callCount)
	registry := s.getOpenAIWSEdgeBackoff()
	registry.mu.Lock()
	defer registry.mu.Unlock()
	require.Empty(t, registry.entries)
}

func TestOpenAIWSHTTPFreshDialRefreshRevokesEarlySelection(t *testing.T) {
	pool, req, _, _ := newOpenAIWSFillFixture(t, 2, 0)
	req.httpOrigin, req.safeHTTPConfirmation, req.adaptiveEligible = true, true, true
	req.HeadersFactory = func(_ context.Context, h http.Header) (http.Header, *Account, error) {
		h.Set("Authorization", "Bearer synthetic-renewed")
		return h, req.Account, nil
	}
	rejected := errors.New("stop before network")
	req.BeforeFreshDial = func(_ context.Context, info openAIWSFreshDialInfo) (*openAIWSEdgeDialLease, error) {
		require.False(t, info.Request.safeHTTPConfirmation)
		require.False(t, info.Request.adaptiveEligible)
		return nil, rejected
	}
	_, err := pool.Acquire(t.Context(), req)
	require.ErrorIs(t, err, rejected)
	assertOpenAIWSFillReleased(t, pool, req.Account.ID, 0)
}
