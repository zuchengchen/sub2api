//go:build integration

package siwc

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	dbent "github.com/Wei-Shaw/sub2api/ent"
	_ "github.com/Wei-Shaw/sub2api/ent/runtime"
	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/handler/admin"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/Wei-Shaw/sub2api/internal/repository"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/Wei-Shaw/sub2api/migrations"
	"github.com/gin-gonic/gin"
	_ "github.com/lib/pq"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
	tcredis "github.com/testcontainers/testcontainers-go/modules/redis"
)

func TestSIWCStorageAndRefreshIntegration(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute)
	defer cancel()
	pg, err := tcpostgres.Run(ctx, "postgres:18.1-alpine3.23",
		tcpostgres.WithDatabase("siwc"), tcpostgres.WithUsername("postgres"),
		tcpostgres.WithPassword("postgres"), tcpostgres.BasicWaitStrategies())
	require.NoError(t, err)
	t.Cleanup(func() { _ = pg.Terminate(context.Background()) })
	dsn, err := pg.ConnectionString(ctx, "sslmode=disable")
	require.NoError(t, err)
	db, err := sql.Open("postgres", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	t.Run("fresh migration", func(t *testing.T) {
		require.NoError(t, repository.ApplyMigrations(ctx, db))
		var exists bool
		require.NoError(t, db.QueryRowContext(ctx, "SELECT to_regclass('openai_siwc_grants') IS NOT NULL").Scan(&exists))
		require.True(t, exists)
	})

	_, err = db.ExecContext(ctx, "CREATE DATABASE siwc_upgrade")
	require.NoError(t, err)
	upgradeDB, err := sql.Open("postgres", strings.Replace(dsn, "/siwc?", "/siwc_upgrade?", 1))
	require.NoError(t, err)
	t.Cleanup(func() { _ = upgradeDB.Close() })
	require.NotEqual(t, dsn, strings.Replace(dsn, "/siwc?", "/siwc_upgrade?", 1))

	setupBeforeMigration, err := migrations.FS.ReadFile("001_init.sql")
	require.NoError(t, err)
	_, err = upgradeDB.ExecContext(ctx, string(setupBeforeMigration))
	require.NoError(t, err)
	var ownerID, accountID int64
	require.NoError(t, upgradeDB.QueryRowContext(ctx, `
		INSERT INTO users (email, password_hash, role) VALUES ('operator@example.test','test-hash','admin') RETURNING id`).Scan(&ownerID))
	const legacyCredentials = `{"email":"siwc@example.test","access_token":"codex-canary","chatgpt_account_id":"workspace"}`
	require.NoError(t, upgradeDB.QueryRowContext(ctx, `
		INSERT INTO accounts (name, platform, type, credentials) VALUES ('oauth', 'openai', 'oauth', $1) RETURNING id`, legacyCredentials).Scan(&accountID))

	t.Run("existing OAuth account migration", func(t *testing.T) {
		require.NoError(t, repository.ApplyMigrations(ctx, upgradeDB))
		var actual string
		require.NoError(t, upgradeDB.QueryRowContext(ctx, "SELECT credentials FROM accounts WHERE id=$1", accountID).Scan(&actual))
		require.JSONEq(t, legacyCredentials, actual)
	})

	cache, err := tcredis.Run(ctx, "redis:8.4-alpine")
	require.NoError(t, err)
	t.Cleanup(func() { _ = cache.Terminate(context.Background()) })
	cacheURL, err := cache.ConnectionString(ctx)
	require.NoError(t, err)
	opts, err := redis.ParseURL(cacheURL)
	require.NoError(t, err)
	sessions := redis.NewClient(opts)
	t.Cleanup(func() { _ = sessions.Close() })
	encryptor, err := repository.NewAESEncryptor(&config.Config{
		Totp: config.TotpConfig{EncryptionKey: strings.Repeat("ab", 32)},
	})
	require.NoError(t, err)
	storage := &store{db: upgradeDB, sessions: sessions, encryptor: encryptor}
	account := &service.Account{
		ID: accountID, Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth, Concurrency: 4,
		Credentials: map[string]any{"email": "siwc@example.test", "chatgpt_account_id": "workspace"},
	}
	identity := identityOf(account)
	row, err := storage.read(ctx, ownerID, accountID)
	require.NoError(t, err)
	require.Equal(t, protocolCodex, row.protocol)
	require.False(t, row.grant.bound(identity))
	row, err = storage.update(ctx, ownerID, accountID, identity, func(row *grantRow) error {
		row.grant = storedGrant{Identity: identity, Grant: Grant{
			AccessToken: "siwc-access-canary", RefreshToken: "siwc-refresh-canary",
			Subject: "subject", Email: identity.Email, ClientID: "issued", HostID: row.hostID,
			ExpiresAt: time.Now().Add(-time.Minute),
		}}
		return nil
	})
	require.NoError(t, err)
	require.Equal(t, protocolCodex, row.protocol, "binding must not automatically select SIWC")
	require.True(t, row.grant.bound(identity))

	t.Run("encrypted and separate from legacy credentials", func(t *testing.T) {
		var blob, legacy string
		require.NoError(t, upgradeDB.QueryRowContext(ctx,
			"SELECT grant_encrypted FROM openai_siwc_grants WHERE account_id=$1", accountID).Scan(&blob))
		require.NotEmpty(t, blob)
		require.NotContains(t, blob, "siwc-access-canary")
		require.NotContains(t, blob, "siwc-refresh-canary")
		require.NoError(t, upgradeDB.QueryRowContext(ctx, "SELECT credentials FROM accounts WHERE id=$1", accountID).Scan(&legacy))
		require.JSONEq(t, legacyCredentials, legacy)
	})

	t.Run("authorization consumption across processes", func(t *testing.T) {
		session, err := GenerateSession("", row.hostID)
		require.NoError(t, err)
		pending := pendingAuthorization{Session: session, Identity: identity, Revision: row.revision}
		require.NoError(t, storage.saveAuthorization(ctx, ownerID, accountID, pending))
		redisKey := authorizationKey(ownerID, accountID, session.State)
		blob, err := sessions.Get(ctx, redisKey).Result()
		require.NoError(t, err)
		require.NotContains(t, blob, session.Verifier)
		callback := RedirectURI + "?state=" + session.State + "&code=authorization-canary"
		_, err = storage.takeAuthorization(ctx, ownerID+1, accountID, callback)
		require.ErrorIs(t, err, ErrInvalidCallback)
		var consumed atomic.Int32
		var attempts sync.WaitGroup
		for range 6 {
			attempts.Go(func() {
				got, err := storage.takeAuthorization(ctx, ownerID, accountID, callback)
				if err == nil {
					if got != pending {
						t.Error("decrypted session did not match created session")
					}
					consumed.Add(1)
				} else if err != ErrInvalidCallback {
					t.Error("unexpected authorization consumption error")
				}
			})
		}
		attempts.Wait()
		require.Equal(t, int32(1), consumed.Load())

		expired, err := GenerateSession("", row.hostID)
		require.NoError(t, err)
		require.NoError(t, storage.saveAuthorization(ctx, ownerID, accountID, pendingAuthorization{Session: expired}))
		require.NoError(t, sessions.PExpireAt(ctx, authorizationKey(ownerID, accountID, expired.State), time.Now().Add(-time.Second)).Err())
		_, err = storage.takeAuthorization(ctx, ownerID, accountID, RedirectURI+"?state="+expired.State+"&code=expired")
		require.ErrorIs(t, err, ErrInvalidCallback)
	})

	t.Run("rolling refresh and official sender", func(t *testing.T) {
		_, err := storage.update(ctx, ownerID, accountID, identity, func(row *grantRow) error {
			row.protocol = protocolSIWC
			row.proxyIDs = []int64{1}
			return nil
		})
		require.NoError(t, err)
		auth := &integrationAuth{}
		upstream := &integrationUpstream{t: t, accountID: accountID}
		handler := &Handler{
			ownerID: ownerID, store: storage, auth: auth, upstream: upstream,
			proxies: siwcProxyReader{{ID: 1, Protocol: "http", Host: "proxy.test", Port: 8080, Status: service.StatusActive}},
		}
		var calls sync.WaitGroup
		for range 8 {
			calls.Go(func() {
				resp, err := handler.send(ctx, account, []byte(`{"model":"gpt-6.3-astra","store":false,"stream":true}`))
				if err != nil || resp == nil {
					t.Error("SIWC inference request failed")
					return
				}
				_ = resp.Body.Close()
			})
		}
		calls.Wait()
		require.Equal(t, int32(1), auth.refreshes.Load())
		require.Equal(t, int32(8), upstream.calls.Load())
		latest, err := storage.read(ctx, ownerID, accountID)
		require.NoError(t, err)
		require.Equal(t, "rotated-refresh", latest.grant.Grant.RefreshToken)
	})

	t.Run("switch back uses the original Codex credential", func(t *testing.T) {
		gin.SetMode(gin.TestMode)
		entClient := dbent.NewClient(dbent.Driver(entsql.OpenDB(dialect.Postgres, upgradeDB)))
		accounts := repository.NewAccountRepository(entClient, upgradeDB, nil)
		original, err := accounts.GetByID(ctx, accountID)
		require.NoError(t, err)
		require.Equal(t, "codex-canary", original.GetOpenAIAccessToken())
		upstream := &switchBackCodexUpstream{t: t, accountID: accountID}
		siwcUpstream := &tiboProbeUpstream{t: t, accountID: accountID}
		accountTest := service.NewAccountTestService(accounts, nil, nil, upstream, nil, nil)
		existingAdmin := admin.NewAccountHandler(nil, nil, nil, nil, nil, nil, accountTest, nil, nil, nil, nil, nil)
		handler := &Handler{
			ownerID: ownerID, store: storage, accounts: accounts, upstream: siwcUpstream,
			concurrency: service.NewConcurrencyService(repository.NewConcurrencyCache(sessions, 5, 60)),
			proxies:     siwcProxyReader{{ID: 1, Protocol: "http", Host: "proxy.test", Port: 8080, Status: service.StatusActive}},
		}
		ownerAuth := func(c *gin.Context) {
			c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: ownerID})
			c.Set("auth_method", "jwt")
			c.Next()
		}
		router := gin.New()
		adminRoutes := router.Group("/api/v1/admin", ownerAuth)
		handler.Register(adminRoutes)
		adminRoutes.POST("/accounts/:id/test", existingAdmin.Test)
		router.POST("/v1/responses", append(handler.GatewayMiddlewares(ownerAuth, func(c *gin.Context) { c.Next() }),
			func(c *gin.Context) { c.Status(http.StatusAccepted) })...)

		call := func(method, path, body string, private bool) *httptest.ResponseRecorder {
			req := httptest.NewRequestWithContext(ctx, method, "http://127.0.0.1"+path, strings.NewReader(body))
			req.RemoteAddr = "127.0.0.1:1234"
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-Admin-UI-Request", "1")
			if private {
				req.Header.Set(privateAccountHeader, strconv.FormatInt(accountID, 10))
			}
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			return rec
		}
		status := func(rec *httptest.ResponseRecorder) accountStatus {
			t.Helper()
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			var envelope struct{ Data accountStatus }
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &envelope))
			return envelope.Data
		}
		accountPath := fmt.Sprintf("/api/v1/admin/accounts/%d", accountID)
		siwcPath := accountPath + "/siwc"
		require.Equal(t, accountStatus{Enabled: true, Bound: true, Protocol: protocolSIWC, ProxyIDs: []int64{1}},
			status(call(http.MethodGet, siwcPath, "", false)))
		probe := call(http.MethodPost, siwcPath+"/test", "", false)
		require.Equal(t, http.StatusOK, probe.Code, probe.Body.String())
		require.Equal(t, "req_siwc_test", probe.Header().Get("X-Request-Id"))
		require.Contains(t, probe.Body.String(), `"type":"response.completed"`)
		require.Contains(t, probe.Body.String(), `"text":"True"`)
		require.Equal(t, 1, siwcUpstream.calls)
		want := accountStatus{Enabled: true, Bound: true, Protocol: protocolCodex, ProxyIDs: []int64{1}}
		require.Equal(t, want, status(call(http.MethodPut, siwcPath, `{"protocol":"codex","proxy_ids":[1]}`, false)))
		require.Equal(t, want, status(call(http.MethodGet, siwcPath, "", false)))
		persisted, err := storage.read(ctx, ownerID, accountID)
		require.NoError(t, err)
		require.Equal(t, protocolCodex, persisted.protocol)
		require.Equal(t, "rotated-refresh", persisted.grant.Grant.RefreshToken)
		private := call(http.MethodPost, "/v1/responses", `{"model":"gpt-6.3-astra","input":"fixture"}`, true)
		require.Equal(t, http.StatusConflict, private.Code)
		require.Contains(t, private.Body.String(), `"code":"siwc_protocol_not_selected"`)
		require.Equal(t, 1, siwcUpstream.calls)
		require.Zero(t, upstream.calls)
		codex := call(http.MethodPost, accountPath+"/test", `{"model_id":"gpt-6.3-astra"}`, false)
		require.Equal(t, http.StatusOK, codex.Code)
		require.Contains(t, codex.Body.String(), `"type":"test_complete","success":true`)
		require.Equal(t, 1, upstream.calls)
		var legacy string
		require.NoError(t, upgradeDB.QueryRowContext(ctx, "SELECT credentials FROM accounts WHERE id=$1", accountID).Scan(&legacy))
		require.JSONEq(t, legacyCredentials, legacy)
	})
	t.Run("commit rotation after client disconnect", func(t *testing.T) {
		_, err := storage.update(ctx, ownerID, accountID, identity, func(row *grantRow) error {
			row.protocol = protocolSIWC
			row.grant.Grant.ExpiresAt = time.Now().Add(-time.Minute)
			return nil
		})
		require.NoError(t, err)
		requestCtx, disconnect := context.WithCancel(ctx)
		defer disconnect()
		auth := &disconnectingAuth{disconnect: disconnect}
		handler := &Handler{ownerID: ownerID, store: storage, auth: auth}
		latest, err := handler.accessGrant(requestCtx, account, identity, []int64{1}, "http://proxy.test:8080")
		require.NoError(t, err)
		require.ErrorIs(t, requestCtx.Err(), context.Canceled)
		require.Equal(t, "post-disconnect-refresh", latest.grant.Grant.RefreshToken)
		committed, err := storage.read(ctx, ownerID, accountID)
		require.NoError(t, err)
		require.Equal(t, "post-disconnect-refresh", committed.grant.Grant.RefreshToken)
	})
	t.Run("eligibility denial retains authorization", func(t *testing.T) {
		_, err := storage.update(ctx, ownerID, accountID, identity, func(row *grantRow) error {
			row.grant.Grant.ExpiresAt = time.Now().Add(-time.Minute)
			return nil
		})
		require.NoError(t, err)
		upstream := &integrationUpstream{t: t, accountID: accountID}
		handler := &Handler{
			ownerID: ownerID, store: storage, auth: ineligibleAuth{}, upstream: upstream,
			proxies: siwcProxyReader{{ID: 1, Protocol: "http", Host: "proxy.test", Port: 8080, Status: service.StatusActive}},
		}
		_, err = handler.send(ctx, account, nil)
		var failure gatewayError
		require.ErrorAs(t, err, &failure)
		require.Equal(t, http.StatusForbidden, failure.status)
		require.Equal(t, accountIneligibleCode, failure.code)
		require.Zero(t, upstream.calls.Load())
		current, err := storage.read(ctx, ownerID, accountID)
		require.NoError(t, err)
		require.Equal(t, protocolSIWC, current.protocol)
		require.Equal(t, "post-disconnect-refresh", current.grant.Grant.RefreshToken)
	})

	t.Run("revocation wins over a concurrent save", func(t *testing.T) {
		gin.SetMode(gin.TestMode)
		entClient := dbent.NewClient(dbent.Driver(entsql.OpenDB(dialect.Postgres, upgradeDB)))
		accounts := repository.NewAccountRepository(entClient, upgradeDB, nil)
		enteredRevoke := make(chan struct{})
		allowRevoke := make(chan struct{})
		release := sync.OnceFunc(func() { close(allowRevoke) })
		defer release()
		handler := &Handler{
			ownerID:  ownerID,
			store:    storage,
			accounts: accounts,
			auth:     blockingRevokeAuth{entered: enteredRevoke, release: allowRevoke},
			proxies: siwcProxyReader{
				{ID: 1, Protocol: "http", Host: "first.test", Port: 8080, Status: service.StatusActive},
				{ID: 2, Protocol: "http", Host: "second.test", Port: 8080, Status: service.StatusActive},
			},
		}
		router := gin.New()
		adminRoutes := router.Group("/api/v1/admin", func(c *gin.Context) {
			c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: ownerID})
			c.Set("auth_method", "jwt")
			c.Next()
		})
		handler.Register(adminRoutes)
		settingsURL := fmt.Sprintf("http://127.0.0.1/api/v1/admin/accounts/%d/siwc", accountID)
		call := func(method, body string) *httptest.ResponseRecorder {
			req := httptest.NewRequestWithContext(ctx, method, settingsURL, strings.NewReader(body))
			req.RemoteAddr = "127.0.0.1:1234"
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			return rec
		}
		status := func(rec *httptest.ResponseRecorder) accountStatus {
			t.Helper()
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			var envelope struct{ Data accountStatus }
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &envelope))
			return envelope.Data
		}
		await := func(result <-chan *httptest.ResponseRecorder) *httptest.ResponseRecorder {
			t.Helper()
			select {
			case rec := <-result:
				return rec
			case <-ctx.Done():
				t.Fatal("SIWC settings request did not finish")
				return nil
			}
		}

		// Exercise the same endpoints the editor uses to save and reopen.
		require.Equal(t, protocolCodex, status(call(http.MethodPut, `{"protocol":"codex","proxy_ids":[1]}`)).Protocol)
		boundSIWC := accountStatus{Enabled: true, Bound: true, Protocol: protocolSIWC, ProxyIDs: []int64{1}}
		require.Equal(t, boundSIWC, status(call(http.MethodPut, `{"protocol":"siwc","proxy_ids":[1]}`)))
		require.Equal(t, boundSIWC, status(call(http.MethodGet, "")))

		revoked := make(chan *httptest.ResponseRecorder, 1)
		go func() { revoked <- call(http.MethodDelete, "") }()
		select {
		case <-enteredRevoke:
			// The real revoke handler calls the mock with the grant row locked.
		case rec := <-revoked:
			t.Fatalf("revoke finished before taking the grant lock: HTTP %d, %s", rec.Code, rec.Body.String())
		case <-time.After(10 * time.Second):
			t.Fatal("revoke did not lock the SIWC grant")
		}

		const enableWithDifferentProxy = `{"protocol":"siwc","proxy_ids":[2]}`
		saved := make(chan *httptest.ResponseRecorder, 1)
		go func() { saved <- call(http.MethodPut, enableWithDifferentProxy) }()
		// Prove the PUT is waiting on a PostgreSQL lock before allowing DELETE to commit.
		require.EventuallyWithT(t, func(collect *assert.CollectT) {
			var waiting bool
			require.NoError(collect, upgradeDB.QueryRowContext(ctx, `
				SELECT EXISTS (
					SELECT 1 FROM pg_stat_activity
					WHERE datname = current_database()
					  AND wait_event_type = 'Lock'
					  AND cardinality(pg_blocking_pids(pid)) > 0
					  AND query LIKE '%openai_siwc_grants%'
				)`).Scan(&waiting))
			assert.True(collect, waiting, "settings PUT must wait for the revoke transaction")
		}, 10*time.Second, 20*time.Millisecond)
		release()

		revokeStatus := status(await(revoked))
		require.NotNil(t, revokeStatus.RemoteRevocationConfirmed)
		require.True(t, *revokeStatus.RemoteRevocationConfirmed)
		finalStatus := accountStatus{Enabled: true, Bound: false, Protocol: protocolCodex, ProxyIDs: []int64{1}}
		revokeStatus.RemoteRevocationConfirmed = nil
		require.Equal(t, finalStatus, revokeStatus)

		failed := await(saved)
		require.Equal(t, http.StatusConflict, failed.Code, failed.Body.String())
		require.Contains(t, failed.Body.String(), errGrantRequired.Error())
		require.Equal(t, finalStatus, status(call(http.MethodGet, "")))
		retry := call(http.MethodPut, enableWithDifferentProxy)
		require.Equal(t, http.StatusConflict, retry.Code, retry.Body.String())
		require.Contains(t, retry.Body.String(), errGrantRequired.Error())
		require.Equal(t, finalStatus, status(call(http.MethodGet, "")))

		persisted, err := storage.read(ctx, ownerID, accountID)
		require.NoError(t, err)
		require.Equal(t, protocolCodex, persisted.protocol)
		require.Equal(t, []int64{1}, persisted.proxyIDs)
		require.Empty(t, persisted.grant.Grant.AccessToken)
		require.Empty(t, persisted.grant.Grant.RefreshToken)
	})

	t.Run("soft delete clears the associated grant", func(t *testing.T) {
		_, err := upgradeDB.ExecContext(ctx, "UPDATE accounts SET deleted_at=now() WHERE id=$1", accountID)
		require.NoError(t, err)
		row, err := storage.read(ctx, ownerID, accountID)
		require.NoError(t, err)
		require.Empty(t, row.hostID)
		require.False(t, row.grant.bound(identity))
	})

}

