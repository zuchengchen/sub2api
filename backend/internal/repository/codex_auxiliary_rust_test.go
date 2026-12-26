//go:build unit && linux

package repository

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/codextransport"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

type auxiliaryCall struct {
	query codextransport.Request
	body  string
}

func auxiliaryTestContext(t *testing.T, id int64) context.Context {
	a := &service.Account{ID: id, Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth}
	return service.WithCodexAuxiliaryAccount(t.Context(), a)
}

func auxiliaryTestRollout(t *testing.T, mode string) {
	path := filepath.Join(t.TempDir(), "rollout")
	require.NoError(t, os.WriteFile(path, []byte(mode), 0600))
	t.Setenv(codextransport.RolloutEnv, path)
	for _, name := range []string{codexDeviceClientDisabledEnv, "CODEX_CA_CERTIFICATE", "SSL_CERT_FILE"} {
		t.Setenv(name, "")
	}
}

// A private IPC peer and loopback-only HTTP endpoint make accidental retries
// observable without ever sending credentials to a real service.
func auxiliaryTestPeer(t *testing.T, outcome string) <-chan auxiliaryCall {
	dir, err := os.MkdirTemp("", "cx-")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socket := filepath.Join(dir, "s")
	ln, err := net.Listen("unix", socket)
	require.NoError(t, err)
	require.NoError(t, os.Chmod(socket, 0600))
	t.Setenv("SUB2API_CODEX_RUST_SOCKET", socket)
	calls := make(chan auxiliaryCall, 8)
	done := make(chan struct{})
	t.Cleanup(func() { _ = ln.Close(); <-done })
	go func() {
		defer close(done)
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			func() {
				defer conn.Close()
				_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
				read := func(kind byte) []byte {
					var h [5]byte
					if _, err := io.ReadFull(conn, h[:]); err != nil || h[0] != kind || binary.BigEndian.Uint32(h[1:]) > 1<<20 {
						return nil
					}
					data := make([]byte, binary.BigEndian.Uint32(h[1:]))
					if _, err := io.ReadFull(conn, data); err != nil {
						return nil
					}
					return data
				}
				write := func(kind byte, body string) {
					frame := binary.BigEndian.AppendUint32([]byte{kind}, uint32(len(body)))
					_, _ = conn.Write(append(frame, body...))
				}
				var q codextransport.Request
				if json.Unmarshal(read('Q'), &q) != nil {
					return
				}
				body := read('B')
				if body == nil {
					return
				}
				select {
				case calls <- auxiliaryCall{q, string(body)}:
				default:
					t.Error("unexpected repeated delivery")
					return
				}
				switch outcome {
				case "unsent":
					write('E', `{"code":"connect","unsent":true}`)
					return
				case "disconnect":
					return
				}
				write('H', `{"v":1,"version":"0.180.0","status":200,"headers":[["content-type","application/json"]],"protocol":"HTTP/1.1","build":"codex-transport/0.1.0"}`)
				if outcome == "empty" {
					write('D', `{}`)
				} else {
					write('D', `{"access_token":"synthetic","refresh_token":"renewed"}`)
				}
				if outcome != "partial" {
					write('F', "")
				}
			}()
		}
	}()
	return calls
}

func takeAuxiliaryCall(t *testing.T, calls <-chan auxiliaryCall) auxiliaryCall {
	select {
	case row := <-calls:
		require.Equal(t, "http", row.query.Op)
		require.Len(t, row.query.Scope, 64)
		_, err := hex.DecodeString(row.query.Scope)
		require.NoError(t, err)
		return row
	case <-time.After(2 * time.Second):
		t.Fatal("missing Codex IPC request")
		return auxiliaryCall{}
	}
}

func auxiliaryHeaders(q codextransport.Request) http.Header {
	h := make(http.Header)
	for _, field := range q.Headers {
		h.Add(field[0], field[1])
	}
	return h
}

