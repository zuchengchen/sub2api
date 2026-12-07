package service

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/imroc/req/v3"
	"github.com/stretchr/testify/require"
)

func TestFetchChatGPTSubscriptionExpiresAt(t *testing.T) {
	const wantExpiresAt = "2026-06-10T02:52:15Z"

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "/backend-api/subscriptions", r.URL.Path)
		require.Equal(t, "acc_123", r.URL.Query().Get("account_id"))
		require.Equal(t, "Bearer access-token", r.Header.Get("Authorization"))

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"plan_type":    "plus",
			"active_until": wantExpiresAt,
			"will_renew":   true,
			"id":           "sub_123",
		})
	}))
	defer server.Close()

	oldURL := chatGPTSubscriptionsURL
	chatGPTSubscriptionsURL = server.URL + "/backend-api/subscriptions"
	t.Cleanup(func() { chatGPTSubscriptionsURL = oldURL })

	got := fetchChatGPTSubscriptionExpiresAt(context.Background(), func(proxyURL string) (*req.Client, error) {
		return req.C().SetTimeout(5 * time.Second), nil
	}, "access-token", "", "acc_123")

	require.Equal(t, wantExpiresAt, got)
}

func TestFetchChatGPTAccountInfo_DelinquencyFollowsSelectedEntitlement(t *testing.T) {
	delinquent, paid := true, false
	for _, tc := range []struct {
		name  string
		value any
		want  *bool
	}{
		{"delinquent", true, &delinquent},
		{"paid", false, &paid},
		{"unknown", nil, nil},
		{"invalid", "true", nil},
	} {
		for _, selector := range []string{"direct", "default", "paid"} {
			t.Run(tc.name+"/"+selector, func(t *testing.T) {
				expiry := time.Now().Add(30 * 24 * time.Hour).UTC().Format(time.RFC3339)
				server := newChatGPTBackendTestServer(t, chatGPTBackendTestServerConfig{accountsCheck: map[string]any{
					"accounts": map[string]any{
						"personal": map[string]any{
							"account":     map[string]any{"account_id": "personal", "plan_type": "pro", "is_default": selector == "default"},
							"entitlement": map[string]any{"expires_at": expiry, "is_delinquent": tc.value},
						},
						"other": map[string]any{
							"account":     map[string]any{"account_id": "other", "plan_type": "free"},
							"entitlement": map[string]any{"is_delinquent": true},
						},
					},
				}})
				defer server.Close()
				orgID := ""
				if selector == "direct" {
					orgID = "personal"
				}
				info := fetchChatGPTAccountInfo(context.Background(), newTestPrivacyClientFactory(), "at", "", orgID)
				require.NotNil(t, info)
				require.Equal(t, "personal", info.AccountID)
				require.Equal(t, expiry, info.SubscriptionExpiresAt)
				require.Equal(t, tc.want, info.SubscriptionIsDelinquent)
			})
		}
	}
}

func TestMergeCredentials_SubscriptionSnapshot(t *testing.T) {
	t.Run("other provider plan unchanged semantics", func(t *testing.T) {
		got := MergeCredentials(map[string]any{"plan_type": "supergrok", "subscription_expires_at": "2026-11-28T00:00:00Z"}, map[string]any{"plan_type": "supergrokheavy"})
		require.Equal(t, "2026-11-28T00:00:00Z", got["subscription_expires_at"])
		require.NotContains(t, got, "subscription_is_delinquent")
	})
	for _, tc := range []struct {
		name      string
		incoming  map[string]any
		wantDate  string
		wantState any
	}{
		{"unchanged", map[string]any{"plan_type": "pro"}, "2026-11-28T00:00:00Z", true},
		{"changed plan", map[string]any{"plan_type": "plus"}, "", nil},
		{"changed identity", map[string]any{"chatgpt_account_id": "other"}, "", nil},
		{"new snapshot", map[string]any{"subscription_expires_at": "2026-12-28T00:00:00Z", "subscription_is_delinquent": false}, "2026-12-28T00:00:00Z", false},
		{"unknown new snapshot", map[string]any{"subscription_expires_at": "2026-12-28T00:00:00Z"}, "2026-12-28T00:00:00Z", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			existing := map[string]any{"chatgpt_account_id": "personal", "plan_type": "pro", "subscription_expires_at": "2026-11-28T00:00:00Z", "subscription_is_delinquent": true}
			got := MergeCredentials(existing, tc.incoming)
			require.Equal(t, tc.wantDate, got["subscription_expires_at"])
			require.Equal(t, tc.wantState, got["subscription_is_delinquent"])
			require.Equal(t, true, existing["subscription_is_delinquent"])
		})
	}
}

