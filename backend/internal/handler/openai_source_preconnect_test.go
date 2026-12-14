//go:build unit

package handler

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestCodexSourcePreconnectRequiresMatchingPrincipalAndGroup(t *testing.T) {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodGet, "/v1/responses", nil)
	subject := middleware.AuthSubject{UserID: 23, Concurrency: 1}
	fresh := func() *service.APIKey {
		group := &service.Group{ID: 47, Hydrated: true, Status: service.StatusActive, Platform: service.PlatformOpenAI}
		return &service.APIKey{
			ID: 37, Key: "local-test", Status: service.StatusActive, UserID: subject.UserID, GroupID: &group.ID, Group: group,
			User: &service.User{ID: subject.UserID, Concurrency: 1, Status: service.StatusActive},
		}
	}
	const model = "gpt-5.4"
	require.True(t, codexSourceKeyAdmitted(c, fresh(), subject, model))
	for _, declared := range []string{"", " gpt-5.4", "claude-opus-4-7", "gpt-5.3-codex-spark"} {
		require.False(t, codexSourceKeyAdmitted(c, fresh(), subject, declared), declared)
	}
	for _, tc := range []struct {
		name   string
		change func(k *service.APIKey)
	}{
		{"user mismatch", func(k *service.APIKey) { k.User.ID++ }},
		{"key owner mismatch", func(k *service.APIKey) { k.UserID++ }},
		{"user disabled", func(k *service.APIKey) { k.User.Status = "inactive" }},
		{"key disabled", func(k *service.APIKey) { k.Status = "inactive" }},
		{"quota", func(k *service.APIKey) { k.Quota, k.QuotaUsed = 1, 1 }},
		{"expired", func(k *service.APIKey) { expired := time.Now().Add(-time.Hour); k.ExpiresAt = &expired }},
		{"concurrency changed", func(k *service.APIKey) { k.User.Concurrency++ }},
		{"group changed", func(k *service.APIKey) { id := k.Group.ID + 1; k.GroupID = &id }},
		{"group disabled", func(k *service.APIKey) { k.Group.Status = "inactive" }},
		{"composite", func(k *service.APIKey) { k.Group.Platform = service.PlatformComposite }},
		{"routing", func(k *service.APIKey) { k.Group.ModelRoutingEnabled = true }},
		{"forced tier", func(k *service.APIKey) { k.Group.ForceOpenAIUltrafast = true }},
		{"model denied", func(k *service.APIKey) {
			k.Group.ModelAllowlist = service.GroupModelAllowlist{Enabled: true, Models: []string{"gpt-5.4-mini"}}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			k := fresh()
			tc.change(k)
			require.False(t, codexSourceKeyAdmitted(c, k, subject, model))
		})
	}
}
