//go:build linux && unit

package service

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/codextransport"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// Exercise the actual IPC client and the common pool/passthrough dialer.
// An HTTP status and a plausible prefix do not prove a complete rejection.
func TestOpenAIWSRustRejectionRequiresCompleteBody(t *testing.T) {
	for _, tc := range []struct {
		name     string
		status   int
		prefix   string
		complete bool
	}{
		{"truncated_auth", 401, "", false},
		{"truncated_account", 403, `{"error":{"type":"permission_error"}}`, false},
		{"truncated_edge", 403, "<html>challenge", false},
		{"truncated_not_found", 404, "", false},
		{"truncated_gone", 410, "", false},
		{"truncated_upgrade", 426, "", false},
		{"truncated_quota", 429, "", false},
		{"truncated_overload", 503, "", false},
		{"complete_auth", 401, "", true},
		{"complete_edge", 403, "<html>challenge", true},
		{"complete_upgrade", 426, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, err := os.MkdirTemp("/tmp", "cdx-reject-")
			require.NoError(t, err)
			t.Cleanup(func() { _ = os.RemoveAll(dir) })
			policy := filepath.Join(dir, "policy")
			require.NoError(t, os.WriteFile(policy, []byte(`{"mode":"all"}`), 0600))
			t.Setenv(codextransport.RolloutEnv, policy)
			path := filepath.Join(dir, "worker")
			ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
			require.NoError(t, err)
			defer ln.Close()
			require.NoError(t, os.Chmod(path, 0600))
			t.Setenv("SUB2API_CODEX_RUST_SOCKET", path)
			deadline := time.Now().Add(5 * time.Second)
			require.NoError(t, ln.SetDeadline(deadline))
			done := make(chan struct{})
			go func() {
				defer close(done)
				c, err := ln.AcceptUnix()
				if err != nil {
					t.Error(err)
					return
				}
				defer c.Close()
				_ = c.SetDeadline(deadline)
				var h [5]byte
				if _, err := io.ReadFull(c, h[:]); err != nil || h[0] != 'Q' || binary.BigEndian.Uint32(h[1:]) > 128<<10 {
					t.Error("missing IPC request")
					return
				}
				raw := make([]byte, binary.BigEndian.Uint32(h[1:]))
				var q codextransport.Request
				if _, err := io.ReadFull(c, raw); err != nil || json.Unmarshal(raw, &q) != nil || q.Op != "ws" {
					t.Error("expected a WS request")
					return
				}
				if q.TimeoutMS <= 0 || q.TimeoutMS >= 3000 {
					t.Errorf("worker deadline must fit inside checkout: %d ms", q.TimeoutMS)
				}
				write := func(kind byte, data string) {
					h[0] = kind
					binary.BigEndian.PutUint32(h[1:], uint32(len(data)))
					if _, err := c.Write(append(h[:], data...)); err != nil {
						t.Error(err)
					}
				}
				write('H', fmt.Sprintf(`{"status":%d,"headers":[["cf-mitigated","challenge"]],"v":1,"protocol":"HTTP/1.1","version":"0.180.0","build":"codex-transport/0.1.0"}`, tc.status))
				if tc.prefix != "" {
					write('D', tc.prefix)
				}
				if tc.complete {
					write('F', "")
				} else {
					write('E', `{"code":"ws_rejection_incomplete","unsent":false}`)
				}
			}()
			rejections := 0
			req := openAIWSAcquireRequest{
				Account:        newCodexSynthTestAccount(17739, AccountTypeOAuth),
				WSURL:          "wss://fixture.invalid/responses",
				Headers:        http.Header{"Session-Id": {tc.name}},
				onUnauthorized: func(*Account, string) { rejections++ },
			}
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			conn, err := oauthReliabilityEdgePool(t).dialConn(ctx, req)
			<-done
			require.Nil(t, conn)
			var dial *openAIWSDialError
			require.ErrorAs(t, err, &dial)
			wantRejections := 0
			if tc.complete && tc.status == 401 {
				wantRejections = 1
			}
			require.Equal(t, wantRejections, rejections)
			require.Equal(t, tc.complete && tc.status == 403, openAIWSEdgeBackoffEligibleFailure(err))
			ended := tc.status == 401 || tc.status == 403 || tc.status == 404 || tc.status == 410
			require.Equal(t, ended, liveSessionEnded(&liveSidebandHandshakeError{status: dial.StatusCode, err: dial.Err}))
			svc := &OpenAIGatewayService{rateLimitService: newOpenAIAdvancedSchedulerRateLimitService("true")}
			t.Cleanup(resetOpenAIAdvancedSchedulerSettingCacheForTest)
			svc.ReportOpenAIAccountScheduleResult(req.Account, "", false, nil, err)
			rate, _, _ := svc.openaiAccountStats.snapshot(req.Account.ID)
			require.Equal(t, tc.complete, rate > 0)
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			recordOpenAIWSDialRejected(c, req.Account, err)
			events := oauthReplayOpsEvents(t, c)
			require.Len(t, events, 1)
			require.Equal(t, tc.status, events[0].UpstreamStatusCode)
			if tc.complete {
				require.Equal(t, tc.status, dial.StatusCode)
				require.Equal(t, tc.prefix, string(dial.ResponseBody))
				require.Equal(t, "challenge", dial.ResponseHeaders.Get("cf-mitigated"))
				require.False(t, codextransport.IsTransportError(err))
				return
			}
			require.True(t, codextransport.IsTransportError(err))
			require.Zero(t, dial.StatusCode)
			require.Empty(t, dial.ResponseBody)
			require.Empty(t, dial.ResponseHeaders)
			require.ErrorContains(t, err, fmt.Sprintf("HTTP %d", tc.status))
			require.Equal(t, "ws_rejection_incomplete", events[0].Reason)
			require.Empty(t, events[0].Detail)
			require.False(t, isOpenAIWSIngressTurnRetryable(wrapOpenAIWSIngressTurnError("read_upstream", err, false)))
		})
	}
}
