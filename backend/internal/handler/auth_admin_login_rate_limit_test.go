package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/middleware"
	"github.com/Wei-Shaw/sub2api/internal/repository"
	servermiddleware "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/alicebob/miniredis/v2"
	"github.com/gin-gonic/gin"
	"github.com/pquerna/otp/totp"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

type loginRateAuditRepository struct {
	service.AuditLogRepository
	entries []*service.AuditLog
}

func (r *loginRateAuditRepository) BatchInsert(_ context.Context, entries []*service.AuditLog) (int64, error) {
	r.entries = append(r.entries, entries...)
	return int64(len(entries)), nil
}

func TestAdminLoginAndSecondFactorWhileRateLimited(t *testing.T) {
	const (
		loginPath         = "/api/v1/auth/login"
		totpPath          = "/api/v1/auth/login/2fa"
		password          = "login-test-password"
		totpSecret        = "JBSWY3DPEHPK3PXP"
		admin             = "admin@example.test"
		passwordOnlyAdmin = "password-only-admin@example.test"
		member            = "member@example.test"
		disabled          = "disabled@example.test"
	)

	for _, limitSource := range []string{"application", "nginx"} {
		t.Run(limitSource, func(t *testing.T) {
			cache := &oauthPendingFlowTotpCacheStub{}
			h, db := newOAuthPendingFlowTestHandlerWithDependencies(t, oauthPendingFlowTestHandlerOptions{
				settingValues: map[string]string{service.SettingKeyTotpEnabled: "true"},
				totpCache:     cache,
			})
			hash, err := h.authService.HashPassword(password)
			require.NoError(t, err)
			createUser := func(email, role string, twoFactor bool) int64 {
				t.Helper()
				user, err := db.User.Create().SetEmail(email).SetRole(role).SetStatus(service.StatusActive).
					SetPasswordHash(hash).SetTotpEnabled(twoFactor).SetTotpSecretEncrypted(totpSecret).Save(t.Context())
				require.NoError(t, err)
				return user.ID
			}
			adminID := createUser(admin, service.RoleAdmin, true)
			passwordOnlyID := createUser(passwordOnlyAdmin, service.RoleAdmin, false)
			memberID := createUser(member, service.RoleUser, true)
			disabledID := createUser(disabled, service.RoleAdmin, true)

			rdb := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
			t.Cleanup(func() { _ = rdb.Close() })
			limiter := middleware.NewRateLimiter(rdb)
			audits := &loginRateAuditRepository{}
			auditService := service.NewAuditLogService(audits, nil)
			auditService.Start()
			t.Cleanup(auditService.Stop)
			router := gin.New()
			router.Use(gin.HandlerFunc(servermiddleware.NewAuditLogMiddleware(auditService)))
			router.POST(loginPath, limiter.LimitLogin("auth-login", h.LoginWhileLimited), h.Login)
			router.POST(totpPath, limiter.LimitLogin("auth-login-2fa", h.Login2FAWhileLimited), h.Login2FA)

			sourceAddr := "192.0.2.1:1234"
			proxyDecision := ""
			var expectedAudits []service.AuditLog
			post := func(path string, payload any, want int) *httptest.ResponseRecorder {
				t.Helper()
				body, err := json.Marshal(payload)
				require.NoError(t, err)
				req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
				req.RemoteAddr = sourceAddr
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("X-Sub2api-Login-Limit", proxyDecision)
				w := httptest.NewRecorder()
				router.ServeHTTP(w, req)
				require.Equalf(t, want, w.Code, "POST %s", path)
				expectedAudits = append(expectedAudits, service.AuditLog{Path: path, StatusCode: want})
				return w
			}
			startLogin := func(email string) string {
				t.Helper()
				w := post(loginPath, LoginRequest{Email: email, Password: password}, http.StatusOK)
				data := decodeJSONResponseData(t, w)
				require.Equal(t, true, data["requires_2fa"])
				require.NotContains(t, data, "access_token")
				token, ok := data["temp_token"].(string)
				require.True(t, ok)
				require.NotEmpty(t, token)
				return token
			}
			validCode := func() string {
				t.Helper()
				code, err := totp.GenerateCode(totpSecret, time.Now())
				require.NoError(t, err)
				return code
			}
			requireTokenPair := func(w *httptest.ResponseRecorder, expectedUserID int64) {
				t.Helper()
				data := decodeJSONResponseData(t, w)
				accessToken, ok := data["access_token"].(string)
				require.True(t, ok)
				claims, err := h.authService.ValidateToken(accessToken)
				require.NoError(t, err)
				require.Equal(t, expectedUserID, claims.UserID)
				require.NotEmpty(t, data["refresh_token"])
			}
			finishLogin := func(tempToken string, userID int64) {
				t.Helper()
				w := post(totpPath, Login2FARequest{TempToken: tempToken, TotpCode: validCode()}, http.StatusOK)
				requireTokenPair(w, userID)
			}
			reject := func(path string, payload any) {
				t.Helper()
				w := post(path, payload, http.StatusTooManyRequests)
				if limitSource == "application" {
					require.NotEmpty(t, w.Header().Get("Retry-After"))
				}
				require.Equal(t, "rate limit exceeded", decodeJSONBody(t, w)["error"])
			}

			finishLogin(startLogin(member), memberID)
			memberSession := startLogin(member)
			disabledSession := startLogin(disabled)
			require.NoError(t, db.User.UpdateOneID(disabledID).SetStatus(service.StatusDisabled).Exec(t.Context()))

			sourceAddr = "192.0.2.2:4321"
			if limitSource == "application" {
				for range 20 {
					post(loginPath, struct{}{}, http.StatusBadRequest)
					post(totpPath, struct{}{}, http.StatusBadRequest)
				}
				// A supplied "passed" decision cannot lift the application limit.
				proxyDecision = "PASSED"
			} else {
				// Nginx flags its tighter limit before the application budget is spent.
				proxyDecision = "REJECTED_DRY_RUN"
			}

			reject(loginPath, map[string]string{"email": member, "password": password, "role": "admin"})
			reject(loginPath, LoginRequest{Email: admin, Password: "incorrect"})
			reject(loginPath, LoginRequest{Email: "unknown@example.test", Password: password})
			reject(loginPath, LoginRequest{Email: disabled, Password: password})
			for _, token := range []string{memberSession, disabledSession, "unknown-session"} {
				reject(totpPath, Login2FARequest{TempToken: token, TotpCode: validCode()})
			}

			direct := post(loginPath, LoginRequest{Email: passwordOnlyAdmin, Password: password}, http.StatusOK)
			requireTokenPair(direct, passwordOnlyID)

			// Successful checks can repeat during the limited window. Each creates
			// a single challenge, which can be consumed only once.
			previousSessions := len(cache.loginSessions)
			var adminSession string
			for range 7 {
				adminSession = startLogin(admin)
			}
			require.Len(t, cache.loginSessions, previousSessions+7)
			finishLogin(adminSession, adminID)
			reject(totpPath, Login2FARequest{TempToken: adminSession, TotpCode: validCode()})

			lockedSession := startLogin(admin)
			invalidCode := "000000"
			for candidate := 1; totp.Validate(invalidCode, totpSecret); candidate++ {
				invalidCode = fmt.Sprintf("%06d", candidate)
			}
			for range 5 {
				reject(totpPath, Login2FARequest{TempToken: lockedSession, TotpCode: invalidCode})
			}
			locked := post(totpPath, Login2FARequest{TempToken: lockedSession, TotpCode: validCode()}, http.StatusTooManyRequests)
			require.Equal(t, "TOTP_TOO_MANY_ATTEMPTS", decodeJSONBody(t, locked)["reason"])

			auditService.Stop()
			require.Len(t, audits.entries, len(expectedAudits))
			for i, entry := range audits.entries {
				require.Equal(t, expectedAudits[i].Path, entry.Path)
				require.Equal(t, expectedAudits[i].StatusCode, entry.StatusCode)
				action := service.AuditActionLogin
				if entry.Path == totpPath {
					action = service.AuditActionLogin2FA
				}
				require.Equal(t, action, entry.Action)
				require.NotContains(t, entry.RequestBody, password)
				require.NotContains(t, entry.RequestBody, lockedSession)
			}
		})
	}
}

