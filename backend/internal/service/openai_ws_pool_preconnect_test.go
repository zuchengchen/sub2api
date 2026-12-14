//go:build unit

package service

import (
	"context"
	"crypto/sha256"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
)

func newWSPreconnectPoolFixture(t *testing.T, limit int) (*openAIWSConnPool, openAIWSAcquireRequest, *openAIWSCountingDialer) {
	t.Helper()
	cfg := &config.Config{}
	cfg.Gateway.OpenAIWS.MaxConnsPerAccount = limit
	cfg.Gateway.OpenAIWS.MaxIdlePerAccount = limit
	p := newOpenAIWSConnPool(cfg)
	t.Cleanup(p.Close)
	d := &openAIWSCountingDialer{}
	p.setClientDialerForTest(d)
	return p, openAIWSAcquireRequest{
		Account: &Account{ID: 911, Concurrency: limit, Platform: PlatformOpenAI, Type: AccountTypeOAuth},
		WSURL:   "wss://fixture.invalid/responses", preconnect: true,
	}, d
}

func checkWSPreconnectState(t *testing.T, p *openAIWSConnPool, accountID int64, pending, public int) {
	t.Helper()
	ap := p.getOrCreateAccountPool(accountID)
	ap.mu.Lock()
	defer ap.mu.Unlock()
	require.Len(t, ap.preconnects, pending)
	require.Equal(t, pending, ap.creating)
	require.Len(t, ap.conns, public)
	require.Nil(t, ap.lastAcquire)
	require.False(t, ap.prewarmActive)
	require.Zero(t, ap.prewarmFails)
}

func TestOpenAIWSConnPool_PreconnectPrivateUntilCommitAndRelease(t *testing.T) {
	p, req, d := newWSPreconnectPoolFixture(t, 1)
	ctx, cancel := context.WithCancel(context.Background())
	l, err := p.Acquire(ctx, req)
	cancel() // the dial deadline does not own the first-frame handoff
	require.NoError(t, err)
	require.False(t, l.Reused())
	checkWSPreconnectState(t, p, req.Account.ID, 1, 0)
	require.False(t, p.PinConn(req.Account.ID, l.ConnID()))
	require.ErrorIs(t, l.WriteJSON(map[string]any{}, time.Second), errOpenAIWSConnClosed)
	_, err = l.ReadMessage(time.Second)
	require.ErrorIs(t, err, errOpenAIWSConnClosed)
	inflight, waiters, conns := p.AccountPoolLoad(req.Account.ID)
	require.Equal(t, [3]int{1, 0, 1}, [3]int{inflight, waiters, conns})
	ctx, done := context.WithTimeout(context.Background(), time.Second)
	defer done()
	_, err = p.Acquire(ctx, req)
	require.ErrorIs(t, err, errOpenAIWSConnQueueFull)
	ordinary := req
	ordinary.preconnect = false
	ordinary.ForcePreferredConn = true
	ordinary.PreferredConnID = l.ConnID()
	_, err = p.Acquire(ctx, ordinary)
	require.ErrorIs(t, err, errOpenAIWSPreferredConnUnavailable)

	require.True(t, l.commitPreconnect())
	require.False(t, l.commitPreconnect())
	checkWSPreconnectState(t, p, req.Account.ID, 0, 1)
	require.True(t, l.conn.isLeased())
	require.NoError(t, l.WriteJSON(map[string]any{}, time.Second))
	l.Release()
	require.False(t, l.commitPreconnect())
	checkWSPreconnectState(t, p, req.Account.ID, 0, 1)
	next, err := p.Acquire(ctx, ordinary)
	require.NoError(t, err)
	defer next.Release()
	require.True(t, next.Reused())
	require.False(t, next.commitPreconnect())
	require.Equal(t, l.ConnID(), next.ConnID())
	require.Equal(t, 1, d.DialCount())
	m := p.SnapshotMetrics()
	require.EqualValues(t, 4, m.AcquireTotal)
	require.EqualValues(t, 1, m.AcquireCreateTotal)
	require.EqualValues(t, 1, m.AcquireReuseTotal)
	require.Zero(t, m.AcquireQueueWaitTotal)
}