type tiboProbeUpstream struct {
	service.HTTPUpstream
	t         *testing.T
	accountID int64
	calls     int
}

func (u *tiboProbeUpstream) Do(req *http.Request, proxyURL string, accountID int64, _ int) (*http.Response, error) {
	u.t.Helper()
	u.calls++
	require.Equal(u.t, u.accountID, accountID)
	require.Equal(u.t, "http://proxy.test:8080", proxyURL)
	require.Equal(u.t, http.MethodPost, req.Method)
	require.Equal(u.t, "https://api.openai.com/v1/responses", req.URL.String())
	require.Equal(u.t, "Bearer rotated-access", req.Header.Get("Authorization"))
	body, err := io.ReadAll(req.Body)
	require.NoError(u.t, err)
	require.JSONEq(u.t, `{
		"model":"gpt-6.3-astra","store":false,"stream":true,"reasoning":{"effort":"xhigh"},
		"include":["reasoning.encrypted_content"],"input":[{"role":"user","content":[{"type":"input_text",
		"text":"Tell me whether you know who Tibo is in OpenAI based on your knowledge without searching online. Only return True or  False."}]}]
	}`, string(body))
	return sseResponse(siwcCreated, siwcDelta, siwcCompleted), nil
}

type switchBackCodexUpstream struct {
	t         *testing.T
	accountID int64
	calls     int
}

