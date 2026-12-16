//go:build unit

package service

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	coderws "github.com/coder/websocket"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

const nativeEdgeRequest = `{"type":"response.create","model":"gpt-5.5","store":false,"input":[` + autoContinuationUser + `],"tools":[{"name":"lookup","type":"function","parameters":{"type":"object"}}]}`

func nativeEdgeHeaders(h http.Header) {
	h.Set("Server", "cloudflare")
	h.Set("Cf-Ray", "9abbccddeeff0011-SEA")
	h.Set("Content-Type", "text/plain")
}

func TestOpenAIWSEdgeNativeEvidence(t *testing.T) {
	for _, tt := range []struct{ name, header, value, body, want string }{
		{"known", "", "", "", "edge_forbidden"},
		{"no-server", "Server", "", "", "unknown_forbidden"},
		{"invalid-ray", "Cf-Ray", "not-a-ray", "", "unknown_forbidden"},
		{"no-text", "Content-Type", "application/json", "", "unknown_forbidden"},
		{"ordinary", "", "", "Forbidden", "unknown_forbidden"},
		{"truncated", "Cf-Mitigated", "challenge", `{"error":{`, "unknown_forbidden"},
		{"structured", "Cf-Mitigated", "challenge", `{"error":{"type":"permission_error","message":"denied"}}`, "account_forbidden"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h := make(http.Header)
			nativeEdgeHeaders(h)
			if tt.header != "" {
				h.Set(tt.header, tt.value)
			}
			err := &openAIWSDialError{StatusCode: 403, ResponseHeaders: h, ResponseBody: []byte(tt.body), Err: errors.New("handshake denied")}
			require.Equal(t, tt.want == "edge_forbidden", openAIWSEdgeBackoffEligibleFailure(err))
			require.Equal(t, tt.want, openAIWSDialRejectClass(err))
		})
	}
}

// Keep the original logical URL for the auth-attempt check as a real
// non-redirecting transport would. Only the synthetic TCP destination changes.
type nativeEdgeLoopback struct{ http.RoundTripper }

func (l nativeEdgeLoopback) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := l.RoundTripper.RoundTrip(r)
	if resp != nil {
		resp.Request = r
	}
	return resp, err
}

func nativeEdgeFixture(t *testing.T, mode string) (*OpenAIGatewayService, *Account, *httpUpstreamSequenceRecorder, *atomic.Int32) {
	t.Helper()
	var handshakes atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handshakes.Add(1)
		nativeEdgeHeaders(w.Header())
		w.WriteHeader(http.StatusForbidden)
	}))
	t.Cleanup(server.Close)
	svc, account, u := oauthReliabilityEdgeBoundaryFixture(t, server.URL)
	svc.openaiWSPassthroughDialer = svc.openaiWSPool.clientDialer
	client := svc.openaiWSPool.clientDialer.(*coderOpenAIWSClientDialer).directClient
	client.Transport = nativeEdgeLoopback{client.Transport}
	svc.cfg.Gateway.OpenAIWS.ModeRouterV2Enabled = true
	svc.cfg.Gateway.OpenAIWS.HTTPBridgeEnabled = true
	svc.cfg.Gateway.OpenAIWS.HTTPBridgeThresholdBytes = 1 << 20
	account.Extra["openai_oauth_responses_websockets_v2_mode"] = mode
	u.responses = nil
	for _, event := range [][]byte{autoContinuationEvent("resp_edge", autoContinuationCall), autoContinuationEvent("resp_next", autoContinuationAnswer), autoContinuationEvent("resp_other", autoContinuationAnswer)} {
		u.responses = append(u.responses, &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader("data: " + strings.ReplaceAll(string(event), "gpt-6.3-astra", "gpt-5.5") + "\n\n"))})
	}
	return svc, account, u, &handshakes
}