func TestOpenAIWSConnPool_PreconnectNeverReplacesOrReusesIdle(t *testing.T) {
	p, req, d := newWSPreconnectPoolFixture(t, 2)
	ordinary := req
	ordinary.preconnect = false
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	l, err := p.Acquire(ctx, ordinary)
	require.NoError(t, err)
	l.Release()
	private, err := p.Acquire(ctx, req)
	require.NoError(t, err)
	require.NotEqual(t, l.ConnID(), private.ConnID())
	req.ForceNewConn = true // also set by OAuth recovery retries
	_, err = p.Acquire(ctx, req)
	require.ErrorIs(t, err, errOpenAIWSConnQueueFull)
	require.False(t, l.conn.isClosed())
	again, err := p.Acquire(ctx, ordinary)
	require.NoError(t, err)
	defer again.Release()
	require.Equal(t, l.ConnID(), again.ConnID())
	require.Zero(t, p.SnapshotMetrics().ScaleDownTotal)
	require.Equal(t, 2, d.DialCount())
	private.Release()
	require.True(t, private.conn.isClosed())
}

func TestOpenAIWSConnPool_PreconnectDiscard(t *testing.T) {
	for _, action := range []string{"release", "mark_broken", "clear", "close", "expired", "dirty", "peer_close"} {
		t.Run(action, func(t *testing.T) {
			p, req, d := newWSPreconnectPoolFixture(t, 1)
			l, err := p.Acquire(context.Background(), req)
			require.NoError(t, err)
			switch action {
			case "release":
				l.Release()
			case "mark_broken":
				l.MarkBroken()
			case "clear":
				p.ClearAccount(req.Account.ID)
			case "close":
				p.Close()
			case "expired":
				l.conn.createdAtNano.Store(time.Now().Add(-2 * p.maxConnAge()).UnixNano())
			case "dirty":
				l.conn.readerLoopResults = make(chan []byte, 1)
				l.conn.readerLoopResults <- []byte("{}")
			case "peer_close":
				l.conn.readerLoopPeerClosed.Store(true)
			}
			require.False(t, l.commitPreconnect())
			require.True(t, l.conn.isClosed())
			l.Release()
			l.Release()
			checkWSPreconnectState(t, p, req.Account.ID, 0, 0)
			if action == "close" {
				_, err := p.Acquire(context.Background(), req)
				require.ErrorIs(t, err, errOpenAIWSConnClosed)
				require.Equal(t, 1, d.DialCount())
				return
			}
			next, err := p.Acquire(context.Background(), req)
			require.NoError(t, err)
			defer next.Release()
			require.NotEqual(t, l.ConnID(), next.ConnID())
		})
	}
}

func TestOpenAIWSConnPool_PreconnectCancelInFlight(t *testing.T) {
	for _, action := range []string{"clear", "close", "cancel"} {
		t.Run(action, func(t *testing.T) {
			p, req, _ := newWSPreconnectPoolFixture(t, 1)
			started := make(chan struct{})
			late := &openAIWSFakeConn{}
			p.setClientDialerForTest(&oauthReliabilityEdgePoolDialer{dial: func(ctx context.Context, _ http.Header) (openAIWSClientConn, int, http.Header, error) {
				close(started)
				<-ctx.Done()
				return late, http.StatusSwitchingProtocols, nil, nil // upgrade and cancellation raced
			}})
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			result := make(chan error, 1)
			go func() {
				l, err := p.Acquire(ctx, req)
				if l != nil {
					l.Release()
					err = errors.New("late socket admitted")
				}
				result <- err
			}()
			select {
			case <-started:
			case <-time.After(time.Second):
				t.Fatal("dial never started")
			}
			checkWSPreconnectState(t, p, req.Account.ID, 1, 0)
			_, err := p.Acquire(ctx, req)
			require.ErrorIs(t, err, errOpenAIWSConnQueueFull)
			want := errOpenAIWSConnClosed
			switch action {
			case "clear":
				p.ClearAccount(req.Account.ID)
			case "close":
				p.Close()
			case "cancel":
				cancel()
				want = context.Canceled
			}
			select {
			case err := <-result:
				require.ErrorIs(t, err, want)
			case <-time.After(time.Second):
				t.Fatal("pending dial was not canceled")
			}
			late.mu.Lock()
			closed := late.closed
			late.mu.Unlock()
			require.True(t, closed)
			checkWSPreconnectState(t, p, req.Account.ID, 0, 0)
		})
	}
}

