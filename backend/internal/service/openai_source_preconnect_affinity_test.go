//go:build unit

package service

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestGolden_CodexSourcePreconnectSingleSlotAffinity(t *testing.T) {
	for _, route := range []string{"eligible", "stale_soft_affinity", "strict_affinity", "force_new", "tls_profile"} {
		t.Run(route, func(t *testing.T) {
			s, c, account := sourceTestHandshake(t)
			account.Extra["openai_oauth_responses_websockets_v2_mode"] = OpenAIWSIngressModeCtxPool
			pool, req, dialer := newWSPreconnectPoolFixture(t, 1)
			req.Account = account
			private, err := pool.Acquire(t.Context(), req)
			require.NoError(t, err)
			lifetime, cancel := context.WithCancel(t.Context())
			p := &CodexSourcePreconnection{
				lifetime: lifetime, cancel: cancel, lease: private,
				binding: sourceHandshakeIdentity(c, account, sourceTestModel, OpenAIWSIngressModeCtxPool, nil),
			}
			defer p.Close()
			require.NotZero(t, p.binding.keyID)
			p.binding.digest = sourceHandshakeDigest(req.Headers, req.WSURL, req.ProxyURL, account)
			c.Set(sourcePreconnectionKey, p)
			checkWSPreconnectState(t, pool, account.ID, 1, 0)

			req.preconnect = false
			switch route {
			case "stale_soft_affinity":
				req.PreferredConnID = "evicted"
			case "strict_affinity":
				req.PreferredConnID, req.ForcePreferredConn = "evicted", true
			case "tls_profile":
				account.Extra["codex_tls_profile"] = "nodejs24"
			case "force_new":
				req.ForceNewConn = true
			}
			frame := []byte(`{"type":"response.create","model":"gpt-5.4","input":[]}`)
			l := s.takeSourcePoolPreconnection(t.Context(), c, req, sourceTestModel, frame)
			if route == "eligible" {
				require.Same(t, private, l)
				defer l.Release()
				p.Close()
				require.False(t, l.conn.isClosed())
				checkWSPreconnectState(t, pool, account.ID, 0, 1)
				require.Equal(t, 1, dialer.DialCount())
				return
			}

			// A canceled or timed-out acquire must not be the mechanism that
			// frees the provisional socket. The ordinary path needs capacity now.
			require.Nil(t, l)
			require.True(t, private.conn.isClosed())
			require.False(t, private.commitPreconnect())
			checkWSPreconnectState(t, pool, account.ID, 0, 0)
			ctx, stop := context.WithTimeout(t.Context(), time.Second)
			defer stop()
			l, err = pool.Acquire(ctx, req)
			if route == "strict_affinity" {
				require.ErrorIs(t, err, errOpenAIWSPreferredConnUnavailable)
				require.Nil(t, l)
				require.Equal(t, 1, dialer.DialCount())
				return
			}
			require.NoError(t, err)
			defer l.Release()
			require.NotEqual(t, private.ConnID(), l.ConnID())
			require.False(t, l.Reused())
			require.Equal(t, 2, dialer.DialCount())
			require.Zero(t, pool.SnapshotMetrics().AcquireQueueWaitTotal)
		})
	}
}