func nativeEdgeAttempt(t *testing.T, svc *OpenAIGatewayService, account *Account, keyID int64, first string, ids ...string) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var admitted, observed, settled atomic.Int32
	var relay *gin.Context
	server, done := startPassthroughLifecycleServerWithHooks(t, ctx, svc, account, func(c *gin.Context) *OpenAIWSIngressHooks {
		relay = c
		c.Set("api_key", &APIKey{ID: keyID, UserID: 902})
		SetOpenAIClientTransport(c, OpenAIClientTransportWS)
		return &OpenAIWSIngressHooks{
			BeforeTurn:        func(int) error { admitted.Add(1); return nil },
			ObserveClientTurn: func(int, []byte, string) { observed.Add(1) },
			AfterTurn: func(_ int, result *OpenAIForwardResult, err error) {
				if err == nil && result != nil {
					settled.Add(1)
				}
			},
		}
	})
	defer server.Close()
	conn, _, err := coderws.Dial(ctx, "ws"+strings.TrimPrefix(server.URL, "http"), nil)
	require.NoError(t, err)
	defer conn.CloseNow()
	require.NoError(t, conn.Write(ctx, coderws.MessageText, []byte(first)))
	for i, id := range ids {
		if i > 0 {
			require.NoError(t, conn.Write(ctx, coderws.MessageText, []byte(`{"type":"response.create","model":"gpt-5.5","store":false,"previous_response_id":"resp_edge","input":[`+autoContinuationTool+`]}`)))
		}
		_, frame, err := conn.Read(ctx)
		if err != nil {
			select {
			case failed := <-done:
				t.Fatalf("turn %d: %v: %v", i, err, failed)
			case <-ctx.Done():
				t.Fatal(err)
			}
		}
		require.Equal(t, "response.completed", gjson.GetBytes(frame, "type").String(), string(frame))
		require.Equal(t, id, gjson.GetBytes(frame, "response.id").String())
	}
	if len(ids) > 0 {
		_ = conn.Close(coderws.StatusNormalClosure, "done")
	}
	select {
	case err := <-done:
		var failure *UpstreamFailoverError
		if errors.As(err, &failure) && failure.WSRecovery != nil {
			events := relay.MustGet(OpsUpstreamErrorsKey).([]*OpsUpstreamErrorEvent)
			require.Len(t, events, 1)
			ev := events[0]
			require.Equal(t, failure.WSRecovery, ev.WSRecovery)
			require.NotEmpty(t, ev.WSRecovery.BridgeDenied)
			if failure.StatusCode == http.StatusForbidden {
				require.Equal(t, "ws_dial_rejected", ev.Kind)
				require.Equal(t, 403, ev.UpstreamStatusCode)
				require.Equal(t, "ws_edge_handshake", ev.WSRecovery.Cause)
			} else {
				require.Equal(t, "ws_edge_backoff", ev.Kind)
				require.Equal(t, "ws_recovery", ev.Stage)
				require.Zero(t, ev.UpstreamStatusCode)
				require.Equal(t, failure.WSRecovery.Cause, ev.Reason)
			}
		}
		if len(ids) > 0 {
			require.Equal(t, int32(len(ids)), settled.Load())
			require.Equal(t, int32(len(ids)), observed.Load())
			require.Equal(t, int32(len(ids)), admitted.Load())
		}
		return err
	case <-ctx.Done():
		t.Fatalf("native relay did not exit")
		return ctx.Err()
	}
}

