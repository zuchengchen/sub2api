//go:build unit

package service

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestOpenAIWSReserveAccountDefaults(t *testing.T) {
	for _, plan := range []string{"team", "business", "self_serve_business_prolite", "plus", "free", "pro", "enterprise", "unknown", ""} {
		t.Run("plan="+plan, func(t *testing.T) {
			a := newOpenAIWSHTTPUpstreamOAuthAccount(map[string]any{})
			if plan != "" {
				a.Credentials["plan_type"] = plan
			}
			require.True(t, a.useOpenAIWSNewPool())
			for _, mode := range []bool{true, false} {
				a.Extra[OpenAIWSNewPoolExtraKey] = mode
				require.Equal(t, mode, a.useOpenAIWSNewPool())
			}
			delete(a.Extra, OpenAIWSNewPoolExtraKey)
			require.True(t, a.useOpenAIWSNewPool())
		})
	}
	for _, typ := range []string{AccountTypeAPIKey, AccountTypeSetupToken} {
		a := newOpenAIWSHTTPUpstreamOAuthAccount(map[string]any{})
		a.Type = typ
		require.False(t, a.useOpenAIWSNewPool())
		a.Extra[OpenAIWSNewPoolExtraKey] = true
		require.True(t, a.useOpenAIWSNewPool())
		a.Platform = PlatformAnthropic
		require.False(t, a.useOpenAIWSNewPool())
	}
}

func reserveRequest(a *Account, session string) openAIWSAcquireRequest {
	c, _ := httpBridgeContext(session)
	c.Set("api_key", &APIKey{UserID: 11, ID: 12})
	r := openAIWSAcquireRequest{Account: a, WSURL: "wss://fixture.invalid/responses", Headers: stableOpenAIWSIdentityHeadersForTest()}
	r.Headers.Set("Authorization", "Bearer "+a.GetOpenAIAccessToken())
	r.Headers.Set("OpenAI-Beta", openAIWSBetaV2Value)
	r.Headers.Set("Session-Id", session)
	r.Headers.Set("X-Codex-Turn-Metadata", "private turn")
	setOpenAIChatGPTAccountHeaders(r.Headers, a)
	r.enableReserve(c, session)
	return r
}

func reserveFixture(t *testing.T, capacity int) (*openAIWSConnPool, *Account) {
	cfg := &config.Config{}
	cfg.Gateway.OpenAIWS.MaxConnsPerAccount = capacity
	cfg.Gateway.OpenAIWS.ReserveMinIdle = 3
	cfg.Gateway.OpenAIWS.ReserveMaxIdle = 10
	cfg.Gateway.OpenAIWS.MaxIdlePerAccount = 1
	cfg.Gateway.OpenAIWS.PoolTargetUtilization = 0.1
	p := newOpenAIWSConnPool(cfg)
	t.Cleanup(p.Close)
	p.setClientDialerForTest(&openAIWSCountingDialer{})
	a := newOpenAIWSHTTPUpstreamOAuthAccount(map[string]any{"codex_fingerprint_mode": "full", "codex_fingerprint_seed": newCodexFingerprintSeed()})
	return p, a
}

func waitReserve(t *testing.T, p *openAIWSConnPool, r openAIWSAcquireRequest, n int) {
	t.Helper()
	ap := p.getOrCreateAccountPool(r.Account.ID)
	require.Eventually(t, func() bool {
		ap.mu.Lock()
		defer ap.mu.Unlock()
		return !ap.prewarmActive && ap.creating == 0 && ap.spareCountLocked(r.reserveRoute) == n
	}, 3*time.Second, 5*time.Millisecond)
}