func TestEnrichTokenInfo_DelinquencySnapshotAndRenewal(t *testing.T) {
	for _, tc := range []struct {
		name  string
		value any
	}{
		{"delinquent", true}, {"renewed", false}, {"unknown", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			expiry := time.Now().Add(30 * 24 * time.Hour).UTC().Format(time.RFC3339)
			server := newChatGPTBackendTestServer(t, chatGPTBackendTestServerConfig{accountsCheck: map[string]any{
				"accounts": map[string]any{"personal": map[string]any{
					"account":     map[string]any{"account_id": "personal", "plan_type": "pro", "is_default": true},
					"entitlement": map[string]any{"expires_at": expiry, "is_delinquent": tc.value},
				}},
			}})
			defer server.Close()
			delinquent := true
			info := &OpenAITokenInfo{AccessToken: "at", ChatGPTAccountID: "personal", PlanType: "pro",
				SubscriptionExpiresAt: "2026-01-01T00:00:00Z", SubscriptionIsDelinquent: &delinquent}
			svc := &OpenAIOAuthService{privacyClientFactory: newTestPrivacyClientFactory()}
			svc.enrichTokenInfo(context.Background(), info, "")
			require.Equal(t, expiry, info.SubscriptionExpiresAt, "keep raw entitlement expiry without subtracting a month")
			creds := MergeCredentials(map[string]any{"subscription_is_delinquent": true}, svc.BuildAccountCredentials(info))
			require.Contains(t, creds, "subscription_is_delinquent")
			require.Equal(t, tc.value, creds["subscription_is_delinquent"])
		})
	}
}

func TestEnrichTokenInfo_PersonalPlanChangeKeepsSubscriptionTogether(t *testing.T) {
	for _, tc := range []struct{ current, upstream, want string }{
		{"pro", "plus", "plus"}, {"plus", "pro", "pro"}, {"prolite", "pro", "prolite"}, {"promax", "pro", "promax"},
		{"promax", "free", "free"}, {"pro_500", "free", "free"}, {"pro_500", "pro", "pro_500"},
	} {
		t.Run(tc.current+"/"+tc.upstream, func(t *testing.T) {
			expiry := time.Now().Add(30 * 24 * time.Hour).UTC().Format(time.RFC3339)
			server := newChatGPTBackendTestServer(t, chatGPTBackendTestServerConfig{accountsCheck: map[string]any{
				"accounts": map[string]any{"personal": map[string]any{
					"account":     map[string]any{"account_id": "personal", "plan_type": tc.upstream},
					"entitlement": map[string]any{"expires_at": expiry, "is_delinquent": false},
				}},
			}})
			defer server.Close()
			info := &OpenAITokenInfo{AccessToken: "at", ChatGPTAccountID: "personal", PlanType: tc.current}
			svc := &OpenAIOAuthService{privacyClientFactory: newTestPrivacyClientFactory()}
			svc.enrichTokenInfo(context.Background(), info, "")
			require.Equal(t, tc.want, info.PlanType)
			require.Equal(t, expiry, info.SubscriptionExpiresAt)
			require.NotNil(t, info.SubscriptionIsDelinquent)
			require.False(t, *info.SubscriptionIsDelinquent)
		})
	}
}