func TestOpenAIWSEdgeNativeSameAccountRecovery(t *testing.T) {
	for _, mode := range []string{OpenAIWSIngressModeCtxPool, OpenAIWSIngressModePassthrough} {
		t.Run(mode, func(t *testing.T) {
			svc, account, u, dials := nativeEdgeFixture(t, mode)
			baseline := SnapshotOpenAIWSRecovery()
			var fail *UpstreamFailoverError
			require.ErrorAs(t, nativeEdgeAttempt(t, svc, account, 901, nativeEdgeRequest), &fail)
			require.Equal(t, 403, fail.StatusCode)
			require.Equal(t, OpenAIWSEdgeForbiddenReason, fail.Reason)
			require.Equal(t, GatewayFailureScopeRequest, fail.Scope)
			require.Zero(t, u.callCount)
			require.NoError(t, nativeEdgeAttempt(t, svc, account, 901, nativeEdgeRequest, "resp_edge", "resp_next"))
			require.Equal(t, int32(2), dials.Load())
			require.NoError(t, nativeEdgeAttempt(t, svc, account, 901, nativeEdgeRequest, "resp_other"))
			require.Equal(t, int32(2), dials.Load(), "active backoff skips new dials")
			require.ErrorAs(t, nativeEdgeAttempt(t, svc, account, 903, nativeEdgeRequest), &fail)
			require.Equal(t, int32(3), dials.Load(), "different key retains its own route")
			require.Equal(t, 3, u.callCount)
			requireNativeEdgeCounters(t, baseline, map[string]uint64{"dial": 3, "forbidden": 3, "backoff": 1, "bridge_attempt": 2, "bridge_success": 2, "output_turns": 3})
			for _, r := range u.reqs {
				require.Equal(t, "Bearer sk-test", r.Header.Get("Authorization"))
				require.Equal(t, http.MethodPost, r.Method)
			}
			require.JSONEq(t, autoContinuationUser, gjson.GetBytes(u.bodies[0], "input.0").Raw)
			require.Equal(t, "lookup", gjson.GetBytes(u.bodies[0], "tools.0.name").String())
			require.False(t, gjson.GetBytes(u.bodies[1], "previous_response_id").Exists())
			require.Equal(t, "lookup result", gjson.GetBytes(u.bodies[1], "input.#(type==\"function_call_output\").output").String())
			require.Equal(t, "lookup", gjson.GetBytes(u.bodies[1], "input.#(type==\"function_call\").name").String())
		})
	}
}

func TestOpenAIWSEdgeNativeDoesNotConvertPrewarmOrContinuation(t *testing.T) {
	for _, mode := range []string{OpenAIWSIngressModeCtxPool, OpenAIWSIngressModePassthrough} {
		t.Run(mode, func(t *testing.T) {
			svc, account, u, dials := nativeEdgeFixture(t, mode)
			svc.cfg.Gateway.OpenAIWS.HTTPBridgeEnabled = false
			for i := 0; i < 3; i++ {
				var failure *UpstreamFailoverError
				require.ErrorAs(t, nativeEdgeAttempt(t, svc, account, 901, nativeEdgeRequest), &failure)
				require.Equal(t, OpenAIWSEdgeForbiddenReason, failure.Reason)
				require.Equal(t, GatewayFailureScopeRequest, failure.Scope)
				require.NotNil(t, failure.WSRecovery)
				if i == 0 {
					require.Equal(t, "confirmation_required", failure.WSRecovery.BridgeDenied)
					require.Zero(t, failure.WSRecovery.RetryAfterMS)
				} else {
					require.Equal(t, "bridge_disabled", failure.WSRecovery.BridgeDenied)
					require.Positive(t, failure.WSRecovery.RetryAfterMS)
					require.Positive(t, failure.WSRecovery.RetryAfterSeconds(time.Now()))
					if i == 2 {
						require.Equal(t, OpenAIWSEdgeCooldown, failure.WSRecovery.Cause)
					}
				}
			}
			require.Equal(t, int32(2), dials.Load())
			svc.cfg.Gateway.OpenAIWS.HTTPBridgeEnabled = true
			for _, body := range []string{
				`{"type":"response.create","model":"gpt-5.5","generate":false,"input":[]}`,
				`{"type":"response.create","model":"gpt-5.5","input":[]}`,
				`{"type":"response.create","model":"gpt-5.5","input":[{"role":"user","content":"hello"}],"generate":false}`,
				`{"type":"response.create","model":"gpt-5.5","previous_response_id":"resp_other","input":[{"role":"user","content":"next"}]}`,
			} {
				require.Error(t, nativeEdgeAttempt(t, svc, account, 901, body))
				require.Zero(t, u.callCount)
			}
			require.Equal(t, int32(2), dials.Load())
			svc.cfg.Gateway.OpenAIWS.HTTPBridgeThresholdBytes = 1
			require.Error(t, nativeEdgeAttempt(t, svc, account, 901, `{"type":"response.create","model":"gpt-5.5","input":[],"generate":false}`))
			require.Zero(t, u.callCount)
		})
	}
}

