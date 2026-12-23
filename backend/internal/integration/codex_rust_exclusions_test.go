//go:build linux && integration && embed && rustintegration

package integration

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/Wei-Shaw/sub2api/internal/repository"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

type rustGatewayReader struct {
	accounts service.AccountRepository
	proxies  service.ProxyRepository
}

func (r rustGatewayReader) GetAccount(ctx context.Context, id int64) (*service.Account, error) {
	return r.accounts.GetByID(ctx, id)
}
func (r rustGatewayReader) GetProxy(ctx context.Context, id int64) (*service.Proxy, error) {
	return r.proxies.GetByID(ctx, id)
}

// The SIWC grant is synthetic and valid only for the dedicated dead-end proxy.
type rustGatewayGrant struct {
	account                       int64
	proxy                         string
	acquired, validated, released atomic.Int32
}

func (g *rustGatewayGrant) AcquireOpenAISIWCGatewayGrant(_ context.Context, a *service.Account) (service.OpenAISIWCGatewayGrant, error) {
	if a == nil || a.ID != g.account || !a.IsSIWCEnabled() {
		return service.OpenAISIWCGatewayGrant{}, errors.New("unexpected SIWC grant request")
	}
	g.acquired.Add(1)
	return service.OpenAISIWCGatewayGrant{
		AccessToken: "synthetic-siwc-token", ProxyURL: g.proxy,
		ValidateBeforeSend: func(context.Context) error { g.validated.Add(1); return nil },
		Release:            func() { g.released.Add(1) },
	}, nil
}

