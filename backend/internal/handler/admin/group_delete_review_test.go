//go:build unit

package admin

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/pkg/adminaccess"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestGroupDeleteImpactAPIRejectsLegacyStaleAndCrossGroup(t *testing.T) {
	router, svc := setupAdminRouter()
	router.GET("/api/v1/admin/groups/:id/delete-impact", NewGroupHandler(svc, nil, nil).GetDeleteImpact)
	svc.deleteImpact = &service.GroupDeleteImpact{GroupID: 37, GroupName: "synthetic", UserCount: 3, KeyCount: 4, ActiveSubscriptionCount: 1, ImpactToken: "expected"}
	route := "/api/v1/admin/groups/37"
	preview := httptest.NewRecorder()
	router.ServeHTTP(preview, httptest.NewRequest(http.MethodGet, route+"/delete-impact", nil))
	require.Equal(t, http.StatusOK, preview.Code)
	require.Equal(t, "no-store", preview.Header().Get("Cache-Control"))
	require.Equal(t, "expected", gjson.Get(preview.Body.String(), "data.impact_token").String())
	request := func(body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodDelete, route, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		router.ServeHTTP(rec, req)
		return rec
	}
	for _, input := range []string{"", `{}`, `{"confirm":true}`, `{"confirm":false,"group_id":37,"impact_token":"expected"}`, `{"confirm":true,"group_id":38,"impact_token":"expected"}`, `{"confirm":true,"group_id":37,"impact_token":"obsolete"}`} {
		rec := request(input)
		require.Equal(t, http.StatusConflict, rec.Code, input)
		require.EqualValues(t, 3, gjson.Get(rec.Body.String(), "data.user_count").Int())
		require.EqualValues(t, 4, gjson.Get(rec.Body.String(), "data.key_count").Int())
		require.EqualValues(t, 1, gjson.Get(rec.Body.String(), "data.active_subscription_count").Int())
	}
	for _, input := range []string{"{", "null", "{} {} ", `{"force":true}`, `{"confirm":false,"confirm":true}`, `{"Confirm":true}`, strings.Repeat("x", 2049)} {
		require.Equal(t, http.StatusBadRequest, request(input).Code)
	}
	require.Empty(t, svc.deletedGroupIDs)
	rec := request(`{"confirm":true,"group_id":37,"impact_token":"expected"}`)
	require.Equal(t, http.StatusOK, rec.Code)
	require.EqualValues(t, 4, gjson.Get(rec.Body.String(), "data.impact.key_count").Int())
	require.Equal(t, []int64{37}, svc.deletedGroupIDs)
	readOnly := adminaccess.Policy{GlobalPermissions: []string{"groups.read"}}
	require.False(t, adminaccess.RouteAllowed(readOnly, http.MethodDelete, "/api/v1/admin/groups/:id"))
	require.False(t, adminaccess.RouteAllowed(readOnly, http.MethodGet, "/api/v1/admin/groups/:id/delete-impact"))
}
