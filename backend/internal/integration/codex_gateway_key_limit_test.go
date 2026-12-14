//go:build integration && embed

package integration

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/pkg/timezone"
	"github.com/coder/websocket"
	"github.com/stretchr/testify/require"
)

// Use real authentication twice while the key is full. Both a cold lookup
// and its cached successor must enforce the stored limit before any egress.
func TestCodexSchedulingKeyLimitColdAndWarm(t *testing.T) {
	require.NoError(t, timezone.Init("UTC"))
	for _, mode := range []string{"http", "ctx_pool", "passthrough"} {
		t.Run(mode, func(t *testing.T) {
			f := newCodexIntegrationGateway(t, newCodexIntegrationStore(t), newCodexIntegrationUpstream(t), mode)
			key := f.keys[0]
			require.Equal(t, 4, key.Concurrency)
			var release []func()
			defer func() {
				for _, r := range release {
					r()
				}
			}()
			for range key.Concurrency {
				slot, err := f.concurrency.AcquireAPIKeySlot(t.Context(), key.ID, key.Concurrency)
				require.NoError(t, err)
				require.True(t, slot.Acquired)
				release = append(release, slot.ReleaseFunc)
			}
			for i := range 2 {
				marker := fmt.Sprintf("%s-key-denied-%d", mode, i)
				if mode == "http" {
					resp, err := f.post(t.Context(), key.Key, marker, "/v1/responses")
					require.NoError(t, err)
					body, err := io.ReadAll(resp.Body)
					require.NoError(t, err)
					require.NoError(t, resp.Body.Close())
					require.Equal(t, http.StatusTooManyRequests, resp.StatusCode)
					require.Contains(t, string(body), "api_key")
				} else {
					err := f.runWS(key, marker)
					require.Error(t, err)
					require.Equal(t, websocket.StatusTryAgainLater, websocket.CloseStatus(err))
				}
				f.drain(t)
				require.Empty(t, f.upstream.requestsFor(marker))
				require.Empty(t, f.rows(t, key.ID))
				users, err := f.slots.GetUserConcurrency(context.Background(), key.UserID)
				require.NoError(t, err)
				require.Zero(t, users, "a key rejection must not consume a user slot")
				active, err := f.store.redis.ZCard(t.Context(), fmt.Sprintf("concurrency:api_key:%d", key.ID)).Result()
				require.NoError(t, err)
				require.EqualValues(t, key.Concurrency, active)
			}
			complete := func(i int) {
				k := f.keys[i]
				marker := fmt.Sprintf("%s-key-admitted-%d", mode, i)
				if mode == "http" {
					f.completedHTTP(t, k, marker, "/v1/responses")
				} else {
					f.completedWS(t, k, marker)
					f.expected[k.ID]++
					f.waitRows(t, k.ID, f.expected[k.ID])
				}
				require.Len(t, f.upstream.requestsFor(marker), 1)
			}
			complete(1)
			for _, r := range release {
				r()
			}
			release = nil
			complete(0)
			f.testLedgerAndSlots(t)
			f.assertFaultPeerSlots(t, false)
		})
	}
}
