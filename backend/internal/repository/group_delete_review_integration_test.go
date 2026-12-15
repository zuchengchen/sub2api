//go:build integration

package repository

import (
	"context"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/handler"
	"github.com/Wei-Shaw/sub2api/internal/handler/admin"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestGroupDeleteAndKeyRecoveryAPIWithPostgresRedis(t *testing.T) {
	ctx := t.Context()
	tx := testEntTx(t)
	client := tx.Client()
	users := newUserRepositoryWithSQL(client, tx)
	groups := newGroupRepositoryWithSQL(client, tx)
	keys := newAPIKeyRepositoryWithSQL(client, tx)
	subs := NewUserSubscriptionRepository(client)
	user := mustCreateUser(t, client, &service.User{})
	subscriber := mustCreateUser(t, client, &service.User{})
	mustCreateUser(t, client, &service.User{Role: service.RoleAdmin})
	group := mustCreateGroup(t, client, &service.Group{Name: "review-target", RateMultiplier: 1, SubscriptionType: service.SubscriptionTypeSubscription})
	dest := mustCreateGroup(t, client, &service.Group{Name: "recovery", RateMultiplier: 2})
	forbidden := mustCreateGroup(t, client, &service.Group{Name: "exclusive", RateMultiplier: 1, IsExclusive: true})
	empty := mustCreateGroup(t, client, &service.Group{Name: "empty"})
	cfg := &config.Config{APIKeyAuth: config.APIKeyAuthCacheConfig{L2TTLSeconds: 60, Singleflight: true}}
	cache := NewAPIKeyCache(testRedis(t))
	svc := service.NewAPIKeyService(keys, users, groups, subs, nil, cache, cfg)
	adminSvc := service.NewAdminService(cfg, users, groups, nil, nil, keys, nil, nil, nil, nil, nil, nil, svc, client, nil, nil, subs, nil, nil, nil, nil, nil, nil, nil, nil, nil)
	settings := NewSettingRepository(client)
	require.NoError(t, settings.Set(ctx, service.SettingKeyAdminAPIKey, "synthetic"))
	auth := middleware.NewAdminAuthMiddleware(nil, service.NewUserService(users, settings, svc, nil), service.NewSettingService(settings, cfg), nil)
	router := gin.New()
	api := router.Group("/admin/groups", gin.HandlerFunc(auth))
	h := admin.NewGroupHandler(adminSvc, nil, nil)
	api.GET("/:id/delete-impact", h.GetDeleteImpact)
	api.DELETE("/:id", h.Delete)
	actor := user.ID
	router.PUT("/keys/:id", func(c *gin.Context) {
		c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: actor})
	}, handler.NewAPIKeyHandler(svc).Update)
	request := func(method, path, body string, authorized bool, status int) gjson.Result {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		if authorized {
			req.Header.Set("X-API-Key", "synthetic")
		}
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		require.Equal(t, status, rec.Code, "%s %s %s", method, path, gjson.Get(rec.Body.String(), "reason").String())
		return gjson.Get(rec.Body.String(), "data")
	}

	key := &service.APIKey{UserID: user.ID, GroupID: &group.ID, Key: "synthetic-recovery", Name: "test", Status: service.StatusActive, Concurrency: 2, Quota: 11, QuotaUsed: 7, RateLimit5h: 4, IPWhitelist: []string{"127.0.0.1"}}
	require.NoError(t, keys.Create(ctx, key))
	disabled := &service.APIKey{UserID: user.ID, GroupID: &group.ID, Key: "synthetic-disabled", Name: "test", Status: "disabled"}
	require.NoError(t, keys.Create(ctx, disabled))
	require.NoError(t, subs.Create(ctx, &service.UserSubscription{UserID: user.ID, GroupID: group.ID, ExpiresAt: time.Now().Add(-time.Hour)}))
	require.NoError(t, subs.Create(ctx, &service.UserSubscription{UserID: subscriber.ID, GroupID: group.ID, ExpiresAt: time.Now().Add(time.Hour)}))
	path := fmt.Sprintf("/admin/groups/%d", group.ID)
	request("GET", path+"/delete-impact", "", false, 401)
	request("DELETE", path, "", false, 401)
	request("DELETE", fmt.Sprintf("/admin/groups/%d", empty.ID), "", true, 200)
	preview := func() string {
		t.Helper()
		impact := request("GET", path+"/delete-impact", "", true, 200)
		require.EqualValues(t, 2, impact.Get("user_count").Int())
		require.EqualValues(t, 2, impact.Get("key_count").Int())
		require.EqualValues(t, 1, impact.Get("active_subscription_count").Int())
		require.NotContains(t, impact.Raw, key.Key)
		return fmt.Sprintf(`{"confirm":true,"group_id":%d,"impact_token":%q}`, group.ID, impact.Get("impact_token").String())
	}
	confirm := preview()
	require.EqualValues(t, 2, request("DELETE", path, "", true, 409).Get("key_count").Int())
	request("DELETE", fmt.Sprintf("/admin/groups/%d", dest.ID), confirm, true, 409)
	disabled.GroupID = &dest.ID
	require.NoError(t, keys.Update(ctx, disabled, service.APIKeyUpdateFields{GroupID: true}))
	require.NoError(t, keys.Create(ctx, &service.APIKey{UserID: user.ID, GroupID: &group.ID, Key: "synthetic-replacement", Name: "test", Status: "disabled"}))
	request("DELETE", path, confirm, true, 409)
	latest := preview()
	require.NotEqual(t, confirm, latest)
	cached := func() *service.APIKey {
		t.Helper()
		got, err := svc.GetByKey(ctx, key.Key)
		require.NoError(t, err)
		return got
	}
	require.Equal(t, group.ID, cached().Group.ID)
	require.Equal(t, group.ID, cached().Group.ID)
	require.EqualValues(t, 1, svc.AuthLookupMetrics().Total)
	request("DELETE", path, latest, true, 200)
	invalid := cached()
	require.Equal(t, group.ID, *invalid.GroupID)
	require.Nil(t, invalid.Group)
	require.EqualValues(t, 2, svc.AuthLookupMetrics().Total)
	route := fmt.Sprintf("/keys/%d", key.ID)
	body := func(target int64) string {
		return fmt.Sprintf(`{"from_group_id":%d,"confirm_rebind":true,"group_id":%d}`, group.ID, target)
	}
	request("PUT", route, fmt.Sprintf(`{"group_id":%d}`, dest.ID), false, 409)
	actor = subscriber.ID
	request("PUT", route, body(dest.ID), false, 403)
	actor = user.ID
	request("PUT", route, body(forbidden.ID), false, 403)
	request("PUT", route, body(dest.ID), false, 200)
	request("PUT", route, body(dest.ID), false, 409)
	require.Equal(t, dest.ID, cached().Group.ID)
	require.Equal(t, dest.ID, cached().Group.ID)
	require.EqualValues(t, 3, svc.AuthLookupMetrics().Total)
	saved, err := keys.GetByID(ctx, key.ID)
	require.NoError(t, err)
	require.Equal(t, key.Key, saved.Key)
	require.Equal(t, key.Quota, saved.Quota)
	require.Equal(t, key.QuotaUsed, saved.QuotaUsed)
	require.Equal(t, key.RateLimit5h, saved.RateLimit5h)
	require.Equal(t, key.Concurrency, saved.Concurrency)
	require.Equal(t, key.IPWhitelist, saved.IPWhitelist)
	require.Equal(t, key.Status, saved.Status)
}

