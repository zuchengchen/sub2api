package codextransport

import (
	"crypto/sha256"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestRustTransportRedisPendingRefreshSurvivesRestart(t *testing.T) {
	server, restart, publish := redisPins(t)
	ctx := t.Context()
	publish(`{"mode":"all"}`)
	digest := sha256.Sum256([]byte("synthetic-credential"))
	owner, ok := ClaimRefresh(ctx, digest)
	require.True(t, ok)
	require.Equal(t, []string{refreshClaimsKey}, server.Keys())
	require.Len(t, owner.owner, 32)
	require.Len(t, owner.field, 64)
	require.Equal(t, owner.owner, server.HGet(refreshClaimsKey, owner.field))
	// A timeout is never evidence of non-delivery.
	server.FastForward(30 * 24 * time.Hour)
	restart()
	publish(`{"mode":"off"}`)
	_, ok = ClaimRefresh(ctx, digest)
	require.False(t, ok)
	replacement, ok := ClaimRefresh(ctx, sha256.Sum256([]byte("new-synthetic-grant")))
	require.True(t, ok)
	require.True(t, replacement.Resolve())
	require.True(t, owner.Resolve())
	newOwner, ok := ClaimRefresh(ctx, digest)
	require.True(t, ok)
	require.False(t, owner.Resolve(), "late cleanup must not remove a newer claim")
	server.SetError("synthetic storage interruption")
	require.False(t, newOwner.Resolve())
	_, ok = ClaimRefresh(ctx, sha256.Sum256([]byte("another-synthetic-grant")))
	require.False(t, ok)
	server.SetError("")
	require.True(t, newOwner.Resolve())
	require.Empty(t, server.Keys())
}

func TestRustTransportRedisRefreshSingleOwner(t *testing.T) {
	redisPins(t)
	digest := sha256.Sum256([]byte("shared synthetic credential"))
	ctx := t.Context()
	var wg sync.WaitGroup
	owners := make(chan RefreshClaim, 12)
	for range cap(owners) {
		wg.Go(func() {
			if owner, ok := ClaimRefresh(ctx, digest); ok {
				owners <- owner
			}
		})
	}
	wg.Wait()
	close(owners)
	require.Len(t, owners, 1)
	require.True(t, (<-owners).Resolve())
}