// Simulate an early read that completed before a concurrent attempt established the lock.
type initiallyUnlockedTotpCache struct{ service.TotpCache }

func (initiallyUnlockedTotpCache) GetVerifyAttempts(context.Context, int64) (int, error) {
	return 0, nil
}

func TestLogin2FARequiresRecordedResultAndConsumesSessionOnce(t *testing.T) {
	client := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
	t.Cleanup(func() { _ = client.Close() })
	cache := initiallyUnlockedTotpCache{repository.NewTotpCache(client)}
	h, db := newOAuthPendingFlowTestHandlerWithDependencies(t, oauthPendingFlowTestHandlerOptions{totpCache: cache})
	const secret = "JBSWY3DPEHPK3PXP"
	user, err := db.User.Create().SetEmail("login-redis@example.test").SetRole(service.RoleAdmin).
		SetStatus(service.StatusActive).SetPasswordHash("unused").SetTotpEnabled(true).SetTotpSecretEncrypted(secret).Save(t.Context())
	require.NoError(t, err)
	session, err := h.totpService.CreateLoginSession(t.Context(), user.ID, user.Email)
	require.NoError(t, err)
	code, err := totp.GenerateCode(secret, time.Now())
	require.NoError(t, err)
	body, err := json.Marshal(Login2FARequest{TempToken: session, TotpCode: code})
	require.NoError(t, err)
	const path = "/api/v1/auth/login/2fa"
	router := gin.New()
	router.POST(path, h.Login2FA)
	post := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		return w
	}

	attemptsKey := fmt.Sprintf("totp:attempts:%d", user.ID)
	require.NoError(t, client.Set(t.Context(), attemptsKey, 5, 15*time.Minute).Err())
	w := post()
	require.Equal(t, http.StatusTooManyRequests, w.Code)
	require.Equal(t, "TOTP_TOO_MANY_ATTEMPTS", decodeJSONBody(t, w)["reason"])
	require.Empty(t, decodeJSONResponseData(t, w))

	// Keep the real login session readable while the verification-state write fails.
	require.NoError(t, client.Del(t.Context(), attemptsKey).Err())
	require.NoError(t, client.LPush(t.Context(), attemptsKey, "wrong-redis-type").Err())
	w = post()
	require.Equal(t, http.StatusInternalServerError, w.Code)
	require.Equal(t, "TOTP_VERIFY_ERROR", decodeJSONBody(t, w)["reason"])
	require.Empty(t, decodeJSONResponseData(t, w))
	ttl, err := h.totpService.VerifyStepUp(t.Context(), user.ID, "step-up-session", code)
	require.Error(t, err)
	require.Zero(t, ttl)
	granted, err := h.totpService.HasStepUpGrant(t.Context(), user.ID, "step-up-session")
	require.NoError(t, err)
	require.False(t, granted)

	require.NoError(t, client.Del(t.Context(), attemptsKey).Err())
	ttl, err = h.totpService.VerifyStepUp(t.Context(), user.ID, "step-up-session", code)
	require.NoError(t, err)
	require.Equal(t, service.StepUpGrantTTL, ttl)
	granted, err = h.totpService.HasStepUpGrant(t.Context(), user.ID, "step-up-session")
	require.NoError(t, err)
	require.True(t, granted)

	start := make(chan struct{})
	responses := make(chan *httptest.ResponseRecorder, 2)
	for range 2 {
		go func() {
			<-start
			responses <- post()
		}()
	}
	close(start)
	statuses := make([]int, 0, 2)
	for range 2 {
		w := <-responses
		statuses = append(statuses, w.Code)
		if w.Code == http.StatusOK {
			data := decodeJSONResponseData(t, w)
			require.NotEmpty(t, data["access_token"])
			require.NotEmpty(t, data["refresh_token"])
		} else {
			require.Equal(t, "Invalid or expired 2FA session", decodeJSONBody(t, w)["message"])
			require.Empty(t, decodeJSONResponseData(t, w))
		}
	}
	require.ElementsMatch(t, []int{http.StatusOK, http.StatusBadRequest}, statuses)
}