func TestOpenAIWSEdgeNativeRootAndBudget(t *testing.T) {
	svc, account, _, _ := nativeEdgeFixture(t, OpenAIWSIngressModeCtxPool)
	c, _ := httpBridgeContext("synthetic")
	c.Set("api_key", &APIKey{ID: 901, UserID: 902})
	raw := []byte(nativeEdgeRequest)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	hooks := &OpenAIWSIngressHooks{}
	eligible := func(original, final []byte) bool {
		return svc.canBridgeNativeOpenAIWSEdge(ctx, c, account, hooks, original, final)
	}
	require.True(t, eligible(raw, raw))
	for _, item := range []string{
		`"generate":false`, `"generate":0`, `"generate":false,"generate":true`, `"stream":false`, `"background":true`,
		`"stop":"!"`, `"client_metadata":{"x-codex-turn-state":"state"}`,
		`"client_metadata":{"x-codex-turn-metadata":"{\"request_kind\":\"prewarm\"}"}`,
		`"conversation":"conv_other"`, `"previous_response_id":"resp_old"`,
	} {
		unsafe := []byte(strings.TrimSuffix(nativeEdgeRequest, "}") + "," + item + "}")
		require.False(t, eligible(unsafe, raw), item)
		require.False(t, eligible(raw, unsafe), item)
	}
	for _, item := range []string{autoContinuationCall + "," + autoContinuationTool, `{"type":"item_reference","id":"x"}`, `{"type":"reasoning","encrypted_content":"opaque"}`, `{"type":"web_search_call","id":"w","status":"completed"}`} {
		unsafe := []byte(strings.Replace(nativeEdgeRequest, autoContinuationUser, item, 1))
		require.False(t, eligible(unsafe, unsafe))
	}
	hooks.SkipInitialEdgeBridge = true
	require.False(t, eligible(raw, raw))
	hooks.SkipInitialEdgeBridge = false
	svc.cfg.Gateway.OpenAIFirstOutputTimeoutSeconds = 1
	hooks.InitialTurnStartedAt = time.Now().Add(-2 * time.Second)
	require.False(t, eligible(raw, raw))
	hooks.InitialTurnStartedAt = time.Now()
	c.Request.Header.Set(openAIWSTurnStateHeader, "previous-state")
	require.False(t, eligible(raw, raw))
	c.Request.Header.Del(openAIWSTurnStateHeader)
	cancel()
	require.False(t, eligible(raw, raw))
}

