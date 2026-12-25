//go:build linux && integration && embed && rustintegration

package integration

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/codextransport"
	"github.com/Wei-Shaw/sub2api/internal/pkg/timezone"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/coder/websocket"
	"github.com/gin-gonic/gin"
	gnet "github.com/shirou/gopsutil/v4/net"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// Only run in an isolated test environment without Internet egress. The fixture
// preserves the official TLS authority and terminates every CONNECT locally.
func TestCodexRustFullGateway(t *testing.T) {
	require.NoError(t, timezone.Init("UTC"))
	gin.SetMode(gin.TestMode)
	t.Setenv("HOST_PROC", "/proc")
	require.Equal(t, "1", os.Getenv("SUB2API_CODEX_RUST_TEST_ISOLATED"), "run inside the isolated integration environment")
	store := newCodexIntegrationStore(t)
	upstream := newCodexIntegrationUpstream(t)
	attestRustGatewayProxy(t, upstream)

	for _, mode := range []string{"http", "passthrough", "ctx_pool"} {
		t.Run(mode, func(t *testing.T) {
			f := newCodexIntegrationGateway(t, store, upstream, mode)
			if mode == "http" {
				rustGatewayExclusions(t, f)
			}
			before := rustGatewayHealthy(t)
			initial := upstream.connectCount()
			f.testRejection(t)
			rustGatewayFullSlots(t, f)
			denied := rustGatewayHealthy(t)
			require.Equal(t, initial, upstream.connectCount())
			require.Equal(t, before.HTTP, denied.HTTP)
			require.Equal(t, before.WS, denied.WS)
			if mode == "http" {
				f.testHTTPComplete(t)
				rustGatewayBuffered(t, f)
				f.testHTTPIsolation(t)
				f.testHTTPCancel(t)
				f.testHTTPFailover(t)
			} else {
				f.testWSComplete(t)
				f.testWSIsolation(t)
				f.testWSReplay(t)
			}
			f.testLedgerAndSlots(t)
			for _, key := range append(append([]*service.APIKey{}, f.keys...), f.failoverKey) {
				var n int
				err := store.db.QueryRowContext(t.Context(), "SELECT count(*) FROM usage_logs u JOIN api_keys k ON k.id=u.api_key_id WHERE k.id=$1 AND u.group_id=k.group_id AND u.group_id=$2", key.ID, *key.GroupID).Scan(&n)
				require.NoError(t, err)
				require.Equal(t, f.expected[key.ID], n, "ledger group must equal the key's persisted group")
			}
			after := rustGatewayHealthy(t)
			require.Equal(t, before.Fallback, after.Fallback)
			require.Equal(t, before.SocketUnavailable, after.SocketUnavailable)
			require.Equal(t, before.HTTP.GoAttempts, after.HTTP.GoAttempts)
			require.Equal(t, before.WS.GoAttempts, after.WS.GoAttempts)
			require.Equal(t, before.WS.GoWrites, after.WS.GoWrites)
			observed := upstream.requestsWithPrefix(mode + "-")
			require.NotEmpty(t, observed)
			tunnels := upstream.connectCount() - initial
			require.Positive(t, tunnels)
			for _, r := range observed {
				require.Equal(t, mode != "http", r.websocket)
				require.Contains(t, r.header.Get("User-Agent"), "0.180.0")
				if version := r.header.Get("Version"); version != "" {
					require.Equal(t, "0.180.0", version)
				}
				require.Contains(t, []int64{f.accounts[0].ID, f.accounts[1].ID}, r.accountID)
			}
			if mode == "http" {
				require.Equal(t, before.WS, after.WS)
				require.EqualValues(t, len(observed), after.HTTP.RustAttempts-before.HTTP.RustAttempts)
				require.EqualValues(t, len(observed), after.HTTP.RustResponses-before.HTTP.RustResponses)
			} else {
				require.Equal(t, before.HTTP, after.HTTP)
				require.EqualValues(t, tunnels, after.WS.RustAttempts-before.WS.RustAttempts)
				require.EqualValues(t, tunnels, after.WS.RustResponses-before.WS.RustResponses)
				require.EqualValues(t, len(observed), after.WS.RustWrites-before.WS.RustWrites)
			}
			require.Empty(t, upstream.errorsSnapshot())
			t.Logf("attested %s CONNECTs=%d observed requests=%d Rust fallback delta=0", mode, tunnels, len(observed))
		})
		// The gateway owns its WS pool and closes it at subtest cleanup.
		requireRustGatewayIdle(t)
	}
	require.Empty(t, upstream.errorsSnapshot())
}