func TestOpenAIWSReserveLeaseAndExpiry(t *testing.T) {
	pool, a := reserveFixture(t, 12)
	x := reserveRequest(a, "session-x")
	require.NotEmpty(t, x.reserveRoute)
	first, err := pool.Acquire(t.Context(), x)
	require.NoError(t, err)
	first.Release()
	waitReserve(t, pool, x, 3)
	y := reserveRequest(a, "session-y")
	y.ForceNewConn = true
	second, err := pool.Acquire(t.Context(), y)
	require.NoError(t, err)
	require.NotNil(t, second.conn.reserveBinding)
	require.NotEqual(t, first.ConnID(), second.ConnID())
	require.Equal(t, y.handshakeCompatibility(), second.conn.effectiveHandshakeCompatibility())
	second.Release()
	waitReserve(t, pool, y, 3)
	second.conn.lastUsedNano.Store(time.Now().Add(-4 * time.Minute).UnixNano())
	y.ForceNewConn = false
	third, err := pool.Acquire(t.Context(), y)
	require.NoError(t, err)
	require.True(t, third.Reused())
	require.Equal(t, second.ConnID(), third.ConnID())
	pool.runBackgroundCleanupSweep(time.Now().Add(2 * time.Minute))
	require.False(t, third.conn.isClosed(), "a live lease must not expire")
	third.Release()
	pool.runBackgroundCleanupSweep(time.Now().Add(4 * time.Minute))
	require.False(t, third.conn.isClosed(), "return resets the 5-minute idle clock")
	other := y
	other.Headers = y.Headers.Clone()
	other.Headers.Set("Thread-Id", "other thread")
	fourth, err := pool.Acquire(t.Context(), other)
	require.NoError(t, err)
	require.NotEqual(t, third.ConnID(), fourth.ConnID())
	fourth.Release()
	waitReserve(t, pool, other, 3)
	pool.runBackgroundCleanupSweep(time.Now().Add(5 * time.Minute))
	require.True(t, third.conn.isClosed())
	require.True(t, fourth.conn.isClosed())
	waitReserve(t, pool, y, 3)
	_, _, total := pool.AccountPoolLoad(a.ID)
	require.Equal(t, 3, total)
}

func TestOpenAIWSReserveRotationAndIsolation(t *testing.T) {
	pool, a := reserveFixture(t, 5)
	req := reserveRequest(a, "one")
	lease, err := pool.Acquire(t.Context(), req)
	require.NoError(t, err)
	lease.Release()
	waitReserve(t, pool, req, 3)
	other := *a
	other.ID++
	b, err := pool.Acquire(t.Context(), reserveRequest(&other, "two"))
	require.NoError(t, err)
	require.Nil(t, b.conn.reserveBinding)
	b.Release()
	waitReserve(t, pool, req, 3)
	rotated := *a
	rotated.Credentials = map[string]any{"access_token": "updated", "chatgpt_account_id": "chatgpt-acc", "plan_type": "team"}
	next := reserveRequest(&rotated, "one")
	require.NotEqual(t, req.reserveRoute, next.reserveRoute)
	fresh, err := pool.Acquire(t.Context(), next)
	require.NoError(t, err)
	require.Nil(t, fresh.conn.reserveBinding)
	require.True(t, lease.conn.isClosed())
	fresh.Release()
	waitReserve(t, pool, next, 3)
	next.ForcePreferredConn = true
	next.PreferredConnID = lease.ConnID()
	_, err = pool.Acquire(t.Context(), next)
	require.ErrorIs(t, err, errOpenAIWSPreferredConnUnavailable)
	pool.ClearAccount(a.ID)
	_, _, total := pool.AccountPoolLoad(a.ID)
	require.Zero(t, total)
}

func TestOpenAIWSReserveConcurrentlyClaimOnce(t *testing.T) {
	pool, a := reserveFixture(t, 12)
	req := reserveRequest(a, "initial")
	l, err := pool.Acquire(t.Context(), req)
	require.NoError(t, err)
	defer l.Release()
	waitReserve(t, pool, req, 3)
	var wg sync.WaitGroup
	results := make(chan *openAIWSConnLease, 8)
	for i := range 8 {
		r := reserveRequest(a, fmt.Sprint(i))
		wg.Add(1)
		go func() {
			defer wg.Done()
			got, err := pool.Acquire(t.Context(), r)
			if err != nil {
				t.Error(err)
				return
			}
			results <- got
		}()
	}
	wg.Wait()
	close(results)
	ids := map[string]bool{}
	for result := range results {
		require.False(t, ids[result.ConnID()])
		ids[result.ConnID()] = true
		result.Release()
	}
	require.Len(t, ids, 8)
	_, _, total := pool.AccountPoolLoad(a.ID)
	require.LessOrEqual(t, total, 12)
}