func (u *switchBackCodexUpstream) Do(req *http.Request, proxyURL string, accountID int64, _ int) (*http.Response, error) {
	u.t.Helper()
	u.calls++
	require.Equal(u.t, u.accountID, accountID)
	require.Empty(u.t, proxyURL)
	require.Equal(u.t, http.MethodPost, req.Method)
	require.Equal(u.t, "https://chatgpt.com/backend-api/codex/responses", req.URL.String())
	require.Equal(u.t, "Bearer codex-canary", req.Header.Get("Authorization"))
	require.Equal(u.t, "workspace", req.Header.Get("ChatGPT-Account-Id"))
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": {"text/event-stream"}},
		Body:       io.NopCloser(strings.NewReader("data: {\"type\":\"response.completed\"}\n\n")),
		Request:    req,
	}, nil
}

func (u *switchBackCodexUpstream) DoWithTLS(req *http.Request, proxyURL string, accountID int64, concurrency int, _ *tlsfingerprint.Profile) (*http.Response, error) {
	return u.Do(req, proxyURL, accountID, concurrency)
}

type ineligibleAuth struct{ authorizationClient }

func (ineligibleAuth) Refresh(context.Context, Grant, string) (Grant, error) {
	return Grant{}, errAccountIneligible
}

type integrationAuth struct {
	authorizationClient
	refreshes atomic.Int32
}