func TestGroupDeleteSerializesWithKeyMovesAndNewSubscriptions(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	user := mustCreateUser(t, integrationEntClient, &service.User{})
	group := mustCreateGroup(t, integrationEntClient, &service.Group{Name: "delete-lock-review", SubscriptionType: service.SubscriptionTypeSubscription})
	t.Cleanup(func() {
		for _, stmt := range []string{"DELETE FROM api_keys WHERE user_id=$1", "DELETE FROM user_subscriptions WHERE user_id=$1", "DELETE FROM users WHERE id=$1"} {
			_, err := integrationDB.ExecContext(context.Background(), stmt, user.ID)
			require.NoError(t, err)
		}
		_, err := integrationDB.ExecContext(context.Background(), "DELETE FROM groups WHERE id=$1", group.ID)
		require.NoError(t, err)
	})
	groups := newGroupRepositoryWithSQL(integrationEntClient, integrationDB)
	keys := newAPIKeyRepositoryWithSQL(integrationEntClient, integrationDB)
	key := &service.APIKey{UserID: user.ID, Key: "synthetic-race", Name: "test", Status: service.StatusActive}
	require.NoError(t, keys.Create(ctx, key))
	before, err := groups.GroupDeleteImpact(ctx, group.ID)
	require.NoError(t, err)
	waitForLock := func(prefix string, n int) {
		t.Helper()
		require.Eventually(t, func() bool {
			var waiting int
			err := scanSingleRow(ctx, integrationDB, `SELECT count(*) FROM pg_stat_activity WHERE query LIKE $1 AND wait_event_type='Lock'`, []any{prefix + "%"}, &waiting)
			return err == nil && waiting >= n
		}, 5*time.Second, 10*time.Millisecond)
	}
	// The uncommitted subscription wins. Deletion must refresh the snapshot after waiting.
	addTx, err := integrationEntClient.Tx(ctx)
	require.NoError(t, err)
	defer func() { _ = addTx.Rollback() }()
	sub := &service.UserSubscription{UserID: user.ID, GroupID: group.ID, ExpiresAt: time.Now().Add(time.Hour)}
	require.NoError(t, NewUserSubscriptionRepository(addTx.Client()).Create(ctx, sub))
	done := make(chan error, 2)
	go func() {
		_, err := groups.DeleteCascadeReviewed(ctx, group.ID, false, &service.GroupDeleteConfirmation{Confirm: true, GroupID: group.ID, ImpactToken: before.ImpactToken})
		done <- err
	}()
	waitForLock("SELECT id, subscription_type, platform FROM groups", 1)
	require.NoError(t, addTx.Commit())
	require.ErrorIs(t, <-done, service.ErrGroupDeleteImpactChanged)
	_, err = groups.DeleteCascade(ctx, group.ID)
	require.ErrorIs(t, err, service.ErrGroupDeleteConfirmationRequired)
	impact, err := groups.GroupDeleteImpact(ctx, group.ID)
	require.NoError(t, err)
	require.Equal(t, 1, impact.ActiveSubscriptionCount)
	// The deletion wins. Neither the key move nor new subscription may bind the deleted group.
	delTx, err := integrationEntClient.Tx(ctx)
	require.NoError(t, err)
	defer func() { _ = delTx.Rollback() }()
	_, err = newGroupRepositoryWithSQL(delTx.Client(), delTx).DeleteCascadeReviewed(ctx, group.ID, false, &service.GroupDeleteConfirmation{Confirm: true, GroupID: group.ID, ImpactToken: impact.ImpactToken})
	require.NoError(t, err)
	key.GroupID = &group.ID
	go func() { done <- keys.Update(ctx, key, service.APIKeyUpdateFields{GroupID: true}) }()
	go func() {
		done <- NewUserSubscriptionRepository(integrationEntClient).Create(ctx, &service.UserSubscription{UserID: user.ID, GroupID: group.ID, ExpiresAt: time.Now().Add(time.Hour)})
	}()
	waitForLock("/* account_group_live_group_lock */", 2)
	require.NoError(t, delTx.Commit())
	require.ErrorIs(t, <-done, service.ErrGroupNotFound)
	require.ErrorIs(t, <-done, service.ErrGroupNotFound)
	saved, err := keys.GetByID(ctx, key.ID)
	require.NoError(t, err)
	require.Nil(t, saved.GroupID)
}
