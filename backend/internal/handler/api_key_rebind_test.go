//go:build unit

package handler

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestAPIKeyRebindPreviewAppliesPermissionsCatalogAndRates(t *testing.T) {
	h := newGatewayModelsHandlerForTest(&gatewayModelsAccountRepoStub{byGroup: map[int64][]service.Account{
		7: {{ID: 91, Platform: service.PlatformAnthropic, Type: service.AccountTypeAPIKey, Credentials: map[string]any{
			"model_mapping": map[string]any{"allowed": "internal-only", "gpt-5.6-luna": "internal-only", "hidden": "internal-only"},
		}}},
	}})
	original := int64(3)
	rate := 0.1
	keys := &dailyUsageAPIKeyRepoStub{keys: map[int64]*service.APIKey{2: {UserID: 1, ID: 2, Key: "source-secret", GroupID: &original}}}
	user := &service.User{ID: 1, Status: service.StatusActive}
	group := &service.Group{ID: 7, Status: service.StatusActive, Platform: service.PlatformAnthropic, RateMultiplier: 2,
		ModelAllowlist: service.GroupModelAllowlist{Enabled: true, Models: []string{"allowed", "gpt-5.6-luna"}}}
	groups := &multiGroupStubRepo{byID: map[int64]*service.Group{7: group}}
	h.apiKeyService = service.NewAPIKeyService(keys, &userHandlerRepoStub{user: user}, groups, nil, unifiedPlazaRateRepo{rate: &rate}, nil, nil)
	request := func(userID int64, want int) gjson.Result {
		t.Helper()
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodGet, "/keys/2/rebind-options/7", nil)
		c.Params = gin.Params{{Key: "id", Value: "2"}, {Key: "group_id", Value: "7"}}
		if userID != 0 {
			c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: userID})
		}
		h.KeyRebindOption(c)
		require.Equal(t, want, rec.Code)
		if want == http.StatusOK {
			require.Equal(t, "no-store", rec.Header().Get("Cache-Control"))
		}
		for _, secret := range []string{"source-secret", "internal-only", "hidden", "model_mapping", "account_id"} {
			require.NotContains(t, rec.Body.String(), secret)
		}
		return gjson.Get(rec.Body.String(), "data")
	}
	request(0, 401)
	request(2, 404)
	group.IsExclusive = true
	request(1, 403)
	user.AllowedGroups = []int64{7}
	user.Status = service.StatusDisabled
	request(1, 403)
	user.Status = service.StatusActive
	data := request(1, 200)
	require.EqualValues(t, 3, data.Get("from_group_id").Int())
	require.EqualValues(t, 7, data.Get("group.id").Int())
	require.Equal(t, rate, data.Get("user_rate_multiplier").Float())
	require.Equal(t, 2.0, data.Get("group.rate_multiplier").Float())
	require.JSONEq(t, `["allowed","gpt-5.6-luna"]`, data.Get("models").Raw)
	require.JSONEq(t, `{"gpt-5.6-luna":0.2}`, data.Get("model_rate_overrides").Raw)
}