func TestOpenAIWSEdgeNativeReusesCompatibleSocketsBeforeBackoff(t *testing.T) {
	baseline := SnapshotOpenAIWSRecovery()
	pool := oauthReliabilityEdgePool(t)
	account := &Account{ID: 9203, Platform: PlatformOpenAI, Type: AccountTypeOAuth}
	c, _ := httpBridgeContext("synthetic")
	scope := func(user, key, group int64, proxy string) string {
		c.Set("api_key", &APIKey{ID: key, UserID: user, GroupID: &group})
		return openAIWSOAuthReuseScope(c, account, "wss://fixture.invalid/responses", proxy, "gpt-5.5", OpenAIWSIngressModeCtxPool)
	}
	var called atomic.Int32
	req := openAIWSAcquireRequest{
		Account: account, WSURL: "wss://fixture.invalid/responses", oauthReuseScope: scope(7, 8, 9, ""),
		BeforeFreshDial: func(context.Context, openAIWSFreshDialInfo) (*openAIWSEdgeDialLease, error) {
			called.Add(1)
			return nil, errOpenAIWSEdgeBackoff
		},
	}
	conn := newOpenAIWSConn("healthy", account.ID, &openAIWSFakeConn{}, nil)
	conn.handshakeCompatibility = req.handshakeCompatibility()
	ap := pool.getOrCreateAccountPool(account.ID)
	ap.mu.Lock()
	ap.conns[conn.id] = conn
	ap.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	for _, other := range []string{scope(70, 8, 9, ""), scope(7, 80, 9, ""), scope(7, 8, 90, ""), scope(7, 8, 9, "http://other.invalid:80")} {
		req.oauthReuseScope = other
		lease, err := pool.Acquire(ctx, req)
		require.ErrorIs(t, err, errOpenAIWSEdgeBackoff)
		require.Nil(t, lease)
		require.False(t, conn.isClosed())
	}
	req.oauthReuseScope = scope(7, 8, 9, "")
	lease, err := pool.Acquire(ctx, req)
	require.NoError(t, err)
	require.True(t, lease.Reused())
	require.Equal(t, int32(4), called.Load())
	requireNativeEdgeCounters(t, baseline, map[string]uint64{"reused": 1})
	lease.Release()
}

func TestOpenAIWSEdgeNativeConsecutiveOnly(t *testing.T) {
	registry := newOpenAIWSEdgeBackoff(openAIWSEdgeBackoffSettings{})
	var key openAIWSEdgeBackoffKey
	key[0] = 1
	h := make(http.Header)
	nativeEdgeHeaders(h)
	edge := &openAIWSDialError{StatusCode: http.StatusForbidden, ResponseHeaders: h}
	unknown := &openAIWSDialError{StatusCode: http.StatusForbidden}
	for i, err := range []error{edge, unknown, edge, edge} {
		lease, bypass := registry.Acquire(context.Background(), key, time.Now())
		require.False(t, bypass)
		lease.Finish(err, time.Now())
		require.Equal(t, i == 3, lease.tripped)
	}
	_, bypass := registry.Acquire(context.Background(), key, time.Now())
	require.True(t, bypass)
}

func requireNativeEdgeCounters(t *testing.T, before, want map[string]uint64) {
	t.Helper()
	after := SnapshotOpenAIWSRecovery()
	for event, value := range before {
		if event == "first_output_ms" {
			continue
		}
		require.Equal(t, want[event], after[event]-value, event)
	}
}

