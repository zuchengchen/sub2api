//go:build unit

package handler

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type codex180KeyReader struct {
	service.APIKeyRepository
	current *service.APIKey
	err     error
	ids     []int64
}

func (r *codex180KeyReader) GetByID(_ context.Context, id int64) (*service.APIKey, error) {
	r.ids = append(r.ids, id)
	return r.current, r.err
}

type codex180RateReader struct {
	service.UserGroupRateRepository
	reads [][2]int64
}

func (r *codex180RateReader) GetRPMOverrideByUserAndGroup(_ context.Context, userID, groupID int64) (*int, error) {
	r.reads = append(r.reads, [2]int64{userID, groupID})
	return nil, errors.New("synthetic RPM lookup failure")
}

// Exercise the real handler with an accepted 0.180.0 declaration. Revocations
// between middleware and the early handshake must stop before the RPM read.
// The unchanged control reaches billing, which must defer on an RPM error.
func TestCodex180PreconnectRechecksAuthorization(t *testing.T) {
	cfg := &config.Config{RunMode: config.RunModeStandard}
	cfg.Gateway.OpenAIWS.SourcePreconnectEnabled = true
	cfg.Gateway.OpenAIWS.ModeRouterV2Enabled = true
	cfg.Gateway.OpenAIWS.MaxIngressConnectionsPerAPIKey = 4
	gateway := service.NewOpenAIGatewayService(nil, nil, nil, nil, nil, nil, nil, cfg, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)
	gateway.StopOpenAICodexTicketHarvester()
	t.Cleanup(gateway.CloseOpenAIWSPool)
	keys, rates := &codex180KeyReader{}, &codex180RateReader{}
	billing := service.NewBillingCacheService(nil, nil, nil, nil, nil, rates, cfg, nil)
	t.Cleanup(billing.Stop)
	handler := &OpenAIGatewayHandler{
		cfg: cfg, gatewayService: gateway, billingCacheService: billing,
		apiKeyService:     service.NewAPIKeyService(keys, nil, nil, nil, nil, nil, cfg),
		concurrencyHelper: &ConcurrencyHelper{},
	}

	const session = "019896d3-3842-72e5-8726-bf0544ccb208"
	const model = "gpt-5.4"
	metadata, err := json.Marshal(map[string]any{
		"model": model, "session_id": session, "thread_id": session, "window_id": session + ":0",
		"request_kind": "prewarm", "history_initialization": "new", "thread_source": "user",
		"agent_name": "/root", "window_number": 0, "turn_id": "",
	})
	require.NoError(t, err)
	fresh := func() *service.APIKey {
		group := &service.Group{ID: 47, Hydrated: true, Status: service.StatusActive, Platform: service.PlatformOpenAI}
		return &service.APIKey{
			ID: 37, Key: "local-test", Status: service.StatusActive, UserID: 23, GroupID: &group.ID, Group: group,
			User: &service.User{ID: 23, Concurrency: 1, Status: service.StatusActive, Balance: 100},
		}
	}

	principal := middleware.AuthSubject{UserID: 23, Concurrency: 1}
	check := func(t *testing.T, subject middleware.AuthSubject, original *service.APIKey, wantIDs []int64, wantRPM [][2]int64) {
		t.Helper()
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodGet, "/v1/responses", nil)
		h := c.Request.Header
		h.Set("Connection", "Upgrade")
		h.Set("Upgrade", "websocket")
		h.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")
		h.Set("Sec-WebSocket-Version", "13")
		h.Set("Version", "0.180.0")
		h.Set("Originator", "codex_exec")
		h.Set("User-Agent", "codex_exec/0.180.0 (Mac OS 26.4.0; arm64) xterm-256color (codex_exec; 0.180.0)")
		h.Set("session-id", session)
		h.Set("thread-id", session)
		h.Set("X-Codex-Window-Id", session+":0")
		h.Set("X-Codex-Turn-Metadata", string(metadata))

		c.Set("api_key", original)
		require.Equal(t, model, gateway.CodexSourcePreconnectModel(c))
		keys.ids, rates.reads = nil, nil
		pre, release, err := handler.prepareCodexSourcePreconnect(t.Context(), c, original, subject)
		require.NoError(t, err)
		require.Nil(t, pre)
		require.Nil(t, release)
		require.Equal(t, wantIDs, keys.ids)
		require.Equal(t, wantRPM, rates.reads)
	}
	original := fresh()
	readKey := []int64{original.ID}
	t.Run("wrong principal", func(t *testing.T) {
		wrong := principal
		wrong.UserID++
		check(t, wrong, original, nil, nil)
	})
	t.Run("original key disabled", func(t *testing.T) {
		revoked := fresh()
		revoked.Status = "inactive"
		check(t, principal, revoked, nil, nil)
	})
	t.Run("key lookup unavailable", func(t *testing.T) {
		keys.err = errors.New("synthetic key lookup failure")
		defer func() { keys.err = nil }()
		check(t, principal, original, readKey, nil)
	})
	t.Run("RPM unavailable", func(t *testing.T) {
		keys.current = fresh()
		check(t, principal, original, readKey, [][2]int64{{original.UserID, original.Group.ID}})
	})
	for _, tc := range []struct {
		name   string
		change func(k *service.APIKey)
	}{
		{"key replaced", func(k *service.APIKey) { k.ID++ }},
		{"secret changed", func(k *service.APIKey) { k.Key = "rotated" }},
		{"owner changed", func(k *service.APIKey) { k.UserID++ }},
		{"key disabled", func(k *service.APIKey) { k.Status = "inactive" }},
		{"user disabled", func(k *service.APIKey) { k.User.Status = "inactive" }},
		{"user concurrency changed", func(k *service.APIKey) { k.User.Concurrency++ }},
		{"group replaced", func(k *service.APIKey) { k.Group.ID++ }},
		{"group access revoked", func(k *service.APIKey) { k.User.RestrictPublicGroups = true }},
		{"IP whitelist changed", func(k *service.APIKey) { k.IPWhitelist = []string{"192.0.2.4"} }},
		{"IP blacklist changed", func(k *service.APIKey) { k.IPBlacklist = []string{"192.0.2.5"} }},
		{"model forbidden", func(k *service.APIKey) {
			k.Group.ModelAllowlist = service.GroupModelAllowlist{Enabled: true, Models: []string{"gpt-5.4-mini"}}
		}},
		{"quota exhausted", func(k *service.APIKey) { k.Quota, k.QuotaUsed = 1, 1 }},
		{"balance exhausted", func(k *service.APIKey) { k.User.Balance = 0 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			keys.current = fresh()
			tc.change(keys.current)
			check(t, principal, original, readKey, nil)
		})
	}
}
