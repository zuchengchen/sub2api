//go:build unit && linux

package repository

import (
	"context"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/codextransport"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

// These are the original Go routes, including ALPN fallback and a Rust
// refusal with verified non-delivery. No external OAuth issuer is involved.
func TestCodexOAuthGoSubmission(t *testing.T) {
	for _, tc := range []struct {
		name, grant, wire, reply string
		unknown                  bool
	}{
		{"login-selected-out", "login", "h1", "disconnect", true},
		{"refresh-off", "refresh", "h1", "disconnect", true},
		{"import-selected-out", "import", "h1", "empty", true},
		{"login-h2", "login", "h2", "empty", true},
		{"refresh-h2", "refresh", "h2", "disconnect", true},
		{"import-h2-alpn-h1", "import", "alpn-h1", "disconnect", true},
		{"login-redirect", "login", "h1", "redirect", true},
		{"refresh-confirmed-rejection", "refresh", "h1", "reject", false},
		{"rust-unsent-go-ambiguous", "refresh", "fallback", "disconnect", true},
		{"rust-unsent-go-undialed", "refresh", "fallback", "dial-failed", false},
		{"login-undialed", "login", "h1", "dial-failed", false},
		{"unconfigured", "refresh", "legacy", "disconnect", false},
		{"unbound-refresh", "unbound", "h1", "disconnect", false},
		{"other-client", "other", "h1", "disconnect", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			policy := `{"mode":"selected","accounts":[11]}`
			if tc.wire == "fallback" {
				policy = `{"mode":"all"}`
			}
			if tc.name == "refresh-off" {
				policy = `{"mode":"off"}`
			}
			auxiliaryTestRollout(t, policy)
			if tc.wire == "legacy" {
				t.Setenv(codextransport.RolloutEnv, "")
			}
			ipc := auxiliaryTestPeer(t, "unsent")
			var calls atomic.Int32
			srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				if calls.Add(1) != 1 || err != nil || len(body) == 0 || r.Method != "POST" || r.URL.Path != "/oauth/token" || (r.ProtoMajor == 2) != (tc.wire == "h2") {
					t.Error("incorrect or replayed token request")
					w.WriteHeader(400)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				switch tc.reply {
				case "redirect":
					w.Header().Set("Location", "/different")
					w.WriteHeader(http.StatusTemporaryRedirect)
				case "disconnect":
					panic(http.ErrAbortHandler)
				case "reject":
					w.WriteHeader(http.StatusBadRequest)
					_, _ = io.WriteString(w, `{"error":"invalid_grant"}`)
				default:
					_, _ = io.WriteString(w, `{}`)
				}
			}))
			if tc.wire == "h2" || tc.wire == "alpn-h1" {
				srv.EnableHTTP2 = tc.wire == "h2"
				srv.StartTLS()
				ca := filepath.Join(t.TempDir(), "test.pem")
				require.NoError(t, os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0600))
				t.Setenv("CODEX_CA_CERTIFICATE", ca)
			} else {
				srv.Start()
			}
			defer srv.Close()
			if tc.reply == "dial-failed" {
				srv.Close()
			}
			client := &openaiOAuthService{tokenURL: srv.URL + "/oauth/token"}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			var err error
			switch tc.grant {
			case "login":
				_, err = client.ExchangeCode(ctx, "synthetic-code", "proof", "", "", "")
			case "import":
				_, err = client.RefreshToken(service.WithCodexRefreshImport(ctx, openai.ClientID), "synthetic-refresh", "")
			case "unbound":
				_, err = client.RefreshToken(ctx, "synthetic-refresh", "")
			default:
				id := openai.ClientID
				if tc.grant == "other" {
					id = "other"
				}
				ctx = service.WithCodexAuxiliaryAccount(ctx, &service.Account{ID: 12, Type: service.AccountTypeOAuth, Platform: service.PlatformOpenAI})
				_, err = client.RefreshTokenWithClientID(ctx, "synthetic-refresh", "", id)
			}
			require.NoError(t, ctx.Err())
			require.Error(t, err)
			if tc.unknown {
				require.ErrorIs(t, err, service.ErrCodexOAuthDeliveryUnknown)
			} else {
				require.NotErrorIs(t, err, service.ErrCodexOAuthDeliveryUnknown)
			}
			if tc.reply == "dial-failed" {
				require.Zero(t, calls.Load())
			} else {
				require.Equal(t, int32(1), calls.Load())
			}
			if tc.wire == "fallback" {
				require.Len(t, ipc, 1)
			} else {
				require.Empty(t, ipc)
			}
		})
	}
}