func TestOpenAIWSReserveRejectedStopsBackgroundFill(t *testing.T) {
	pool, a := reserveFixture(t, 16)
	var attempts atomic.Int32
	pool.setClientDialerForTest(&oauthReliabilityEdgePoolDialer{dial: func(_ context.Context, h http.Header) (openAIWSClientConn, int, http.Header, error) {
		if h.Get("Session-Id") != "" {
			return &openAIWSFakeConn{}, 0, nil, nil
		}
		attempts.Add(1)
		return nil, 403, http.Header{"Retry-After": {"120"}}, errors.New("rejected")
	}})
	r := reserveRequest(a, "initial")
	lease, err := pool.Acquire(t.Context(), r)
	require.NoError(t, err)
	lease.Release()
	waitReserve(t, pool, r, 0)
	pool.runBackgroundCleanupSweep(time.Now())
	waitReserve(t, pool, r, 0)
	require.Equal(t, int32(1), attempts.Load())
	ap := pool.getOrCreateAccountPool(a.ID)
	ap.mu.Lock()
	until := ap.reservePauseUntil
	ap.mu.Unlock()
	require.Greater(t, time.Until(until), 110*time.Second)
}

func TestOpenAIWSReserveHTTPAndNativeFirstFrames(t *testing.T) {
	type observation struct {
		headers http.Header
		body    []byte
		conn    int32
	}
	frames := make(chan observation, 10)
	var dials atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := dials.Add(1)
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		for {
			_, frame, err := conn.ReadMessage()
			if err != nil {
				return
			}
			frames <- observation{r.Header.Clone(), frame, id}
			if conn.WriteMessage(websocket.TextMessage, []byte(openAIWSHTTPUpstreamCompleted)) != nil {
				return
			}
		}
	}))
	t.Cleanup(server.Close)
	svc, a, httpUpstream := httpBridgeFixture(t, server.URL)
	svc.cfg.Gateway.OpenAIWS.MaxConnsPerAccount = 12
	svc.cfg.Gateway.OpenAIWS.ReserveMinIdle = 3
	svc.cfg.Gateway.OpenAIWS.ReserveMaxIdle = 10
	svc.cfg.Gateway.OpenAIWS.StoreDisabledConnMode = "strict"
	svc.cfg.Gateway.OpenAIWS.DeltaContextEnabled = false
	a.Credentials["access_token"] = "sk-test"
	a.Credentials["plan_type"] = "plus"
	a.Credentials["chatgpt_account_id"] = "fixture-workspace"
	a.Extra["codex_fingerprint_seed"] = newCodexFingerprintSeed()
	send := func(session string) observation {
		c, _ := httpBridgeContext(session)
		c.Set("api_key", &APIKey{ID: 123, UserID: 456})
		c.Request.Header.Set("Thread-Id", session)
		result, err := svc.Forward(t.Context(), c, a, []byte(oauthReliabilityEdgeBoundaryBody))
		require.NoError(t, err)
		require.NotNil(t, result)
		require.Zero(t, httpUpstream.callCount)
		select {
		case frame := <-frames:
			return frame
		case <-time.After(time.Second):
			t.Fatal("missing frame")
			return observation{}
		}
	}
	first := send("session-A")
	ap := svc.openaiWSPool.getOrCreateAccountPool(a.ID)
	require.Eventually(t, func() bool {
		ap.mu.Lock()
		defer ap.mu.Unlock()
		return ap.lastAcquire != nil && ap.lastAcquire.reserveRoute != "" && ap.spareCountLocked(ap.lastAcquire.reserveRoute) == 3
	}, 3*time.Second, 5*time.Millisecond)
	require.Empty(t, frames)
	require.Equal(t, int32(4), dials.Load())
	second := send("session-B")
	require.NotEqual(t, first.conn, second.conn)
	require.Equal(t, "Bearer sk-test", second.headers.Get("Authorization"))
	require.Equal(t, "fixture-workspace", second.headers.Get("Chatgpt-Account-Id"))
	for _, h := range []string{"Session-Id", "Session_Id", "Thread-Id", "X-Client-Request-Id", "X-Codex-Window-Id", "X-Codex-Installation-Id", "X-Codex-Turn-Metadata", "X-Codex-Turn-State", "X-Codex-Routing-Hint"} {
		require.Empty(t, second.headers.Get(h), h)
	}
	for _, field := range []string{"session_id", "thread_id", "x-codex-window-id", "x-codex-installation-id"} {
		require.NotEmpty(t, gjson.GetBytes(second.body, "client_metadata."+field).Str, field)
	}
	require.NotEqual(t, gjson.GetBytes(first.body, "client_metadata.session_id").Str, gjson.GetBytes(second.body, "client_metadata.session_id").Str)
	third := send("session-B")
	require.Equal(t, second.conn, third.conn)

	// An independent native WS may claim another spare. Its first frame
	// must contain the new session metadata, never the HTTP caller's.
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	downstream, done := startPassthroughLifecycleServerWithHooks(t, ctx, svc, a, func(c *gin.Context) *OpenAIWSIngressHooks {
		c.Set("api_key", &APIKey{ID: 234, UserID: 567})
		c.Request.Header.Set("Session-Id", "new-native-thread")
		c.Request.Header.Set("Thread-Id", "new-native-thread")
		SetOpenAIClientTransport(c, OpenAIClientTransportWS)
		return nil
	})
	defer downstream.Close()
	client := dialPassthroughLifecycleClientWithPayload(t, downstream, nativeEdgeRequest)
	defer client.CloseNow()
	_, _, err := client.Read(ctx)
	require.NoError(t, err)
	var native observation
	select {
	case native = <-frames:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	require.NotEqual(t, second.conn, native.conn)
	require.Empty(t, native.headers.Get("Session-Id"))
	require.Equal(t, "fixture-workspace", native.headers.Get("Chatgpt-Account-Id"))
	for _, field := range []string{"session_id", "thread_id", "x-codex-window-id", "x-codex-installation-id"} {
		require.NotEmpty(t, gjson.GetBytes(native.body, "client_metadata."+field).Str, field)
	}
	require.NotEqual(t, gjson.GetBytes(second.body, "client_metadata.session_id").Str, gjson.GetBytes(native.body, "client_metadata.session_id").Str)
	_ = client.CloseNow()
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}

