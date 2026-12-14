//go:build unit

package service

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
)

func TestOpenAIWSEdgePoolReclaimsDirtyReplacementBeforeAdmission(t *testing.T) {
	for _, tc := range []struct {
		name              string
		forceNew, blocked bool
	}{
		{"other_caller", false, false},
		{"other_caller_backoff", false, true},
		{"force_new", true, false},
		{"force_new_backoff", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pool, dialer, req := newReaderLoopTestPool(t, 1)
			req.Account.Type = AccountTypeOAuth
			req.oauthReuseScope = "caller-a"
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			first, err := pool.Acquire(ctx, req)
			require.NoError(t, err)
			first.Release()
			dialer.dialed()[0].messages <- []byte(`{"type":"response.output_text.delta"}`)
			require.Eventually(t, first.conn.readerLoopPending, time.Second, time.Millisecond)

			req.ForceNewConn = tc.forceNew
			if !tc.forceNew {
				req.oauthReuseScope = "caller-b"
			}
			admissions := 0
			req.BeforeFreshDial = func(context.Context, openAIWSFreshDialInfo) (*openAIWSEdgeDialLease, error) {
				admissions++
				if tc.blocked {
					return nil, errOpenAIWSEdgeBackoff
				}
				return nil, nil
			}
			next, err := pool.Acquire(ctx, req)
			if tc.blocked {
				require.ErrorIs(t, err, errOpenAIWSEdgeBackoff)
				require.Nil(t, next)
				require.Len(t, dialer.dialed(), 1)
			} else {
				require.NoError(t, err)
				defer next.Release()
				require.False(t, next.Reused())
				require.Equal(t, req.handshakeCompatibility(), next.conn.handshakeCompatibility)
				require.Len(t, dialer.dialed(), 2)
			}
			require.Equal(t, 1, admissions)
			requireConnGone(t, pool, req.Account.ID, first.conn.id)
			requireConnClosed(t, first.conn)
		})
	}
}

func TestOpenAIWSEdgePoolTriesSecondMatchingIdleBeforeAdmission(t *testing.T) {
	for _, mode := range []string{"same_hint", "other_hint", "other_scope", "force_new"} {
		t.Run(mode, func(t *testing.T) {
			cfg := &config.Config{}
			cfg.Gateway.OpenAIWS.MaxConnsPerAccount = 3
			cfg.Gateway.OpenAIWS.MaxIdlePerAccount = 3
			cfg.Gateway.OpenAIWS.PoolTargetUtilization = 1 // keep just the two requested sockets
			pool := newOpenAIWSConnPool(cfg)
			t.Cleanup(pool.Close)
			dialer := &openAIWSCountingDialer{}
			pool.setClientDialerForTest(dialer)
			req := openAIWSAcquireRequest{
				Account: &Account{ID: 9402, Platform: PlatformOpenAI, Type: AccountTypeOAuth},
				WSURL:   "wss://fixture.invalid/responses", Headers: make(http.Header), oauthReuseScope: "caller-a",
			}
			req.Headers.Set(openAICodexRoutingHintHeader, "model=gpt-5.5")
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			busy, err := pool.Acquire(ctx, req)
			require.NoError(t, err)
			defer busy.Release()
			other := cloneOpenAIWSAcquireRequest(req)
			switch mode {
			case "other_hint":
				other.Headers.Set(openAICodexRoutingHintHeader, "model=gpt-5.5;tier=priority")
			case "other_scope":
				other.oauthReuseScope = "caller-b"
			case "force_new":
				req.ForceNewConn = true
			}
			idle, err := pool.Acquire(ctx, other)
			require.NoError(t, err)
			id := idle.ConnID()
			idle.Release()
			busy.conn.lastUsedNano.Store(time.Now().Add(-time.Second).UnixNano())
			admissions := 0
			req.BeforeFreshDial = func(context.Context, openAIWSFreshDialInfo) (*openAIWSEdgeDialLease, error) {
				admissions++
				return nil, errOpenAIWSEdgeBackoff
			}
			next, err := pool.Acquire(ctx, req)
			if mode == "same_hint" {
				require.NoError(t, err)
				defer next.Release()
				require.True(t, next.Reused())
				require.Equal(t, id, next.ConnID())
				require.Zero(t, admissions)
			} else {
				require.ErrorIs(t, err, errOpenAIWSEdgeBackoff)
				require.Nil(t, next)
				require.Equal(t, 1, admissions)
			}
			require.False(t, idle.conn.isClosed())
			require.Equal(t, 2, dialer.DialCount())
		})
	}
}