func TestEnrichTokenInfoDoesNotBorrowAnotherAccountsFreePlan(t *testing.T) {
	server := newChatGPTBackendTestServer(t, chatGPTBackendTestServerConfig{accountsCheck: map[string]any{
		"accounts": map[string]any{"another": map[string]any{
			"account": map[string]any{"account_id": "another", "plan_type": "free", "is_default": true},
		}},
	}})
	defer server.Close()
	info := &OpenAITokenInfo{AccessToken: "at", ChatGPTAccountID: "personal"}
	svc := &OpenAIOAuthService{privacyClientFactory: newTestPrivacyClientFactory()}
	svc.enrichTokenInfo(context.Background(), info, "")
	require.Empty(t, info.PlanType)
}

func TestFetchChatGPTAccountInfo_SkipsExpiredWorkspaceCandidate(t *testing.T) {
	expiredAt := time.Now().Add(-24 * time.Hour).UTC().Format(time.RFC3339)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "/backend-api/accounts/check/v4-2023-04-27", r.URL.Path)
		require.Equal(t, "Bearer access-token", r.Header.Get("Authorization"))

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"accounts": map[string]any{
				"org-expired-workspace": map[string]any{
					"account": map[string]any{
						"plan_type":  "self_serve_business_usage_based",
						"is_default": true,
					},
					"entitlement": map[string]any{
						"expires_at": expiredAt,
					},
				},
				"personal-account": map[string]any{
					"account": map[string]any{
						"plan_type": "free",
					},
				},
			},
		})
	}))
	defer server.Close()

	oldURL := chatGPTAccountsCheckURL
	chatGPTAccountsCheckURL = server.URL + "/backend-api/accounts/check/v4-2023-04-27"
	t.Cleanup(func() { chatGPTAccountsCheckURL = oldURL })

	got := fetchChatGPTAccountInfo(context.Background(), func(proxyURL string) (*req.Client, error) {
		return req.C().SetTimeout(5 * time.Second), nil
	}, "access-token", "", "org-expired-workspace")

	require.NotNil(t, got)
	require.Equal(t, "free", got.PlanType)
	require.Empty(t, got.SubscriptionExpiresAt)
}

func TestFetchChatGPTAccountInfo_SkipsDeactivatedWorkspaceCandidate(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "/backend-api/accounts/check/v4-2023-04-27", r.URL.Path)

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"accounts": map[string]any{
				"org-deactivated-workspace": map[string]any{
					"account": map[string]any{
						"plan_type":      "self_serve_business_usage_based",
						"is_default":     true,
						"is_deactivated": true,
					},
				},
				"personal-account": map[string]any{
					"account": map[string]any{
						"plan_type": "pro",
					},
				},
			},
		})
	}))
	defer server.Close()

	oldURL := chatGPTAccountsCheckURL
	chatGPTAccountsCheckURL = server.URL + "/backend-api/accounts/check/v4-2023-04-27"
	t.Cleanup(func() { chatGPTAccountsCheckURL = oldURL })

	got := fetchChatGPTAccountInfo(context.Background(), func(proxyURL string) (*req.Client, error) {
		return req.C().SetTimeout(5 * time.Second), nil
	}, "access-token", "", "org-deactivated-workspace")

	require.NotNil(t, got)
	require.Equal(t, "pro", got.PlanType)
}

func TestShouldApplyChatGPTAccountInfoPlanType(t *testing.T) {
	require.False(t, shouldApplyChatGPTAccountInfoPlanType("pro", "self_serve_business_usage_based"))
	require.False(t, shouldApplyChatGPTAccountInfoPlanType("free", "team"))
	require.False(t, shouldApplyChatGPTAccountInfoPlanType("", ""))
	require.True(t, shouldApplyChatGPTAccountInfoPlanType("", "pro"))
}