func TestOpenAIWSReserveCapacityAndClose(t *testing.T) {
	pool, a := reserveFixture(t, 2)
	r := reserveRequest(a, "one")
	lease, err := pool.Acquire(t.Context(), r)
	require.NoError(t, err)
	defer lease.Release()
	waitReserve(t, pool, r, 1)
	_, _, total := pool.AccountPoolLoad(a.ID)
	require.Equal(t, 2, total)
	pool.Close()
	require.False(t, lease.conn.isClosed())
}

func TestOpenAIWSReserveClearWhileFilling(t *testing.T) {
	pool, a := reserveFixture(t, 12)
	entered := make(chan struct{})
	release := make(chan struct{})
	pool.setClientDialerForTest(&oauthReliabilityEdgePoolDialer{dial: func(ctx context.Context, h http.Header) (openAIWSClientConn, int, http.Header, error) {
		if h.Get("Session-Id") == "" {
			close(entered)
			select {
			case <-ctx.Done():
				return nil, 0, nil, ctx.Err()
			case <-release:
			}
		}
		return &openAIWSFakeConn{}, 0, nil, nil
	}})
	r := reserveRequest(a, "first")
	lease, err := pool.Acquire(t.Context(), r)
	require.NoError(t, err)
	lease.Release()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("missing fill")
	}
	pool.ClearAccount(a.ID)
	close(release)
	waitReserve(t, pool, r, 0)
	_, _, n := pool.AccountPoolLoad(a.ID)
	require.Zero(t, n)
}