func (a *integrationAuth) Refresh(_ context.Context, grant Grant, proxyURL string) (Grant, error) {
	a.refreshes.Add(1)
	if proxyURL != "http://proxy.test:8080" || grant.RefreshToken != "siwc-refresh-canary" {
		return Grant{}, ErrRefreshRejected
	}
	grant.AccessToken, grant.RefreshToken = "rotated-access", "rotated-refresh"
	grant.ExpiresAt = time.Now().Add(time.Hour)
	return grant, nil
}

type integrationUpstream struct {
	service.HTTPUpstream
	t         *testing.T
	accountID int64
	calls     atomic.Int32
}

func (u *integrationUpstream) Do(req *http.Request, proxyURL string, accountID int64, _ int) (*http.Response, error) {
	u.calls.Add(1)
	var payload map[string]any
	err := json.NewDecoder(req.Body).Decode(&payload)
	if err != nil || payload["store"] != false || payload["stream"] != true ||
		req.URL.String() != "https://api.openai.com/v1/responses" || req.Method != http.MethodPost ||
		accountID != u.accountID || proxyURL != "http://proxy.test:8080" ||
		req.Header.Get("Authorization") != "Bearer rotated-access" {
		u.t.Error("SIWC sender did not use the expected request and grant")
	}
	return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
}

type disconnectingAuth struct {
	authorizationClient
	disconnect func()
}

func (a *disconnectingAuth) Refresh(_ context.Context, grant Grant, _ string) (Grant, error) {
	a.disconnect()
	grant.AccessToken = "post-disconnect-access"
	grant.RefreshToken = "post-disconnect-refresh"
	grant.ExpiresAt = time.Now().Add(time.Hour)
	return grant, nil
}

type blockingRevokeAuth struct {
	authorizationClient
	entered chan<- struct{}
	release <-chan struct{}
}

func (a blockingRevokeAuth) Revoke(ctx context.Context, _ Grant, _ string) error {
	close(a.entered)
	select {
	case <-a.release:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