func TestCodex180RustPreconnectHandler(t *testing.T) {
	t.Setenv("HOST_PROC", "/proc")
	require.Equal(t, "1", os.Getenv("SUB2API_CODEX_RUST_TEST_ISOLATED"), "run inside the isolated integration environment")
	runCodexPreconnectHandler(t, true, attestRustGatewayProxy)
	requireRustGatewayIdle(t)
}

func requireRustGatewayIdle(t *testing.T) {
	t.Helper()
	require.Eventually(t, func() bool {
		s := codextransport.Snapshot(t.Context())
		return s.Healthy && s.InFlight == 0 && s.ActiveHTTP != nil && *s.ActiveHTTP == 0 && s.ActiveWS != nil && *s.ActiveWS == 0 && s.Queued != nil && *s.Queued == 0
	}, 10*time.Second, 100*time.Millisecond)
}

func attestRustGatewayProxy(t *testing.T, upstream *codexIntegrationUpstream) {
	t.Helper()
	pid := rustGatewayWorker(t)
	// Use a new front end instead of mutating an active http.Server's Handler.
	proxy := upstream.proxy
	t.Cleanup(proxy.Close)
	upstream.proxy = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect || r.Host != "chatgpt.com:443" || !rustGatewayOwnsConnection(r, pid) {
			upstream.recordError("unexpected CONNECT destination or process")
			http.Error(w, "denied", http.StatusForbidden)
			return
		}
		proxy.Config.Handler.ServeHTTP(w, r)
	}))
}

func rustGatewayHealthy(t *testing.T) codextransport.Status {
	t.Helper()
	s := codextransport.Snapshot(t.Context())
	require.True(t, s.Healthy)
	require.False(t, s.Degraded)
	require.Equal(t, "all", s.Mode)
	require.Equal(t, "0.180.0", s.Version)
	require.Equal(t, s.Version, s.Protocol)
	require.NotEmpty(t, s.Build)
	return s
}

func rustGatewayWorker(t *testing.T) int {
	t.Helper()
	file := os.Getenv("SUB2API_CODEX_RUST_TEST_BIN")
	require.True(t, filepath.IsAbs(file), "SUB2API_CODEX_RUST_TEST_BIN must name an absolute path")
	bin, err := os.Open(file)
	require.NoError(t, err)
	defer bin.Close()
	st, err := bin.Stat()
	require.NoError(t, err)
	require.True(t, st.Mode().IsRegular() && st.Mode().Perm()&0022 == 0)
	hash := sha256.New()
	_, err = io.Copy(hash, bin)
	require.NoError(t, err)
	digest := hex.EncodeToString(hash.Sum(nil))
	require.Equal(t, os.Getenv("SUB2API_CODEX_RUST_TEST_SHA256"), digest)
	dir, err := os.MkdirTemp("/tmp", "crg-")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, os.RemoveAll(dir)) })
	socket, policy := filepath.Join(dir, "r.sock"), filepath.Join(dir, "rollout.json")
	require.NoError(t, os.WriteFile(policy, []byte("{\"mode\":\"all\"}"), 0600))
	t.Setenv(codextransport.RolloutEnv, policy)
	const socketEnv = "SUB2API_CODEX_RUST_SOCKET"
	t.Setenv(socketEnv, socket)
	ca := os.Getenv("CODEX_CA_CERTIFICATE")
	require.NotEmpty(t, ca)
	cmd := exec.Command(file)
	cmd.Dir = dir
	cmd.Env = []string{socketEnv + "=" + socket, "CODEX_CA_CERTIFICATE=" + ca}
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
	require.NoError(t, cmd.Start())
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	t.Cleanup(func() {
		_ = cmd.Process.Signal(syscall.SIGTERM)
		select {
		case err := <-exited:
			require.NoError(t, err)
		case <-time.After(35 * time.Second):
			_ = cmd.Process.Kill()
			<-exited
			t.Error("worker failed to stop after SIGTERM")
		}
	})
	pid := cmd.Process.Pid
	running, err := os.Stat(fmt.Sprintf("/proc/%d/exe", pid))
	require.NoError(t, err)
	require.True(t, os.SameFile(st, running))
	require.Eventually(t, func() bool {
		info, err := os.Lstat(socket)
		return err == nil && info.Mode()&os.ModeSocket != 0 && info.Mode().Perm() == 0600 && codextransport.Snapshot(t.Context()).Healthy
	}, 8*time.Second, 100*time.Millisecond)
	c, err := net.DialUnix("unix", nil, &net.UnixAddr{Name: socket, Net: "unix"})
	require.NoError(t, err)
	defer c.Close()
	conn, err := c.SyscallConn()
	require.NoError(t, err)
	var peer *syscall.Ucred
	var peerErr error
	require.NoError(t, conn.Control(func(fd uintptr) {
		peer, peerErr = syscall.GetsockoptUcred(int(fd), syscall.SOL_SOCKET, syscall.SO_PEERCRED)
	}))
	require.NoError(t, peerErr)
	require.EqualValues(t, pid, peer.Pid)
	require.EqualValues(t, os.Geteuid(), peer.Uid)
	status := rustGatewayHealthy(t)
	t.Logf("worker sha256=%s build=%s protocol=%s", digest, status.Build, status.Protocol)
	return pid
}