func TestOpenAIWSReserveLimits(t *testing.T) {
	p, a := reserveFixture(t, 20)
	p.cfg.Gateway.OpenAIWS.ReserveMinIdle = 1
	p.cfg.Gateway.OpenAIWS.ReserveMaxIdle = 2
	p.cfg.Gateway.OpenAIWS.ReuseIdleSeconds = 10
	req := reserveRequest(a, "one")
	first, err := p.Acquire(t.Context(), req)
	require.NoError(t, err)
	first.Release()
	waitReserve(t, p, req, 1)
	p.runBackgroundCleanupSweep(time.Now().Add(11 * time.Second))
	require.True(t, first.conn.isClosed())
	waitReserve(t, p, req, 1)
}

func TestOpenAIWSReserveCodexWire(t *testing.T) {
	pool, a := reserveFixture(t, 8)
	pool.cfg.Gateway.OpenAIWS.ExactFidelityEnabled = true
	pool.cfg.Gateway.OpenAIWS.Enabled = true
	pool.cfg.Gateway.OpenAIWS.OAuthEnabled = true
	pool.cfg.Gateway.OpenAIWS.ResponsesWebsocketsV2 = true
	repo := &mockAccountRepoForTest{accountsByID: map[int64]*Account{a.ID: a}}
	svc := &OpenAIGatewayService{cfg: pool.cfg, accountRepo: repo}
	pool.loadReserveAccount = svc.loadWSReserveAccount
	upgrades := make(chan http.Header, 4)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upgrades <- r.Header.Clone()
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		_, _, _ = conn.ReadMessage()
	}))
	defer server.Close()
	req := reserveRequest(a, "private")
	req.WSURL = "ws" + strings.TrimPrefix(server.URL, "http")
	req.reserveRoute = req.reserveRouteKey(req.Headers)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	conn, err := pool.dialReserve(ctx, *req.reserveTemplate())
	require.NoError(t, err)
	defer conn.close()
	h := <-upgrades
	require.Equal(t, "Bearer oauth-token", h.Get("Authorization"))
	require.Equal(t, a.GetChatGPTAccountID(), h.Get("Chatgpt-Account-Id"))
	require.NotEmpty(t, h.Values("X-Codex-Beta-Features"))
	require.Equal(t, req.Headers.Values("X-Codex-Beta-Features"), h.Values("X-Codex-Beta-Features"))
	for name := range h {
		switch strings.ToLower(name) {
		case "upgrade", "connection", "sec-websocket-key", "sec-websocket-version", "sec-websocket-extensions", "authorization", "chatgpt-account-id", "openai-beta", "x-codex-beta-features":
		default:
			t.Fatalf("unexpected upgrade header %q", name)
		}
	}
	for _, change := range []string{"disabled", "replaced", "paused", "expired", "different_proxy"} {
		newer := *a
		newer.Extra = maps.Clone(a.Extra)
		newer.Credentials = maps.Clone(a.Credentials)
		switch change {
		case "disabled":
			newer.Extra[OpenAIWSNewPoolExtraKey] = false
		case "replaced":
			newer.Credentials["access_token"] = "rotated"
		case "paused":
			newer.Schedulable = false
		case "expired":
			newer.Credentials["expires_at"] = time.Now().Add(-time.Hour).Format(time.RFC3339)
		case "different_proxy":
			id := int64(75)
			newer.ProxyID = &id
		}
		repo.accountsByID[a.ID] = &newer
		extra, err := pool.dialReserve(ctx, *req.reserveTemplate())
		require.Error(t, err, change)
		require.Nil(t, extra)
	}
	require.Empty(t, upgrades)
}