func TestRustCodexAuxiliaryRefreshAndLogin(t *testing.T) {
	auxiliaryTestRollout(t, `{"mode":"all"}`)
	calls := auxiliaryTestPeer(t, "ok")
	svc := &openaiOAuthService{tokenURL: "https://127.0.0.1:1/oauth/token"}
	ctx := auxiliaryTestContext(t, 101)
	ctx = openai.WithCodexClientUserAgent(ctx, "codex-tui/0.0.0 (Linux; x86_64) xterm (codex-tui; 0.0.0)")
	token, err := svc.RefreshToken(ctx, "synthetic", "")
	require.NoError(t, err)
	require.Equal(t, "renewed", token.RefreshToken)
	call := takeAuxiliaryCall(t, calls)
	require.Contains(t, call.body, `"grant_type":"refresh_token"`)
	h := auxiliaryHeaders(call.query)
	require.NotEmpty(t, h.Get("Originator"))
	require.Contains(t, h.Get("User-Agent"), "0.180.0")
	require.NotContains(t, h.Get("User-Agent"), "0.0.0")
	require.Empty(t, h.Get("Version"))
	require.Equal(t, []string{"zstd,gzip"}, h.Values("Accept-Encoding"))
	require.Equal(t, [2]string{"accept-encoding", "zstd,gzip"}, call.query.Headers[len(call.query.Headers)-1])
	token, err = svc.ExchangeCode(t.Context(), "test-code", "test-verifier", "", "", "")
	require.NoError(t, err)
	require.Equal(t, "synthetic", token.AccessToken)
	login := takeAuxiliaryCall(t, calls)
	require.NotEqual(t, call.query.Scope, login.query.Scope)
	require.True(t, strings.HasPrefix(login.body, "grant_type=authorization_code&client_id="))
	require.Empty(t, auxiliaryHeaders(login.query).Values("Version"))
	require.Empty(t, auxiliaryHeaders(login.query).Get("Originator"))
	require.Empty(t, auxiliaryHeaders(login.query).Get("User-Agent"))
	require.Equal(t, []string{"zstd,gzip"}, auxiliaryHeaders(login.query).Values("Accept-Encoding"))
	require.Empty(t, calls)
}

func TestRustCodexAuxiliaryQuotaAndScope(t *testing.T) {
	auxiliaryTestRollout(t, `{"mode":"selected","accounts":[11,12]}`)
	calls := auxiliaryTestPeer(t, "ok")
	rt := &codexDeviceRoundTripper{timeout: 3 * time.Second}
	var previous string
	for _, id := range []int64{11, 12} {
		ctx := auxiliaryTestContext(t, id)
		for _, endpoint := range []string{"usage", "rate-limit-reset-credits"} {
			r, err := http.NewRequestWithContext(ctx, "GET", "https://127.0.0.1:1/backend-api/wham/"+endpoint, nil)
			require.NoError(t, err)
			r.Header.Set("Connection", "X-Private")
			for _, key := range []string{"X-Private", "Proxy-Authorization", "Host", "Content-Length", "Keep-Alive", "Upgrade"} {
				r.Header.Set(key, "forbidden")
			}
			r.Header.Set("Authorization", "Bearer mock")
			r.Header.Set("User-Agent", "codex-tui/0.0.0 (Linux; x86_64)")
			resp, err := rt.RoundTrip(r)
			require.NoError(t, err)
			require.Same(t, r, resp.Request)
			require.NoError(t, resp.Body.Close())
			call := takeAuxiliaryCall(t, calls)
			h := auxiliaryHeaders(call.query)
			require.Equal(t, "Bearer mock", h.Get("Authorization"))
			require.Empty(t, h.Values("Version"))
			require.Empty(t, h.Values("Originator"))
			require.Equal(t, []string{"zstd,gzip"}, h.Values("Accept-Encoding"))
			require.Equal(t, "codex-tui/0.180.0 (Linux; x86_64)", h.Get("User-Agent"))
			require.Equal(t, "codex-tui/0.0.0 (Linux; x86_64)", r.Header.Get("User-Agent"))
			for _, field := range call.query.Headers {
				require.NotEqual(t, "forbidden", field[1])
			}
			effective := r.Header.Clone()
			effective.Set("User-Agent", "codex-tui/0.180.0 (Linux; x86_64)")
			expected := sha256.Sum256([]byte(codexQuotaPoolKey(ctx, effective)))
			require.Equal(t, hex.EncodeToString(expected[:]), call.query.Scope)
			if endpoint == "usage" {
				require.NotEqual(t, previous, call.query.Scope)
			}
			previous = call.query.Scope
		}
	}
}

