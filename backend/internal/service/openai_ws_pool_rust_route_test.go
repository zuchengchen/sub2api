//go:build unit

package service

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/pkg/codextransport"
	"github.com/stretchr/testify/require"
)

func TestOpenAIWSConnPoolRustRouteReuse(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rollout")
	require.NoError(t, os.WriteFile(path, []byte(`{"mode":"all"}`), 0600))
	t.Setenv(codextransport.RolloutEnv, path)
	pool := oauthReliabilityEdgePool(t)
	account := newCodexSynthTestAccount(17731, AccountTypeOAuth)
	req := openAIWSAcquireRequest{
		Account: account, WSURL: "wss://fixture.invalid/responses",
		Headers:         http.Header{"Session-Id": {"pool-fixture"}},
		PreferredConnID: "only", ForcePreferredConn: true,
	}
	// Install an already health-checked socket, without a dial or IPC.
	ap := pool.getOrCreateAccountPool(account.ID)
	conn := newOpenAIWSConn(req.PreferredConnID, account.ID, &openAIWSFakeConn{}, nil)
	conn.handshakeCompatibility = req.handshakeCompatibility()
	require.True(t, conn.handshakeCompatibility.rust)
	ap.mu.Lock()
	ap.conns[conn.id] = conn
	generation := ap.generation
	ap.mu.Unlock()

	// A corrupt policy cannot be interpreted as a positive Rust match.
	t.Setenv(codextransport.RolloutEnv, filepath.Join(t.TempDir(), "missing"))
	got, err := pool.Acquire(t.Context(), req)
	require.Nil(t, got)
	require.True(t, codextransport.IsTransportError(err))
	require.False(t, conn.isLeased())
	t.Setenv(codextransport.RolloutEnv, path)
	got, err = pool.Acquire(t.Context(), req)
	require.NoError(t, err)
	require.Same(t, conn, got.conn)
	require.True(t, got.Reused())
	got.Release()

	// A Go pin wins while another request is waiting for the lease token.
	req.Headers.Set("Session-Id", "pending-go")
	require.True(t, req.handshakeCompatibility().rust)
	_, err = codextransport.ReserveProfile(account.ID, "pending-go", true)
	require.NoError(t, err)
	require.True(t, conn.tryAcquire())
	stale := &openAIWSConnLease{pool: pool, accountID: account.ID, conn: conn, reused: true}
	got, err = pool.afterOpenAIWSCheckout(account.ID, generation, req, stale)
	require.Nil(t, got)
	require.True(t, codextransport.IsTransportError(err))
	require.True(t, stale.released.Load())
	require.False(t, conn.isLeased())
	require.False(t, conn.isClosed())
	require.EqualValues(t, 1, pool.metrics.acquireReuseTotal.Load())
	require.False(t, codextransport.Target(account.ID, req.Headers))
}

func TestOpenAIWSConnPoolRustRouteFill(t *testing.T) {
	t.Setenv(codextransport.RolloutEnv, "")
	_, req, _, _ := newOpenAIWSFillFixture(t, 2, 1)
	goKey := req.localHandshakeCompatibility()
	rust := req
	rust.rustTarget = true
	rustKey := rust.localHandshakeCompatibility()
	require.False(t, goKey.rust)
	require.True(t, rustKey.rust, "the pool mutex must use the captured route")
	require.False(t, sameOpenAIWSPrewarmTarget(req, rust))
	req.fillTarget = req.openAIWSFillTarget(goKey)
	rust.fillTarget = rust.openAIWSFillTarget(rustKey)
	require.NotEmpty(t, req.fillTarget)
	require.False(t, sameOpenAIWSPrewarmTarget(req, rust))
	require.True(t, sameOpenAIWSPrewarmTarget(rust, *cloneOpenAIWSPersistentAcquireRequest(&rust)))

	// A stale background task must stop before opening the wrong transport.
	rust.backgroundFill = true
	dialer := &oauthReliabilityEdgePoolDialer{dial: func(context.Context, http.Header) (openAIWSClientConn, int, http.Header, error) {
		t.Fatal("unexpected background dial")
		return nil, 0, nil, nil
	}}
	_, _, _, err := dialOpenAIWSForAccount(t.Context(), nil, rust, rust.Headers, dialer)
	require.ErrorIs(t, err, errOpenAIWSFillTargetChanged)
}

func TestOpenAIWSConnPoolRustRouteRejectedAuth(t *testing.T) {
	t.Setenv(codextransport.RolloutEnv, "")
	req := openAIWSAcquireRequest{Account: newCodexSynthTestAccount(17732, AccountTypeOAuth), WSURL: "wss://fixture.invalid/responses"}
	for _, rejected := range []bool{true, false} {
		ws := &coderOpenAIWSClientConn{authAttemptChanged: !rejected}
		dialer := &oauthReliabilityEdgePoolDialer{dial: func(context.Context, http.Header) (openAIWSClientConn, int, http.Header, error) {
			if rejected {
				return ws, http.StatusUnauthorized, nil, errors.New("rejected")
			}
			return ws, http.StatusSwitchingProtocols, nil, nil
		}}
		_, _, _, err := dialOpenAIWSForAccount(t.Context(), nil, req, nil, dialer)
		require.Error(t, err)
		require.False(t, ws.codexEligible)
	}
}