func TestOpenAIWSReserveAPIKeyManual(t *testing.T) {
	pool, a := reserveFixture(t, 5)
	a.Type = AccountTypeAPIKey
	a.Credentials = map[string]any{"api_key": "key-fixture"}
	a.Extra["openai_apikey_responses_websockets_v2_mode"] = "ctx_pool"
	r := reserveRequest(a, "one")
	c, _ := httpBridgeContext("one")
	c.Set("api_key", &APIKey{UserID: 11, ID: 12})
	r.Headers.Set("Authorization", "Bearer key-fixture")
	r.enableReserve(c, "one")
	require.Empty(t, r.reserveRoute)
	a.Extra[OpenAIWSNewPoolExtraKey] = true
	r.enableReserve(c, "one")
	require.NotEmpty(t, r.reserveRoute)
	first, err := pool.Acquire(t.Context(), r)
	require.NoError(t, err)
	first.Release()
	waitReserve(t, pool, r, 3)
	r.enableReserve(c, "two")
	next, err := pool.Acquire(t.Context(), r)
	require.NoError(t, err)
	defer next.Release()
	require.NotNil(t, next.conn.reserveBinding)
	require.NotEqual(t, first.ConnID(), next.ConnID())
}

func TestOpenAIWSReserveUpgradeCompatibility(t *testing.T) {
	pool, a := reserveFixture(t, 12)
	r := reserveRequest(a, "first")
	r.Headers.Add(codexExcludeStreamFields, "")
	r.Headers.Add(codexExcludeStreamFields, "delta.sequence_number")
	r.Headers.Add(codexExcludeResponse, "tools")
	r.Headers.Set("X-Codex-Beta-Features", "feature-a")
	template := r.reserveTemplate()
	for _, h := range []string{codexExcludeStreamFields, codexExcludeResponse, "X-Codex-Beta-Features"} {
		require.Equal(t, r.Headers.Values(h), template.Headers.Values(h))
	}
	require.Empty(t, template.Headers.Get("Authorization"))
	require.Empty(t, template.Headers.Get("Session-Id"))
	first, err := pool.Acquire(t.Context(), r)
	require.NoError(t, err)
	first.Release()
	waitReserve(t, pool, r, 3)
	for _, mutate := range []func(*openAIWSAcquireRequest){
		func(q *openAIWSAcquireRequest) { q.Headers.Set(codexExcludeStreamFields, "delta.sequence_number") },
		func(q *openAIWSAcquireRequest) { q.Headers.Del(codexExcludeResponse) },
		func(q *openAIWSAcquireRequest) { q.Headers.Del("X-Codex-Beta-Features") },
		func(q *openAIWSAcquireRequest) { q.sessionGeneration = 1 },
		func(q *openAIWSAcquireRequest) { q.skipReserve = true },
	} {
		q := cloneOpenAIWSAcquireRequest(r)
		q.ForceNewConn = true
		mutate(&q)
		lease, err := pool.Acquire(t.Context(), q)
		require.NoError(t, err)
		require.Nil(t, lease.conn.reserveBinding)
		lease.Release()
	}
	r.ForceNewConn = true
	lease, err := pool.Acquire(t.Context(), r)
	require.NoError(t, err)
	defer lease.Release()
	require.NotNil(t, lease.conn.reserveBinding)
}

func TestOpenAIWSReserveDisabledAndIneligibleRequests(t *testing.T) {
	p, a := reserveFixture(t, 8)
	p.cfg.Gateway.OpenAIWS.ReserveMinIdle = 0
	p.cfg.Gateway.OpenAIWS.ReserveMaxIdle = 0
	r := reserveRequest(a, "private")
	lease, err := p.Acquire(t.Context(), r)
	require.NoError(t, err)
	lease.Release()
	waitReserve(t, p, r, 0)
	c, _ := httpBridgeContext("private")
	for _, h := range []string{"Cookie", "X-Oai-Attestation", openAICookieWSGenerationHeader} {
		q := cloneOpenAIWSAcquireRequest(r)
		q.Headers.Set(h, "private")
		q.enableReserve(c, "private")
		require.Empty(t, q.reserveRoute, h)
	}
	for _, mode := range []string{"off", "passthrough"} {
		a.Extra["openai_oauth_responses_websockets_v2_mode"] = mode
		require.Empty(t, reserveRequest(a, "private").reserveRoute)
	}
}