func TestChatGPTAccountInfoBelongsToTokenAccount(t *testing.T) {
	require.False(t, chatGPTAccountInfoBelongsToTokenAccount(
		&OpenAITokenInfo{ChatGPTAccountID: "personal-a"}, &ChatGPTAccountInfo{AccountID: "workspace-b"}))
	require.True(t, chatGPTAccountInfoBelongsToTokenAccount(
		&OpenAITokenInfo{ChatGPTAccountID: "personal-a"}, &ChatGPTAccountInfo{AccountID: "PERSONAL-A"}))
	// 任一侧缺 ID 时无法区分，保持既有行为（采用 accounts/check 的值）。
	require.True(t, chatGPTAccountInfoBelongsToTokenAccount(
		&OpenAITokenInfo{}, &ChatGPTAccountInfo{AccountID: "workspace-b"}))
	require.True(t, chatGPTAccountInfoBelongsToTokenAccount(
		&OpenAITokenInfo{ChatGPTAccountID: "personal-a"}, &ChatGPTAccountInfo{}))
}

// accounts 的 map key 可能是 "default" 这类别名，account.account_id 才是账号标识。
func TestFetchChatGPTAccountInfo_ReportsAccountID(t *testing.T) {
	futureAt := time.Now().Add(720 * time.Hour).UTC().Format(time.RFC3339)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"accounts": map[string]any{
				"default": map[string]any{
					"account": map[string]any{
						"account_id": "personal-account-a",
						"plan_type":  "plus",
						"is_default": true,
					},
					"entitlement": map[string]any{"expires_at": futureAt},
				},
			},
		})
	}))
	defer server.Close()

	oldURL := chatGPTAccountsCheckURL
	chatGPTAccountsCheckURL = server.URL + "/backend-api/accounts/check/v4-2023-04-27"
	t.Cleanup(func() { chatGPTAccountsCheckURL = oldURL })

	got := fetchChatGPTAccountInfo(context.Background(), newTestPrivacyClientFactory(), "access-token", "", "")
	require.NotNil(t, got)
	require.Equal(t, "plus", got.PlanType)
	require.Equal(t, "personal-account-a", got.AccountID, "应优先取 account.account_id 而不是 map key")
}

// issue #5459：poid 指向的默认 Personal workspace 与 chatgpt_account_id 是两个不同的
// 标识时，accounts/check 返回的是 workspace 的 entitlement.expires_at。plan_type 那侧
// 已被 shouldApplyChatGPTAccountInfoPlanType 挡住（保留 JWT 里的个人套餐），到期时间
// 这侧原先无条件覆盖，于是显示成「个人 Pro + workspace 到期时间」。
func TestEnrichTokenInfo_WorkspaceEntitlementDoesNotOverridePersonalSubscription(t *testing.T) {
	const (
		personalAccountID   = "personal-account-a"
		workspaceAccountID  = "personal-workspace-b"
		personalActiveUntil = "2027-03-01T00:00:00Z"
	)
	workspaceExpiresAt := time.Now().Add(720 * time.Hour).UTC().Format(time.RFC3339)

	subscriptionCalls := 0
	server := newChatGPTBackendTestServer(t, chatGPTBackendTestServerConfig{
		accountsCheck: map[string]any{
			"accounts": map[string]any{
				workspaceAccountID: map[string]any{
					"account": map[string]any{
						"account_id": workspaceAccountID,
						"plan_type":  "pro",
						"is_default": true,
					},
					"entitlement": map[string]any{"expires_at": workspaceExpiresAt, "is_delinquent": true},
				},
			},
		},
		onSubscription: func(accountID string) map[string]any {
			subscriptionCalls++
			require.Equal(t, personalAccountID, accountID,
				"必须用个人 chatgpt_account_id 查订阅，而不是 poid workspace")
			return map[string]any{"plan_type": "pro", "active_until": personalActiveUntil, "will_renew": true}
		},
	})
	defer server.Close()

	tokenInfo := &OpenAITokenInfo{
		AccessToken:      "access-token",
		ChatGPTAccountID: personalAccountID,
		OrganizationID:   workspaceAccountID,
		PlanType:         "pro", // 来自 id_token 的个人套餐
	}
	svc := &OpenAIOAuthService{privacyClientFactory: newTestPrivacyClientFactory()}
	svc.enrichTokenInfo(context.Background(), tokenInfo, "")

	require.Equal(t, "pro", tokenInfo.PlanType)
	require.Equal(t, personalActiveUntil, tokenInfo.SubscriptionExpiresAt,
		"到期时间必须来自个人订阅 active_until，不能是 workspace 的 entitlement.expires_at")
	require.NotEqual(t, workspaceExpiresAt, tokenInfo.SubscriptionExpiresAt)
	require.Equal(t, 1, subscriptionCalls)
	require.Nil(t, tokenInfo.SubscriptionIsDelinquent, "workspace delinquency must not be applied to personal subscription")
}