func rustGatewayExclusions(t *testing.T, f *codexIntegrationGateway) {
	t.Helper()
	ctx := t.Context()
	db, ent := f.store.db, f.store.ent
	proxies := repository.NewProxyRepository(ent, db)
	groups := repository.NewGroupRepository(ent, db)
	keys := repository.NewAPIKeyRepository(ent, db)
	cfg := &config.Config{Totp: config.TotpConfig{EncryptionKey: strings.Repeat("42", 32)}}
	cfg.Default.RateMultiplier = 1
	accounts := service.NewAccountService(f.accountRepo, groups, service.NewBillingService(cfg, nil))
	cipher, err := repository.NewAESEncryptor(cfg)
	require.NoError(t, err)
	repo := repository.NewOpenAIOAuthReauthRepository(db)
	managed, ok := repo.(service.OpenAIAuthConnectionRepository)
	require.True(t, ok)
	updater, ok := f.accountRepo.(service.OpenAIOAuthReauthCredentialUpdater)
	require.True(t, ok)
	oauth := service.NewOpenAIOAuthService(proxies, repository.NewOpenAIOAuthClient())
	t.Cleanup(oauth.Stop)
	auth := service.NewOpenAIOAuthReauthService(repo, rustGatewayReader{f.accountRepo, proxies}, updater, oauth, cipher, true, nil, nil)
	f.gateway.SetOpenAIAuthConnections(auth)
	grant := &rustGatewayGrant{}
	f.gateway.SetOpenAISIWCGatewayCredentials(grant)
	// Configure all accounts and providers before any request starts.
	type denial struct {
		name, platform, kind, host, model string
		key                               *service.APIKey
		seen, bad                         atomic.Int32
	}
	cases := []*denial{
		{name: "api_key", platform: service.PlatformOpenAI, kind: service.AccountTypeAPIKey, host: "api.openai.com", model: "gpt-5.2"},
		{name: "siwc", platform: service.PlatformOpenAI, kind: service.AccountTypeOAuth, host: "api.openai.com", model: "gpt-5.4"},
		{name: "bps", platform: service.PlatformOpenAI, kind: service.AccountTypeOAuth, host: "bps.openai.com", model: "gpt-6-astra"},
		{name: "other_platform", platform: service.PlatformGrok, kind: service.AccountTypeAPIKey, host: "api.x.ai", model: "grok-4.5"},
	}
	for _, c := range cases {
		name := "integration-rust-exclusion-" + c.name
		group := &service.Group{Name: name, Platform: c.platform, Status: service.StatusActive, SubscriptionType: service.SubscriptionTypeStandard, RateMultiplier: 1}
		require.NoError(t, groups.Create(ctx, group))
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodConnect || r.Host != c.host+":443" || !rustGatewayOwnsConnection(r, os.Getpid()) {
				c.bad.Add(1)
			} else {
				c.seen.Add(1)
			}
			// Never resolve the external hostname or dial an upstream here.
			http.Error(w, "local test denial", http.StatusForbidden)
		}))
		t.Cleanup(srv.Close)
		proxy := &service.Proxy{Name: name, Protocol: "http", Host: "127.0.0.1", Port: srv.Listener.Addr().(*net.TCPAddr).Port, Status: service.StatusActive}
		require.NoError(t, proxies.Create(ctx, proxy))
		cred := map[string]any{"access_token": syntheticCodexIntegrationJWT(name), "chatgpt_account_id": "workspace-" + name, "expires_at": float64(4102444800)}
		extra := map[string]any{}
		switch c.name {
		case "api_key":
			cred = map[string]any{"api_key": "sk-synthetic-api-key"}
			extra["openai_responses_supported"] = true
			extra["openai_responses_mode"] = "force_responses"
		case "siwc":
			extra[service.OpenAISIWCEnabledKey] = true
		case "other_platform":
			cred = map[string]any{"api_key": "sk-synthetic-other-platform", "base_url": "https://api.x.ai/v1"}
		}
		limit := 4
		a, err := accounts.Create(ctx, service.CreateAccountRequest{Name: name, Platform: c.platform, Type: c.kind, Credentials: cred, Extra: extra, Concurrency: &limit, ProxyID: &proxy.ID, GroupIDs: []int64{group.ID}, Priority: 1})
		require.NoError(t, err)
		if c.name == "siwc" {
			grant.account = a.ID
			grant.proxy = srv.URL
		}
		if c.name == "bps" {
			rustGatewaySelectBPS(t, managed, cipher, a.ID)
		}
		require.NoError(t, f.accountRepo.SetSchedulable(ctx, a.ID, true))
		c.key = &service.APIKey{UserID: f.users[0].ID, GroupID: &group.ID, Key: "sk-" + name, Name: name, Quota: 100, Concurrency: 4, Status: service.StatusActive}
		require.NoError(t, keys.Create(ctx, c.key))
	}
	for _, tc := range cases {
		t.Run("excluded_"+tc.name, func(t *testing.T) {
			before := rustGatewayHealthy(t)
			n := f.upstream.connectCount()
			payload, err := json.Marshal(map[string]any{"model": tc.model, "stream": false, "input": "hello"})
			require.NoError(t, err)
			code, _ := rustGatewayPost(t, f, tc.key, payload)
			f.drain(t)
			require.Positive(t, tc.seen.Load(), "request must reach the expected dead-end CONNECT proxy using Go")
			require.Zero(t, tc.bad.Load())
			require.GreaterOrEqual(t, code, 400)
			require.Less(t, code, 600)
			if tc.name == "siwc" {
				require.Positive(t, grant.acquired.Load())
				require.Positive(t, grant.validated.Load())
				require.Equal(t, grant.acquired.Load(), grant.released.Load())
			}
			require.Equal(t, n, f.upstream.connectCount())
			after := rustGatewayHealthy(t)
			require.Equal(t, before.HTTP.RustAttempts, after.HTTP.RustAttempts)
			require.Equal(t, before.WS.RustAttempts, after.WS.RustAttempts)
			require.Equal(t, before.WS.RustWrites, after.WS.RustWrites)
			require.Equal(t, before.Fallback, after.Fallback)
			require.Equal(t, before.SocketUnavailable, after.SocketUnavailable)
			require.Empty(t, f.rows(t, tc.key.ID))
			var balance, quota float64
			var dedup int
			err = db.QueryRowContext(t.Context(), "SELECT u.balance,k.quota_used,(SELECT count(*) FROM usage_billing_dedup d WHERE d.api_key_id=k.id) FROM api_keys k JOIN users u ON u.id=k.user_id WHERE k.id=$1", tc.key.ID).Scan(&balance, &quota, &dedup)
			require.NoError(t, err)
			require.Equal(t, 100.0, balance)
			require.Zero(t, quota)
			require.Zero(t, dedup)
			t.Logf("attested Go CONNECTs=%d Rust attempt delta=0", tc.seen.Load())
		})
	}
}

func rustGatewaySelectBPS(t *testing.T, repo service.OpenAIAuthConnectionRepository, cipher service.SecretEncryptor, accountID int64) {
	t.Helper()
	c := &service.OpenAIAuthConnection{
		ID: uuid.NewString(), AccountID: accountID, Kind: "bps", Label: "synthetic", Status: "active",
		RefreshState: "idle", Revision: 1, Scopes: []string{}, Capabilities: []string{"responses"},
		ClientID: openai.ExcelClientID, Subject: "synthetic-user", IdentityVerified: true, Workspace: "synthetic-workspace",
	}
	raw, err := json.Marshal(map[string]any{
		"_connection_id": c.ID, "_account_id": strconv.FormatInt(c.AccountID, 10), "_connection_kind": c.Kind, "_connection_subject": c.Subject,
		"access_token": "synthetic-selected-bps-grant", "chatgpt_account_id": c.Workspace, "client_id": c.ClientID, "expires_at": "4102444800",
	})
	require.NoError(t, err)
	c.CredentialsCiphertext, err = cipher.Encrypt(string(raw))
	require.NoError(t, err)
	require.NoError(t, repo.CreateAuthConnection(t.Context(), c))
	selected, err := repo.SelectAuthConnection(t.Context(), accountID, c.ID, c.Revision)
	require.NoError(t, err)
	require.True(t, selected)
	managed, err := repo.AuthConnectionsManaged(t.Context(), accountID)
	require.NoError(t, err)
	require.True(t, managed)
}