// Check the full client-side TCP tuple against open descriptors, not just a
// header or a global transport counter that could belong to a different call.
func rustGatewayOwnsConnection(r *http.Request, pid int) bool {
	local, ok := r.Context().Value(http.LocalAddrContextKey).(net.Addr)
	if !ok {
		return false
	}
	conns, err := gnet.ConnectionsPidWithoutUidsWithContext(r.Context(), "tcp4", int32(pid))
	if err != nil {
		return false
	}
	addr := func(a gnet.Addr) string { return net.JoinHostPort(a.IP, strconv.FormatUint(uint64(a.Port), 10)) }
	for _, c := range conns {
		if c.Pid == int32(pid) && c.Status == "ESTABLISHED" && c.Laddr.IP == "127.0.0.1" && c.Raddr.IP == "127.0.0.1" && addr(c.Laddr) == r.RemoteAddr && addr(c.Raddr) == local.String() {
			return true
		}
	}
	return false
}

func rustGatewayFullSlots(t *testing.T, f *codexIntegrationGateway) {
	t.Helper()
	key := f.keys[0]
	require.Equal(t, 4, key.Concurrency)
	for range key.Concurrency {
		slot, err := f.concurrency.AcquireAPIKeySlot(t.Context(), key.ID, key.Concurrency)
		require.NoError(t, err)
		require.True(t, slot.Acquired)
		defer slot.ReleaseFunc()
	}
	marker := f.mode + "-key-denied"
	if f.mode == "http" {
		resp, err := f.post(t.Context(), key.Key, marker, "/v1/responses")
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		require.Equal(t, http.StatusTooManyRequests, resp.StatusCode)
	} else {
		err := f.runWS(key, marker)
		require.Error(t, err)
		require.Equal(t, websocket.StatusTryAgainLater, websocket.CloseStatus(err))
	}
	f.drain(t)
	require.Empty(t, f.rows(t, key.ID))
	n, err := f.store.redis.ZCard(t.Context(), fmt.Sprintf("concurrency:api_key:%d", key.ID)).Result()
	require.NoError(t, err)
	require.EqualValues(t, key.Concurrency, n)
}

func rustGatewayBuffered(t *testing.T, f *codexIntegrationGateway) {
	t.Helper()
	const marker = "http-buffered"
	body, err := sjson.SetBytes(codexIntegrationPayload(marker, false), "stream", false)
	require.NoError(t, err)
	key := f.keys[0]
	code, raw := rustGatewayPost(t, f, key, body)
	require.Equal(t, http.StatusOK, code)
	require.True(t, gjson.ValidBytes(raw))
	require.Equal(t, "completed", gjson.GetBytes(raw, "status").Str)
	require.Equal(t, "resp_"+marker, gjson.GetBytes(raw, "id").Str)
	require.Equal(t, "OK", gjson.GetBytes(raw, "output.0.content.0.text").Str)
	require.Len(t, f.upstream.requestsFor(marker), 1)
	f.expected[key.ID]++
	f.waitRows(t, key.ID, f.expected[key.ID])
}

func rustGatewayPost(t *testing.T, f *codexIntegrationGateway, key *service.APIKey, body []byte) (int, []byte) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, f.server.URL+"/v1/responses", bytes.NewReader(body))
	require.NoError(t, err)
	req.Header = codexIntegrationHeaders(key.Key)
	client := http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	require.NoError(t, err)
	return resp.StatusCode, raw
}