// 单个人账号（poid == chatgpt_account_id）是绝大多数情况，行为必须保持不变：
// 直接用 accounts/check 的 entitlement，不额外打订阅端点。
func TestEnrichTokenInfo_KeepsEntitlementWhenAccountMatches(t *testing.T) {
	const personalAccountID = "personal-account-a"
	entitlementExpiresAt := time.Now().Add(720 * time.Hour).UTC().Format(time.RFC3339)

	subscriptionCalls := 0
	server := newChatGPTBackendTestServer(t, chatGPTBackendTestServerConfig{
		accountsCheck: map[string]any{
			"accounts": map[string]any{
				personalAccountID: map[string]any{
					"account": map[string]any{
						"account_id": personalAccountID,
						"plan_type":  "plus",
						"is_default": true,
					},
					"entitlement": map[string]any{"expires_at": entitlementExpiresAt},
				},
			},
		},
		onSubscription: func(string) map[string]any {
			subscriptionCalls++
			return map[string]any{}
		},
	})
	defer server.Close()

	tokenInfo := &OpenAITokenInfo{
		AccessToken:      "access-token",
		ChatGPTAccountID: personalAccountID,
		OrganizationID:   personalAccountID,
		PlanType:         "plus",
	}
	svc := &OpenAIOAuthService{privacyClientFactory: newTestPrivacyClientFactory()}
	svc.enrichTokenInfo(context.Background(), tokenInfo, "")

	require.Equal(t, entitlementExpiresAt, tokenInfo.SubscriptionExpiresAt)
	require.Zero(t, subscriptionCalls, "账号一致时不应额外请求订阅端点")
}

func TestEnrichTokenInfo_RefreshesIDTokenSubscriptionFallback(t *testing.T) {
	for _, activeUntil := range []string{"2027-02-01T00:00:00Z", ""} {
		t.Run(activeUntil, func(t *testing.T) {
			const fallback = "2026-11-20T15:01:57Z"
			calls := 0
			server := newChatGPTBackendTestServer(t, chatGPTBackendTestServerConfig{
				accountsCheck: map[string]any{"accounts": map[string]any{}},
				onSubscription: func(id string) map[string]any {
					calls++
					require.Equal(t, "personal-a", id)
					return map[string]any{"active_until": activeUntil}
				},
			})
			defer server.Close()
			info := &OpenAITokenInfo{AccessToken: "at", ChatGPTAccountID: "personal-a", PlanType: "pro", SubscriptionExpiresAt: fallback}
			info.subscriptionExpiryFromIDToken = true
			svc := &OpenAIOAuthService{privacyClientFactory: newTestPrivacyClientFactory()}
			svc.enrichTokenInfo(context.Background(), info, "")
			require.Equal(t, 1, calls, "cached JWT date must not suppress subscription refresh")
			if activeUntil == "" {
				require.Equal(t, fallback, info.SubscriptionExpiresAt)
				require.True(t, info.subscriptionExpiryFromIDToken)
			} else {
				require.Equal(t, activeUntil, info.SubscriptionExpiresAt)
				require.False(t, info.subscriptionExpiryFromIDToken)
			}
		})
	}
}