func TestRustCodexAuxiliaryOAuthNoReplay(t *testing.T) {
	for _, grant := range []string{"login", "refresh"} {
		t.Run(grant, func(t *testing.T) {
			for _, mode := range []string{"disconnect", "partial", "empty", "unsent"} {
				t.Run(mode, func(t *testing.T) {
					auxiliaryTestRollout(t, `{"mode":"all"}`)
					calls := auxiliaryTestPeer(t, mode)
					var goCalls atomic.Int32
					goHeaders := make(chan http.Header, 1)
					upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						if goCalls.Add(1) == 1 {
							goHeaders <- r.Header.Clone()
						}
						w.Header().Set("Content-Type", "application/json")
						_, _ = io.WriteString(w, `{"access_token":"fallback"}`)
					}))
					defer upstream.Close()
					svc := &openaiOAuthService{tokenURL: upstream.URL + "/oauth/token"}
					var token *openai.TokenResponse
					var err error
					if grant == "login" {
						token, err = svc.ExchangeCode(t.Context(), "test-code", "test-verifier", "", "", "")
					} else {
						token, err = svc.RefreshToken(auxiliaryTestContext(t, 101), "mock", "")
					}
					rustHeaders := auxiliaryHeaders(takeAuxiliaryCall(t, calls).query)
					require.Empty(t, calls)
					if mode == "unsent" {
						require.NoError(t, err)
						require.Equal(t, "fallback", token.AccessToken)
						require.EqualValues(t, 1, goCalls.Load())
						got := <-goHeaders
						for _, name := range []string{"User-Agent", "Originator", "Version"} {
							require.Equal(t, rustHeaders.Values(name), got.Values(name), name)
						}
					} else {
						require.ErrorIs(t, err, service.ErrCodexOAuthDeliveryUnknown)
						require.Zero(t, goCalls.Load())
					}
				})
			}
		})
	}
}