func TestOpenAIWSConnPool_PreconnectCommitReleaseRace(t *testing.T) {
	p, req, _ := newWSPreconnectPoolFixture(t, 1)
	for range 32 {
		l, err := p.Acquire(context.Background(), req)
		require.NoError(t, err)
		start := make(chan struct{})
		results := make(chan bool, 2)
		for range 2 {
			go func() {
				<-start
				results <- l.commitPreconnect()
			}()
		}
		close(start)
		l.Release()
		first, second := <-results, <-results
		require.False(t, first && second)
		require.False(t, l.commitPreconnect())
		if first || second {
			checkWSPreconnectState(t, p, req.Account.ID, 0, 1)
			require.False(t, l.conn.isLeased())
			require.False(t, l.conn.isClosed())
			p.ClearAccount(req.Account.ID)
		}
		require.True(t, l.conn.isClosed())
		checkWSPreconnectState(t, p, req.Account.ID, 0, 0)
	}
}

func TestOpenAIWSConnPool_PreconnectGuardsAndEdgeAdmission(t *testing.T) {
	p, req, d := newWSPreconnectPoolFixture(t, 1)
	for _, mutate := range []func(*openAIWSAcquireRequest){
		func(r *openAIWSAcquireRequest) { r.PreferredConnID = "existing" },
		func(r *openAIWSAcquireRequest) { r.ForcePreferredConn = true },
		func(r *openAIWSAcquireRequest) {
			r.Headers = make(http.Header)
			r.Headers.Set(openAICookieWSGenerationHeader, "g")
		},
	} {
		invalid := req
		mutate(&invalid)
		_, err := p.Acquire(context.Background(), invalid)
		require.Error(t, err)
	}
	req.BeforeFreshDial = func(_ context.Context, _ openAIWSFreshDialInfo) (*openAIWSEdgeDialLease, error) {
		return nil, errOpenAIWSEdgeBackoff
	}
	_, err := p.Acquire(context.Background(), req)
	require.ErrorIs(t, err, errOpenAIWSEdgeBackoff)
	require.Zero(t, d.DialCount())
	checkWSPreconnectState(t, p, req.Account.ID, 0, 0)
}

func TestOpenAIWSConnPool_PreconnectOAuthRecovery(t *testing.T) {
	p, req, _ := newWSPreconnectPoolFixture(t, 1)
	account, repo, executor, provider := newOpenAIRecoveryFixture()
	svc := &OpenAIGatewayService{accountRepo: repo, openAITokenProvider: provider}
	req.Account = account
	req.Headers = make(http.Header)
	req.Headers.Set("Authorization", "Bearer "+account.GetOpenAIAccessToken())
	initial := sha256.Sum256([]byte(req.Headers.Get("Authorization")))
	var resolved [sha256.Size]byte
	req.HeadersFactory = func(ctx context.Context, h http.Header) (http.Header, *Account, error) {
		h, owner, err := svc.refreshOpenAIWSAuthHeaders(ctx, account, h)
		if err == nil {
			resolved = sha256.Sum256([]byte(h.Get("Authorization")))
		}
		return h, owner, err
	}
	calls := 0
	p.setClientDialerForTest(&oauthReliabilityEdgePoolDialer{dial: func(_ context.Context, h http.Header) (openAIWSClientConn, int, http.Header, error) {
		calls++
		checkWSPreconnectState(t, p, req.Account.ID, 1, 0)
		require.True(t, resolved == sha256.Sum256([]byte(h.Get("Authorization"))))
		if resolved == initial {
			return nil, http.StatusUnauthorized, nil, errors.New("unauthorized")
		}
		return &openAIWSFakeConn{}, http.StatusSwitchingProtocols, nil, nil
	}})
	l, err := svc.acquireOpenAIWSWithAuthRecovery(context.Background(), p, &req)
	require.NoError(t, err)
	defer l.Release()
	require.Equal(t, 3, calls)
	require.EqualValues(t, 1, executor.calls.Load())
	require.True(t, resolved != initial && resolved == sha256.Sum256([]byte(req.Headers.Get("Authorization"))))
	require.EqualValues(t, 3, p.SnapshotMetrics().AcquireTotal)
	require.EqualValues(t, 1, p.SnapshotMetrics().AcquireCreateTotal)
	checkWSPreconnectState(t, p, req.Account.ID, 1, 0)
	require.True(t, l.commitPreconnect())
	checkWSPreconnectState(t, p, req.Account.ID, 0, 1)
}