// 反向不变式：套餐本身就取自 accounts/check（JWT 没有 plan_type）时，到期时间必须
// 跟着取同一条记录，否则会变成「workspace 套餐 + 个人到期时间」的另一种错配。
func TestEnrichTokenInfo_WorkspacePlanTypeKeepsItsOwnExpiry(t *testing.T) {
	const workspaceAccountID = "workspace-b"
	workspaceExpiresAt := time.Now().Add(720 * time.Hour).UTC().Format(time.RFC3339)

	subscriptionCalls := 0
	server := newChatGPTBackendTestServer(t, chatGPTBackendTestServerConfig{
		accountsCheck: map[string]any{
			"accounts": map[string]any{
				workspaceAccountID: map[string]any{
					"account": map[string]any{
						"account_id": workspaceAccountID,
						"plan_type":  "self_serve_business_usage_based",
						"is_default": true,
					},
					"entitlement": map[string]any{"expires_at": workspaceExpiresAt},
				},
			},
		},
		onSubscription: func(string) map[string]any {
			subscriptionCalls++
			return map[string]any{}
		},
	})
	defer server.Close()

	tokenInfo := &OpenAITokenInfo{
		AccessToken:      "access-token",
		ChatGPTAccountID: "personal-account-a",
		OrganizationID:   workspaceAccountID,
		// id_token 没带 chatgpt_plan_type
	}
	svc := &OpenAIOAuthService{privacyClientFactory: newTestPrivacyClientFactory()}
	svc.enrichTokenInfo(context.Background(), tokenInfo, "")

	require.Equal(t, "self_serve_business_usage_based", tokenInfo.PlanType)
	require.Equal(t, workspaceExpiresAt, tokenInfo.SubscriptionExpiresAt,
		"套餐与到期时间必须来自同一条记录")
	require.Zero(t, subscriptionCalls)
}

type chatGPTBackendTestServerConfig struct {
	accountsCheck  map[string]any
	onSubscription func(accountID string) map[string]any
}

// newChatGPTBackendTestServer 同时接管 accounts/check 与 subscriptions 两个端点，
// 并在 t.Cleanup 里还原包级 URL 变量。
func newChatGPTBackendTestServer(t *testing.T, cfg chatGPTBackendTestServerConfig) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/backend-api/accounts/check/v4-2023-04-27":
			_ = json.NewEncoder(w).Encode(cfg.accountsCheck)
		case "/backend-api/subscriptions":
			body := map[string]any{}
			if cfg.onSubscription != nil {
				body = cfg.onSubscription(r.URL.Query().Get("account_id"))
			}
			_ = json.NewEncoder(w).Encode(body)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))

	oldAccounts, oldSubscriptions := chatGPTAccountsCheckURL, chatGPTSubscriptionsURL
	chatGPTAccountsCheckURL = server.URL + "/backend-api/accounts/check/v4-2023-04-27"
	chatGPTSubscriptionsURL = server.URL + "/backend-api/subscriptions"
	t.Cleanup(func() {
		chatGPTAccountsCheckURL, chatGPTSubscriptionsURL = oldAccounts, oldSubscriptions
	})
	return server
}

// Intercept the constant production privacy URL before any network access.
// All remaining requests must address a literal loopback IP, including redirects.
func newTestPrivacyClientFactory() PrivacyClientFactory {
	return func(string) (*req.Client, error) {
		client := req.C().SetTimeout(time.Second)
		client.Transport.WrapRoundTripFunc(func(next http.RoundTripper) req.HttpRoundTripFunc {
			return func(r *http.Request) (*http.Response, error) {
				if r.URL.Scheme == "https" && r.URL.Host == "chatgpt.com" && r.URL.Path == "/backend-api/settings/account_user_setting" {
					return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{}`)), Request: r}, nil
				}
				if ip := net.ParseIP(r.URL.Hostname()); ip == nil || !ip.IsLoopback() {
					return nil, fmt.Errorf("test denied non-loopback request")
				}
				return next.RoundTrip(r)
			}
		})
		return client, nil
	}
}