func TestRustCodexAuxiliaryExclusions(t *testing.T) {
	auxiliaryTestRollout(t, `{"mode":"selected","accounts":[11]}`)
	calls := auxiliaryTestPeer(t, "ok")
	var goCalls atomic.Int32
	seen := make(chan http.Header, 6)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if goCalls.Add(1) <= 6 {
			seen <- r.Header.Clone()
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"access_token":"old"}`)
	}))
	defer upstream.Close()
	svc := &openaiOAuthService{tokenURL: upstream.URL + "/oauth/token"}
	_, err := svc.ExchangeCode(t.Context(), "test-code", "test-verifier", "", "", "")
	require.NoError(t, err)
	const legacy = "codex_exec/0.166.0 (Mac OS X 14.0; arm64) iTerm (codex_exec; 0.166.0)"
	const pinned = "codex_exec/0.180.0 (Mac OS X 14.0; arm64) iTerm (codex_exec; 0.180.0)"
	device := func(ctx context.Context) context.Context { return openai.WithCodexClientUserAgent(ctx, legacy) }
	// Ordinary OAuth is pinned even outside the Rust rollout. An account
	// ID alone or a different OAuth client must retain the original UA.
	_, err = svc.RefreshToken(device(auxiliaryTestContext(t, 12)), "mock", "")
	require.NoError(t, err)
	_, err = svc.RefreshToken(device(openai.WithCodexAuthAccount(t.Context(), 11)), "mock", "")
	require.NoError(t, err)
	_, err = svc.RefreshTokenWithClientID(device(auxiliaryTestContext(t, 11)), "mock", "", "unrelated")
	require.NoError(t, err)
	client, err := newCodexDeviceReqClient("", 3*time.Second)
	require.NoError(t, err)
	_, err = client.R().SetContext(auxiliaryTestContext(t, 11)).Post(upstream.URL + "/backend-api/wham/rate-limit-reset-credits/consume")
	require.NoError(t, err)
	_, err = client.R().SetContext(auxiliaryTestContext(t, 11)).SetHeader("User-Agent", legacy).Get(upstream.URL + "/backend-api/accounts/check")
	require.NoError(t, err)
	require.Empty(t, calls)
	require.EqualValues(t, 6, goCalls.Load())
	require.Len(t, seen, 6)
	login := <-seen
	for _, name := range []string{"User-Agent", "Originator", "Version"} {
		require.Empty(t, login.Values(name), name)
	}
	for _, want := range []string{pinned, legacy, legacy} {
		h := <-seen
		require.Equal(t, []string{want}, h.Values("User-Agent"))
		require.Equal(t, []string{"codex_exec"}, h.Values("Originator"))
		require.Empty(t, h.Values("Version"))
	}
	require.Empty(t, (<-seen).Values("Version"), "redemption omits the version header")
	require.Equal(t, []string{legacy}, (<-seen).Values("User-Agent"), "web calls retain their own identity")
}

func TestRustCodexAuxiliaryAdminRefreshImport(t *testing.T) {
	for _, tc := range []struct {
		name, policy, client string
		marked, rust         bool
	}{
		{"official-full", `{"mode":"all"}`, openai.ClientID, true, true},
		{"official-batch", `{"mode":"selected","accounts":[11]}`, openai.ClientID, true, false},
		{"official-off", `{"mode":"off"}`, openai.ClientID, true, false},
		{"unmarked", `{"mode":"all"}`, openai.ClientID, false, false},
		{"different-client", `{"mode":"all"}`, "different", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			auxiliaryTestRollout(t, tc.policy)
			calls := auxiliaryTestPeer(t, "ok")
			var goCalls atomic.Int32
			seen := make(chan http.Header, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if goCalls.Add(1) == 1 {
					seen <- r.Header.Clone()
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"access_token":"go"}`)
			}))
			defer server.Close()
			ctx := t.Context()
			if tc.marked {
				// An import marker cannot turn a different grant into a Codex request.
				ctx = service.WithCodexRefreshImport(ctx, openai.ClientID)
			}
			svc := &openaiOAuthService{tokenURL: server.URL + "/oauth/token"}
			token, err := svc.RefreshTokenWithClientID(ctx, "synthetic", "", tc.client)
			require.NoError(t, err)
			var headers http.Header
			if tc.rust {
				call := takeAuxiliaryCall(t, calls)
				headers = auxiliaryHeaders(call.query)
				require.Equal(t, "synthetic", token.AccessToken)
				require.Equal(t, []string{"zstd,gzip"}, auxiliaryHeaders(call.query).Values("Accept-Encoding"))
				require.Equal(t, [2]string{"accept-encoding", "zstd,gzip"}, call.query.Headers[len(call.query.Headers)-1])
				require.Zero(t, goCalls.Load())
			} else {
				require.Equal(t, "go", token.AccessToken)
				require.EqualValues(t, 1, goCalls.Load())
				headers = <-seen
			}
			wantUA, origin := service.CodexCanonicalAuthIdentity()
			if tc.marked && tc.client == openai.ClientID {
				wantUA = "codex-tui/0.180.0 (Mac OS 15.1.0; arm64) unknown (codex-tui; 0.180.0)"
			}
			require.Equal(t, []string{wantUA}, headers.Values("User-Agent"))
			require.Equal(t, []string{origin}, headers.Values("Originator"))
			require.Empty(t, headers.Values("Version"))
			require.Empty(t, calls)
		})
	}
}