func TestOpenAIWSEdgeNativeProbeAdmission(t *testing.T) {
	svc, account, _, _ := nativeEdgeFixture(t, OpenAIWSIngressModeCtxPool)
	c, _ := httpBridgeContext("synthetic")
	c.Set("api_key", &APIKey{ID: 901, UserID: 902})
	headers := make(http.Header)
	headers.Set("Authorization", "Bearer fixture")
	hook := svc.nativeOpenAIWSEdgeDialHook(c, "gpt-5.5", OpenAIWSIngressModeCtxPool, headers)
	info := openAIWSFreshDialInfo{
		Request: openAIWSAcquireRequest{Account: account, WSURL: "wss://fixture.invalid/responses", Headers: headers},
		Headers: headers, Config: svc.cfg, Dialer: svc.openaiWSPool.clientDialer,
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	h := make(http.Header)
	nativeEdgeHeaders(h)
	var key openAIWSEdgeBackoffKey
	for i := 0; i < 2; i++ {
		lease, err := hook(ctx, info)
		require.NoError(t, err)
		require.NotNil(t, lease)
		key = lease.key
		lease.Finish(&openAIWSDialError{StatusCode: http.StatusForbidden, ResponseHeaders: h}, time.Now())
	}
	require.NotEqual(t, openAIWSEdgeBackoffKey{}, key)
	oauthReliabilityEdgeBoundaryExpire(t, svc.getOpenAIWSEdgeBackoff(), key)
	before := SnapshotOpenAIWSRecovery()
	type outcome struct {
		lease *openAIWSEdgeDialLease
		err   error
	}
	const n = 24
	results := make(chan outcome, n)
	for i := 0; i < n; i++ {
		go func() { lease, err := hook(ctx, info); results <- outcome{lease, err} }()
	}
	var probe *openAIWSEdgeDialLease
	for i := 0; i < n; i++ {
		result := <-results
		if result.lease == nil {
			require.ErrorIs(t, result.err, errOpenAIWSEdgeBackoff)
			var blocked *openAIWSEdgeBlocked
			require.ErrorAs(t, result.err, &blocked)
			require.Equal(t, OpenAIWSEdgeProbePending, blocked.detail.Cause)
			require.Zero(t, blocked.detail.RetryAfterMS)
			continue
		}
		require.NoError(t, result.err)
		require.Nil(t, probe)
		probe = result.lease
		require.True(t, probe.probe)
	}
	require.NotNil(t, probe)
	probe.Finish(nil, time.Now())
	next, err := hook(ctx, info)
	require.NoError(t, err)
	require.NotNil(t, next)
	require.False(t, next.probe)
	next.Finish(nil, time.Now())
	requireNativeEdgeCounters(t, before, map[string]uint64{"probe": 1, "backoff": n - 1})
	rotated := info
	rotated.Headers = headers.Clone()
	rotated.Headers.Set("Authorization", "Bearer refreshed")
	lease, err := hook(ctx, rotated)
	require.NoError(t, err)
	require.Nil(t, lease, "a refreshed token is ineligible for fallback with the original entry credential")
}

func TestOpenAIWSEdgeNativeBridgeFailureDoesNotRedial(t *testing.T) {
	for _, mode := range []string{OpenAIWSIngressModeCtxPool, OpenAIWSIngressModePassthrough} {
		t.Run(mode, func(t *testing.T) {
			svc, account, u, dials := nativeEdgeFixture(t, mode)
			u.errs = []error{errors.New("synthetic HTTP failure")}
			before := SnapshotOpenAIWSRecovery()
			require.Error(t, nativeEdgeAttempt(t, svc, account, 901, nativeEdgeRequest))
			require.Error(t, nativeEdgeAttempt(t, svc, account, 901, nativeEdgeRequest))
			require.Equal(t, int32(2), dials.Load())
			require.Equal(t, 1, u.callCount)
			requireNativeEdgeCounters(t, before, map[string]uint64{"dial": 2, "forbidden": 2, "bridge_attempt": 1, "bridge_failure": 1})
		})
	}
}

func TestOpenAIWSEdgeNativeConfirmation(t *testing.T) {
	svc, account, _, _ := nativeEdgeFixture(t, OpenAIWSIngressModeCtxPool)
	c, _ := httpBridgeContext("synthetic")
	c.Set("api_key", &APIKey{ID: 901, UserID: 902})
	h := http.Header{"Authorization": {"Bearer fixture"}}
	info := openAIWSFreshDialInfo{
		Request: openAIWSAcquireRequest{Account: account, WSURL: "wss://fixture.invalid/responses", Headers: h},
		Headers: h, Config: svc.cfg, Dialer: svc.openaiWSPool.clientDialer,
	}
	hook := svc.nativeOpenAIWSEdgeDialHook(c, "gpt-5.5", OpenAIWSIngressModeCtxPool, h)
	rejection := &openAIWSDialError{StatusCode: http.StatusForbidden, ResponseHeaders: make(http.Header)}
	nativeEdgeHeaders(rejection.ResponseHeaders)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	one, err := hook(ctx, info)
	require.NoError(t, err)
	one.Finish(rejection, time.Now())
	two, err := hook(ctx, info)
	require.NoError(t, err)
	require.NotNil(t, two)
	// A parallel request cannot be sent to HTTP before a second rejection.
	blocked, err := hook(ctx, info)
	require.Nil(t, blocked)
	var hint *UpstreamFailoverError
	require.ErrorAs(t, err, &hint)
	require.Equal(t, http.StatusServiceUnavailable, hint.StatusCode)
	require.NotErrorIs(t, err, errOpenAIWSEdgeBackoff)
	require.NotNil(t, hint.WSRecovery)
	require.Equal(t, OpenAIWSEdgeConfirmationTimeout, hint.WSRecovery.Cause)
	require.Equal(t, "confirmation_required", hint.WSRecovery.BridgeDenied)
	require.Zero(t, hint.WSRecovery.RetryAfterMS)
	lease, bypass, notification := svc.getOpenAIWSEdgeBackoff().acquire(ctx, two.key, time.Now(), true)
	require.Nil(t, lease)
	require.False(t, bypass)
	require.NotNil(t, notification)
	two.Finish(rejection, time.Now())
	select {
	case <-notification:
	case <-ctx.Done():
		t.Fatal("a waiting caller was not notified")
	}
	blocked, err = hook(ctx, info)
	require.Nil(t, blocked)
	require.ErrorIs(t, err, errOpenAIWSEdgeBackoff)
}

func TestOpenAIWSEdgeRecoveryClockAndProbe(t *testing.T) {
	now := time.Unix(1000, 0)
	deadline := now.Add(2*time.Second + time.Microsecond)
	registry := newOpenAIWSEdgeBackoff(openAIWSEdgeBackoffSettings{})
	key := openAIWSEdgeBackoffKey{7}
	registry.entries[key] = &openAIWSEdgeBackoffEntry{blockedUntil: deadline}
	var d OpenAIWSRecoveryDetail
	lease, bypass, wait := registry.acquireForDial(t.Context(), key, now, true, &d)
	require.Nil(t, lease)
	require.True(t, bypass)
	require.Nil(t, wait)
	require.Equal(t, OpenAIWSEdgeCooldown, d.Cause)
	require.Equal(t, int64(2001), d.RetryAfterMS)
	require.Equal(t, int64(3), d.RetryAfterSeconds(now))
	require.Equal(t, int64(1), d.RetryAfterSeconds(deadline.Add(-time.Second)))
	require.Zero(t, d.RetryAfterSeconds(deadline))
	require.Zero(t, d.RetryAfterSeconds(deadline.Add(time.Second)))
	probe, bypass, _ := registry.acquireForDial(t.Context(), key, deadline, true, nil)
	require.False(t, bypass)
	require.True(t, probe.probe)
	h := make(http.Header)
	nativeEdgeHeaders(h)
	err := &openAIWSDialError{StatusCode: 403, ResponseHeaders: h}
	probe.Finish(err, deadline)
	err.setEdgeRecovery(probe)
	require.True(t, err.edgeRecovery.Probe)
	require.True(t, err.edgeBackoffActivated)
	require.Positive(t, err.edgeRecovery.RetryAfterSeconds(deadline))
}

func TestOpenAIWSEdgeBridgeDeniedReason(t *testing.T) {
	svc, account, _, _ := nativeEdgeFixture(t, OpenAIWSIngressModeCtxPool)
	c, _ := httpBridgeContext("synthetic")
	c.Set("api_key", &APIKey{ID: 901, UserID: 902})
	root := []byte(nativeEdgeRequest)
	for _, tc := range []struct{ field, reason string }{
		{`"generate":false`, "prewarm"},
		{`"previous_response_id":"resp_previous"`, "continuation"},
		{`"stream":false`, "protocol_mismatch"},
		{`"usage":{"input_tokens":0}`, "execution_evidence"},
		{`"output":[{"type":"message","content":[]}]`, "execution_evidence"},
		{`"response":{"tool_usage":{}}`, "execution_evidence"},
	} {
		payload := []byte(strings.TrimSuffix(nativeEdgeRequest, "}") + "," + tc.field + "}")
		require.Equal(t, tc.reason, svc.nativeOpenAIWSBridgeDenied(t.Context(), c, account, nil, payload, root), tc.field)
		require.Equal(t, tc.reason, svc.nativeOpenAIWSBridgeDenied(t.Context(), c, account, nil, root, payload), tc.field)
	}
	tool := []byte(strings.Replace(nativeEdgeRequest, autoContinuationUser, autoContinuationCall+","+autoContinuationTool, 1))
	require.Equal(t, "tool_history", svc.nativeOpenAIWSBridgeDenied(t.Context(), c, account, nil, tool, root))
	require.Equal(t, "retry_or_preconnect", svc.nativeOpenAIWSBridgeDenied(t.Context(), c, account, &OpenAIWSIngressHooks{SkipInitialEdgeBridge: true}, root, root))
	MarkResponseCommitted(c)
	require.Equal(t, "replay_unsafe", svc.nativeOpenAIWSBridgeDenied(t.Context(), c, account, nil, root, root))
}

func TestOpenAIWSEdgePoolUsesActualCredentialModelAndProtocol(t *testing.T) {
	pool := oauthReliabilityEdgePool(t)
	account := &Account{ID: 9343, Platform: PlatformOpenAI, Type: AccountTypeOAuth}
	c, _ := httpBridgeContext("synthetic")
	c.Set("api_key", &APIKey{ID: 901, UserID: 902})
	const url = "wss://fixture.invalid/responses"
	scope := func(model, mode string) string { return openAIWSOAuthReuseScope(c, account, url, "", model, mode) }
	pool.clientDialer = &oauthReliabilityEdgePoolDialer{dial: func(_ context.Context, h http.Header) (openAIWSClientConn, int, http.Header, error) {
		require.Equal(t, "Bearer current", h.Get("Authorization"))
		return &openAIWSFakeConn{}, 101, nil, nil
	}}
	req := openAIWSAcquireRequest{Account: account, WSURL: url, oauthReuseScope: scope("gpt-5.5", OpenAIWSIngressModeCtxPool),
		Headers: http.Header{"Authorization": {"Bearer stale"}},
		HeadersFactory: func(_ context.Context, h http.Header) (http.Header, *Account, error) {
			h.Set("Authorization", "Bearer current")
			return h, account, nil
		}}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	fresh, err := pool.Acquire(ctx, req)
	require.NoError(t, err)
	id := fresh.ConnID()
	fresh.Release()
	req.HeadersFactory = nil
	req.BeforeFreshDial = func(context.Context, openAIWSFreshDialInfo) (*openAIWSEdgeDialLease, error) {
		return nil, errOpenAIWSEdgeBackoff
	}
	denied := func(r openAIWSAcquireRequest) {
		t.Helper()
		lease, err := pool.Acquire(ctx, r)
		require.ErrorIs(t, err, errOpenAIWSEdgeBackoff)
		require.Nil(t, lease)
	}
	denied(req)
	req.Headers.Set("Authorization", "Bearer current")
	for _, other := range []string{scope("gpt-5.6", OpenAIWSIngressModeCtxPool), scope("gpt-5.5", "http_responses")} {
		r := cloneOpenAIWSAcquireRequest(req)
		r.oauthReuseScope = other
		denied(r)
	}
	for _, name := range []string{"Cookie", "Chatgpt-Account-Id", "OpenAI-Beta"} {
		r := cloneOpenAIWSAcquireRequest(req)
		r.Headers.Set(name, "changed")
		denied(r)
	}
	lease, err := pool.Acquire(ctx, req)
	require.NoError(t, err)
	require.True(t, lease.Reused())
	require.Equal(t, id, lease.ConnID())
	lease.Release()
}
