//go:build unit && linux

package repository

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/pkg/codextransport"
	pkghttputil "github.com/Wei-Shaw/sub2api/internal/pkg/httputil"
	"github.com/stretchr/testify/require"
)

// Releasing an unsuccessful Rust attempt must not revoke the caller's
// context, request body, or one-shot fallback on authenticated unsent proof.
func TestRustCodexHTTPAttemptReleasePreservesFallback(t *testing.T) {
	auxiliaryTestRollout(t, `{"mode":"all"}`)
	calls := auxiliaryTestPeer(t, "unsent")
	client, cancel := context.WithCancel(t.Context())
	defer cancel()
	ctx := pkghttputil.DetachUpstreamContext(client)
	const body = `{"input":"synthetic"}`
	req, err := http.NewRequestWithContext(ctx, "POST", "https://127.0.0.1:1/backend-api/codex/responses", strings.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Session-Id", "isolated-unsent")
	d := codextransport.Plan(11, req.Header, false)
	require.True(t, d.Rust)
	resp, err := (&httpUpstreamService{}).doRustCodexHTTP(req, "", d, true)
	require.Nil(t, resp)
	require.True(t, codextransport.IsTransportError(err))
	require.NoError(t, client.Err())
	require.NoError(t, req.Context().Err())
	require.True(t, d.Fallback(req.Context(), err, true))
	require.False(t, d.Fallback(req.Context(), err, true))
	require.False(t, codextransport.Plan(11, req.Header, false).Rust)
	require.NotNil(t, req.GetBody)
	replay, err := req.GetBody()
	require.NoError(t, err)
	got, err := io.ReadAll(replay)
	require.NoError(t, err)
	require.NoError(t, replay.Close())
	require.Equal(t, body, string(got))
	require.Len(t, calls, 1)
	require.Equal(t, body, (<-calls).body)
}
