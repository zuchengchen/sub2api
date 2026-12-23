package service

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/codextransport"
	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
)

// OpenAIOAuthService handles OpenAI OAuth authentication flows
type OpenAIOAuthService struct {
	sessionStore           *openai.SessionStore
	proxyRepo              ProxyRepository
	oauthClient            OpenAIOAuthClient
	privacyClientFactory   PrivacyClientFactory // 用于调用 chatgpt.com/backend-api（ImpersonateChrome）
	storedRefreshAPI       *OAuthRefreshAPI
	storedRefreshExecutor  OAuthRefreshExecutor
	refreshFailureRecorder CredentialOperationRefreshRecorder
	refreshRecorderMu      sync.RWMutex
	codexRefreshMu         sync.Mutex
	codexRefreshGrants     map[[sha256.Size]byte]struct{} // SHA-256 of a pending or unconfirmed refresh token, never raw credentials
}

func (s *OpenAIOAuthService) SetRefreshFailureRecorder(recorder CredentialOperationRefreshRecorder) {
	s.refreshRecorderMu.Lock()
	defer s.refreshRecorderMu.Unlock()
	s.refreshFailureRecorder = recorder
}

// NewOpenAIOAuthService creates a new OpenAI OAuth service
func NewOpenAIOAuthService(proxyRepo ProxyRepository, oauthClient OpenAIOAuthClient) *OpenAIOAuthService {
	return &OpenAIOAuthService{
		sessionStore: openai.NewSessionStore(),
		proxyRepo:    proxyRepo,
		oauthClient:  oauthClient,
	}
}

// SetPrivacyClientFactory 注入 ImpersonateChrome 客户端工厂，
// 用于调用 chatgpt.com/backend-api 获取账号信息（plan_type 等）。
func (s *OpenAIOAuthService) SetPrivacyClientFactory(factory PrivacyClientFactory) {
	s.privacyClientFactory = factory
}

// OpenAIAuthURLResult contains the authorization URL and session info
type OpenAIAuthURLResult struct {
	AuthURL   string `json:"auth_url"`
	SessionID string `json:"session_id"`
}

// GenerateAuthURL generates an OpenAI OAuth authorization URL
func (s *OpenAIOAuthService) GenerateAuthURL(ctx context.Context, proxyID *int64, redirectURI, platform string, oauthClient ...string) (*OpenAIAuthURLResult, error) {
	var proxyURL string
	if proxyID != nil {
		proxy, err := s.proxyRepo.GetByID(ctx, *proxyID)
		if err != nil {
			return nil, infraerrors.Newf(http.StatusBadRequest, "OPENAI_OAUTH_PROXY_NOT_FOUND", "proxy not found: %v", err)
		}
		if proxy != nil {
			proxyURL = proxy.URL()
		}
	}
	return s.GenerateAuthURLWithProxyURL(ctx, proxyURL, redirectURI, platform, oauthClient...)
}

func (s *OpenAIOAuthService) GenerateAuthURLWithProxyURL(ctx context.Context, proxyURL, redirectURI, platform string, oauthClient ...string) (*OpenAIAuthURLResult, error) {
	return s.generateAuthURLWithProxyURL(ctx, proxyURL, false, redirectURI, platform, oauthClient...)
}

func (s *OpenAIOAuthService) generateAuthURLWithProxyURL(ctx context.Context, proxyURL string, requestProxy bool, redirectURI, platform string, oauthClient ...string) (*OpenAIAuthURLResult, error) {
	profile := "codex"
	if len(oauthClient) > 0 && strings.TrimSpace(oauthClient[0]) != "" {
		profile = strings.TrimSpace(oauthClient[0])
	}
	if profile != "codex" && profile != "excel" {
		return nil, infraerrors.New(http.StatusBadRequest, "OPENAI_OAUTH_INVALID_CLIENT", "unsupported OAuth client")
	}
	if profile == "excel" && redirectURI != "" && redirectURI != openai.ExcelRedirectURI {
		return nil, infraerrors.New(http.StatusBadRequest, "OPENAI_OAUTH_INVALID_REDIRECT", "Excel OAuth requires the official callback URI")
	}
	// Generate PKCE values
	state, err := openai.GenerateState()
	if err != nil {
		return nil, infraerrors.Newf(http.StatusInternalServerError, "OPENAI_OAUTH_STATE_FAILED", "failed to generate state: %v", err)
	}

	codeVerifier, err := openai.GenerateCodeVerifier()
	if err != nil {
		return nil, infraerrors.Newf(http.StatusInternalServerError, "OPENAI_OAUTH_VERIFIER_FAILED", "failed to generate code verifier: %v", err)
	}

	codeChallenge := openai.GenerateCodeChallenge(codeVerifier)

	// Generate session ID
	sessionID, err := openai.GenerateSessionID()
	if err != nil {
		return nil, infraerrors.Newf(http.StatusInternalServerError, "OPENAI_OAUTH_SESSION_FAILED", "failed to generate session ID: %v", err)
	}

	// Use default redirect URI if not specified
	if redirectURI == "" {
		redirectURI = openai.DefaultRedirectURI
	}
	normalizedPlatform := normalizeOpenAIOAuthPlatform(platform)
	clientID, _ := openai.OAuthClientConfigByPlatform(normalizedPlatform)
	if profile == "excel" {
		clientID = openai.ExcelClientID
		redirectURI = openai.ExcelRedirectURI
		state = "bps." + state + ".PC"
	}

	// Store session
	session := &openai.OAuthSession{
		State:        state,
		CodeVerifier: codeVerifier,
		ClientID:     clientID,
		RedirectURI:  redirectURI,
		ProxyURL:     strings.TrimSpace(proxyURL),
		RequestProxy: requestProxy,
		CreatedAt:    time.Now(),
	}
	s.sessionStore.Set(sessionID, session)

	// Build authorization URL
	authURL := openai.BuildAuthorizationURLForPlatform(state, codeChallenge, redirectURI, normalizedPlatform)
	if profile == "excel" {
		authURL = openai.BuildExcelAuthorizationURL(state, codeChallenge)
	}

	return &OpenAIAuthURLResult{
		AuthURL:   authURL,
		SessionID: sessionID,
	}, nil
}

// OpenAIExchangeCodeInput represents the input for code exchange
type OpenAIExchangeCodeInput struct {
	SessionID   string
	Code        string
	State       string
	RedirectURI string
	ProxyID     *int64
}

// OpenAITokenInfo represents the token information for OpenAI
type OpenAITokenInfo struct {
	refreshedAt                   time.Time
	AccessToken                   string `json:"access_token"`
	RefreshToken                  string `json:"refresh_token"`
	IDToken                       string `json:"id_token,omitempty"`
	ExpiresIn                     int64  `json:"expires_in"`
	ExpiresAt                     int64  `json:"expires_at"`
	ClientID                      string `json:"client_id,omitempty"`
	AuthMode                      string `json:"auth_mode,omitempty"`
	Email                         string `json:"email,omitempty"`
	ChatGPTAccountID              string `json:"chatgpt_account_id,omitempty"`
	ChatGPTUserID                 string `json:"chatgpt_user_id,omitempty"`
	ChatGPTAccountFedRAMP         bool   `json:"chatgpt_account_is_fedramp,omitempty"`
	OrganizationID                string `json:"organization_id,omitempty"`
	PlanType                      string `json:"plan_type,omitempty"`
	SubscriptionExpiresAt         string `json:"subscription_expires_at,omitempty"`
	SubscriptionIsDelinquent      *bool  `json:"subscription_is_delinquent"`
	PrivacyMode                   string `json:"privacy_mode,omitempty"`
	subscriptionExpiryFromIDToken bool
}

// ExchangeCode exchanges authorization code for tokens
func (s *OpenAIOAuthService) ExchangeCode(ctx context.Context, input *OpenAIExchangeCodeInput) (*OpenAITokenInfo, error) {
	// Get session
	session, ok := s.sessionStore.Get(input.SessionID)
	if !ok {
		return nil, infraerrors.New(http.StatusBadRequest, "OPENAI_OAUTH_SESSION_NOT_FOUND", "session not found or expired")
	}
	if session.SIWCAccountID != 0 {
		return nil, infraerrors.BadRequest("OPENAI_SIWC_BOUND_SESSION", "Complete SIWC authorization on the bound account")
	}
	if input.State == "" {
		return nil, infraerrors.New(http.StatusBadRequest, "OPENAI_OAUTH_STATE_REQUIRED", "oauth state is required")
	}
	if subtle.ConstantTimeCompare([]byte(input.State), []byte(session.State)) != 1 {
		return nil, infraerrors.New(http.StatusBadRequest, "OPENAI_OAUTH_INVALID_STATE", "invalid oauth state")
	}

	// Get proxy URL: prefer input.ProxyID, fallback to session.ProxyURL
	proxyURL := session.ProxyURL
	if input.ProxyID != nil {
		proxy, err := s.proxyRepo.GetByID(ctx, *input.ProxyID)
		if err != nil {
			return nil, infraerrors.Newf(http.StatusBadRequest, "OPENAI_OAUTH_PROXY_NOT_FOUND", "proxy not found: %v", err)
		}
		if proxy != nil {
			proxyURL = proxy.URL()
		}
	}

	// Use redirect URI from session or input
	redirectURI := session.RedirectURI
	if input.RedirectURI != "" {
		if session.ClientID == openai.ExcelClientID && input.RedirectURI != session.RedirectURI {
			return nil, infraerrors.New(http.StatusBadRequest, "OPENAI_OAUTH_INVALID_REDIRECT", "callback URI does not match the OAuth session")
		}
		redirectURI = input.RedirectURI
	}
	clientID := strings.TrimSpace(session.ClientID)
	if clientID == "" {
		clientID = openai.ClientID
	}

	// Claim a Codex login only after checking its state and proxy. Two
	// callbacks can both pass Get while the first exchange is in flight.
	claim := clientID == openai.ClientID
	if claim {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if taken, ok := s.sessionStore.Take(input.SessionID); !ok || taken != session {
			return nil, infraerrors.New(http.StatusBadRequest, "OPENAI_OAUTH_SESSION_NOT_FOUND", "session not found or expired")
		}
	}
	tokenResp, err := s.oauthClient.ExchangeCode(ctx, input.Code, session.CodeVerifier, redirectURI, proxyURL, clientID)
	if err != nil {
		// Preserve corrected-input retries, but require a fresh login after
		// an ambiguous delivery. A consumed code cannot be submitted again.
		if claim && !errors.Is(err, ErrCodexOAuthDeliveryUnknown) {
			s.sessionStore.Set(input.SessionID, session)
		}
		return nil, err
	}

	// Parse ID token to get user info
	var userInfo *openai.UserInfo
	if tokenResp.IDToken != "" {
		claims, parseErr := openai.ParseIDToken(tokenResp.IDToken)
		if parseErr != nil {
			slog.Warn("openai_oauth_id_token_parse_failed", "error", parseErr)
		} else {
			userInfo = claims.GetUserInfo()
		}
	}

	if !claim {
		s.sessionStore.Delete(input.SessionID)
	}

	tokenInfo := &OpenAITokenInfo{
		AccessToken:  tokenResp.AccessToken,
		RefreshToken: tokenResp.RefreshToken,
		IDToken:      tokenResp.IDToken,
		ExpiresIn:    int64(tokenResp.ExpiresIn),
		ExpiresAt:    time.Now().Unix() + int64(tokenResp.ExpiresIn),
		ClientID:     clientID,
		refreshedAt:  time.Now().UTC(),
	}

	if userInfo != nil {
		tokenInfo.Email = userInfo.Email
		tokenInfo.ChatGPTAccountID = userInfo.ChatGPTAccountID
		tokenInfo.ChatGPTUserID = userInfo.ChatGPTUserID
		tokenInfo.OrganizationID = userInfo.OrganizationID
		tokenInfo.PlanType = userInfo.PlanType
		tokenInfo.SubscriptionExpiresAt = userInfo.SubscriptionExpiresAt
		tokenInfo.subscriptionExpiryFromIDToken = userInfo.SubscriptionExpiresAt != ""
	}

	s.enrichTokenInfo(ctx, tokenInfo, proxyURL)

	return tokenInfo, nil
}

// RefreshToken refreshes an OpenAI OAuth token
func (s *OpenAIOAuthService) RefreshToken(ctx context.Context, refreshToken string, proxyURL string) (*OpenAITokenInfo, error) {
	return s.RefreshTokenWithClientID(ctx, refreshToken, proxyURL, "")
}

// A local replay suppression is not a second failed upstream attempt.
var errCodexRefreshAlreadyClaimed = errors.New("refresh already pending or unconfirmed")

// Never evict unconfirmed grants to make room for new ones. Unconfirmed
// credentials must be reconciled with their owner before they can be reused.
const maxCodexRefreshGrants = codextransport.MaxRefreshClaims

func (s *OpenAIOAuthService) claimCodexRefresh(key [sha256.Size]byte) bool {
	s.codexRefreshMu.Lock()
	defer s.codexRefreshMu.Unlock()
	if _, busy := s.codexRefreshGrants[key]; busy || len(s.codexRefreshGrants) >= maxCodexRefreshGrants {
		return false
	}
	if s.codexRefreshGrants == nil {
		s.codexRefreshGrants = make(map[[sha256.Size]byte]struct{})
	}
	s.codexRefreshGrants[key] = struct{}{}
	return true
}

func (s *OpenAIOAuthService) releaseCodexRefresh(key [sha256.Size]byte) {
	s.codexRefreshMu.Lock()
	delete(s.codexRefreshGrants, key)
	s.codexRefreshMu.Unlock()
}

// RefreshTokenWithClientID refreshes an OpenAI OAuth token with optional client_id.
func (s *OpenAIOAuthService) RefreshTokenWithClientID(ctx context.Context, refreshToken string, proxyURL string, clientID string) (*OpenAITokenInfo, error) {
	// Account locks serialize stored-account refreshes, but another waiter
	// may observe the same database token after an IPC failure. The import
	// endpoint has no account lock. Protect the grant across both callers
	// and across rollout changes. A different token is immediately usable.
	client := strings.TrimSpace(clientID)
	guarded := (client == "" || client == openai.ClientID) && refreshToken != "" &&
		(CodexAuxiliaryAccountFromContext(ctx) > 0 || CodexRefreshImportFromContext(ctx))
	var key [sha256.Size]byte
	var claim codextransport.RefreshClaim
	if guarded {
		key = sha256.Sum256([]byte(refreshToken))
		if !s.claimCodexRefresh(key) {
			return nil, errors.Join(ErrCodexOAuthDeliveryUnknown, errCodexRefreshAlreadyClaimed)
		}
		var acquired bool
		claim, acquired = codextransport.ClaimRefresh(ctx, key)
		if !acquired {
			s.releaseCodexRefresh(key)
			return nil, errors.Join(ErrCodexOAuthDeliveryUnknown, errCodexRefreshAlreadyClaimed)
		}
	}
	tokenResp, err := s.oauthClient.RefreshTokenWithClientID(ctx, refreshToken, proxyURL, clientID)
	if guarded && !errors.Is(err, ErrCodexOAuthDeliveryUnknown) {
		resolve := func() {
			if claim.Resolve() {
				s.releaseCodexRefresh(key)
			} else {
				slog.Warn("codex_refresh_claim_cleanup_unconfirmed")
			}
		}
		if err != nil || tokenResp == nil || !holdCodexRefreshRotation(ctx, key, tokenResp.RefreshToken, resolve) {
			resolve()
		}
	}
	if err != nil {
		return nil, err
	}

	// Parse ID token to get user info
	var userInfo *openai.UserInfo
	if tokenResp.IDToken != "" {
		claims, parseErr := openai.ParseIDToken(tokenResp.IDToken)
		if parseErr != nil {
			slog.Warn("openai_oauth_id_token_parse_failed", "error", parseErr)
		} else {
			userInfo = claims.GetUserInfo()
		}
	}

	tokenInfo := &OpenAITokenInfo{
		AccessToken:  tokenResp.AccessToken,
		RefreshToken: tokenResp.RefreshToken,
		IDToken:      tokenResp.IDToken,
		ExpiresIn:    int64(tokenResp.ExpiresIn),
		ExpiresAt:    openAIRefreshedTokenExpiresAt(tokenResp.AccessToken, tokenResp.ExpiresIn),
		refreshedAt:  time.Now().UTC(),
	}
	if trimmed := strings.TrimSpace(clientID); trimmed != "" {
		tokenInfo.ClientID = trimmed
	}

	if userInfo != nil {
		tokenInfo.Email = userInfo.Email
		tokenInfo.ChatGPTAccountID = userInfo.ChatGPTAccountID
		tokenInfo.ChatGPTUserID = userInfo.ChatGPTUserID
		tokenInfo.OrganizationID = userInfo.OrganizationID
		tokenInfo.PlanType = userInfo.PlanType
		tokenInfo.SubscriptionExpiresAt = userInfo.SubscriptionExpiresAt
		tokenInfo.subscriptionExpiryFromIDToken = userInfo.SubscriptionExpiresAt != ""
	}

	// Refresh happens on every token expiry; the official CLI sends nothing
	// besides POST /oauth/token. The web accounts/check + subscriptions +
	// training calls run at most once a day per ChatGPT account here.
	if shouldEnrichOpenAITokenOnRefresh(tokenInfo, time.Now()) {
		s.enrichTokenInfo(ctx, tokenInfo, proxyURL)
	}

	return tokenInfo, nil
}

// openAIRefreshEnrichInterval bounds how often a token refresh also runs the
// chatgpt.com web calls in enrichTokenInfo.
const openAIRefreshEnrichInterval = 24 * time.Hour

var openAIRefreshEnrichLast sync.Map // enrich key -> time.Time

// shouldEnrichOpenAITokenOnRefresh reports whether this refresh should run the
// web enrichment calls, recording the attempt.
func shouldEnrichOpenAITokenOnRefresh(tokenInfo *OpenAITokenInfo, now time.Time) bool {
	if tokenInfo == nil {
		return false
	}
	key := strings.TrimSpace(tokenInfo.ChatGPTAccountID) + "|" + strings.TrimSpace(tokenInfo.ChatGPTUserID)
	if key == "|" {
		return true
	}
	if last, ok := openAIRefreshEnrichLast.Load(key); ok {
		if t, ok := last.(time.Time); ok && now.Sub(t) < openAIRefreshEnrichInterval {
			return false
		}
	}
	openAIRefreshEnrichLast.Store(key, now)
	return true
}

// JWT claims are used only as a refresh scheduling hint, never as proof of
// identity. Official refresh responses need not include expires_in.
func openAIRefreshedTokenExpiresAt(accessToken string, expiresIn int64) int64 {
	parts := strings.Split(accessToken, ".")
	if len(parts) == 3 {
		payload, err := base64.RawURLEncoding.DecodeString(parts[1])
		var claims struct {
			ExpiresAt int64 `json:"exp"`
		}
		if err == nil && json.Unmarshal(payload, &claims) == nil && claims.ExpiresAt > 0 {
			return claims.ExpiresAt
		}
	}
	if expiresIn > 0 {
		return time.Now().Unix() + expiresIn
	}
	return 0
}

func openAIAccessTokenExpiresAt(account *Account) *time.Time {
	if expiresAt := openAIRefreshedTokenExpiresAt(account.GetOpenAIAccessToken(), 0); expiresAt > 0 {
		expiry := time.Unix(expiresAt, 0)
		return &expiry
	}
	return account.GetCredentialAsTime("expires_at")
}

// enrichTokenInfo 通过 ChatGPT backend-api 补全 tokenInfo 并设置隐私（best-effort）。
// 从 accounts/check 获取最新 plan_type、subscription_expires_at、email，
// 然后尝试关闭训练数据共享。适用于所有获取/刷新 token 的路径。
func (s *OpenAIOAuthService) enrichTokenInfo(ctx context.Context, tokenInfo *OpenAITokenInfo, proxyURL string) {
	if tokenInfo.AccessToken == "" || s.privacyClientFactory == nil {
		return
	}
	fallbackExpiresAt, fallbackPlan := tokenInfo.SubscriptionExpiresAt, tokenInfo.PlanType
	fallbackFromIDToken := tokenInfo.subscriptionExpiryFromIDToken
	fallbackIsDelinquent := tokenInfo.SubscriptionIsDelinquent
	tokenInfo.SubscriptionExpiresAt = ""
	tokenInfo.SubscriptionIsDelinquent = nil
	tokenInfo.subscriptionExpiryFromIDToken = false

	// 从 access_token JWT 中提取 orgID（poid），用于匹配正确的账号
	orgID := tokenInfo.OrganizationID
	if orgID == "" {
		if atClaims, err := openai.DecodeIDToken(tokenInfo.AccessToken); err == nil && atClaims.OpenAIAuth != nil {
			orgID = atClaims.OpenAIAuth.POID
		}
	}
	// accounts/check 命中的记录不属于个人账号时，必须改用个人订阅端点拿到期时间，
	// 否则会把 workspace 权益的 expires_at 当成个人订阅到期日展示。
	forcePersonalSubscriptionLookup := false
	if info := fetchChatGPTAccountInfo(ctx, s.privacyClientFactory, tokenInfo.AccessToken, proxyURL, orgID); info != nil {
		// chatgpt_plan_type from the ID token is the canonical personal-plan value.
		// accounts/check is a multi-account/workspace endpoint; inactive team or
		// business workspaces can otherwise overwrite Pro/Free with internal
		// workspace billing plan names such as self_serve_business_usage_based.
		appliedAccountInfoPlanType := shouldApplyChatGPTAccountInfoPlanType(tokenInfo.PlanType, info.PlanType) &&
			(!isOpenAIFreePlanType(info.PlanType) || chatGPTAccountInfoBelongsToTokenAccount(tokenInfo, info))
		if appliedAccountInfoPlanType {
			tokenInfo.PlanType = info.PlanType
		} else if tokenInfo.ChatGPTAccountID != "" && strings.EqualFold(tokenInfo.ChatGPTAccountID, info.AccountID) {
			// A confirmed personal account may have renewed onto a different plan.
			// Keep specific Pro tiers when the web endpoint only reports generic Pro.
			family := func(plan string) string {
				switch NormalizeAccountPlanType(plan) {
				case "pro", "chatgptpro", "prolite", "promax", "pro500":
					return "pro"
				case "plus":
					return "plus"
				case "free":
					return "free"
				default:
					return ""
				}
			}
			if current, candidate := family(tokenInfo.PlanType), family(info.PlanType); current != "" && candidate != "" && current != candidate {
				tokenInfo.PlanType = info.PlanType
			}
		}
		// plan_type 与 subscription_expires_at 必须描述同一份订阅。套餐取自
		// accounts/check 时，到期时间跟着取同一条记录；套餐保留了 JWT 里的个人值时，
		// 只有该记录确实就是个人账号才能用它的 entitlement.expires_at——poid 指向的
		// 默认 Personal workspace 与 chatgpt_account_id 可以是两个不同的标识，
		// 混用会显示成「个人 Pro + workspace 到期时间」。
		if info.SubscriptionExpiresAt != "" {
			if appliedAccountInfoPlanType || chatGPTAccountInfoBelongsToTokenAccount(tokenInfo, info) {
				tokenInfo.SubscriptionExpiresAt = info.SubscriptionExpiresAt
				tokenInfo.SubscriptionIsDelinquent = info.SubscriptionIsDelinquent
			} else {
				forcePersonalSubscriptionLookup = true
			}
		}
		if tokenInfo.Email == "" && info.Email != "" {
			tokenInfo.Email = info.Email
		}
	}
	if forcePersonalSubscriptionLookup || strings.TrimSpace(tokenInfo.SubscriptionExpiresAt) == "" {
		if expiresAt := fetchChatGPTSubscriptionExpiresAt(ctx, s.privacyClientFactory, tokenInfo.AccessToken, proxyURL, resolveChatGPTSubscriptionAccountID(tokenInfo, orgID)); expiresAt != "" {
			tokenInfo.SubscriptionExpiresAt = expiresAt
		}
	}
	if tokenInfo.SubscriptionExpiresAt == "" && tokenInfo.PlanType == fallbackPlan {
		tokenInfo.SubscriptionExpiresAt = fallbackExpiresAt
		tokenInfo.subscriptionExpiryFromIDToken = fallbackFromIDToken
		tokenInfo.SubscriptionIsDelinquent = fallbackIsDelinquent
	}

	// 尝试设置隐私（关闭训练数据共享），best-effort
	tokenInfo.PrivacyMode = disableOpenAITraining(ctx, s.privacyClientFactory, tokenInfo.AccessToken, proxyURL)
}

func shouldApplyChatGPTAccountInfoPlanType(current, candidate string) bool {
	return strings.TrimSpace(candidate) != "" && strings.TrimSpace(current) == ""
}

// chatGPTAccountInfoBelongsToTokenAccount 判断 accounts/check 命中的那条记录是不是
// token 自己的个人 ChatGPT 账号。两侧任一缺 ID 时无法区分，返回 true 保持既有行为。
func chatGPTAccountInfoBelongsToTokenAccount(tokenInfo *OpenAITokenInfo, info *ChatGPTAccountInfo) bool {
	personalID := strings.TrimSpace(tokenInfo.ChatGPTAccountID)
	sourceID := strings.TrimSpace(info.AccountID)
	if personalID == "" || sourceID == "" {
		return true
	}
	return strings.EqualFold(personalID, sourceID)
}

func resolveChatGPTSubscriptionAccountID(tokenInfo *OpenAITokenInfo, orgID string) string {
	for _, candidate := range []string{
		tokenInfo.ChatGPTAccountID,
		tokenInfo.OrganizationID,
		orgID,
	} {
		if trimmed := strings.TrimSpace(candidate); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

// RefreshAccountToken refreshes token for an OpenAI OAuth account
func (s *OpenAIOAuthService) RefreshAccountToken(ctx context.Context, account *Account) (*OpenAITokenInfo, error) {
	if account.Platform != PlatformOpenAI {
		return nil, infraerrors.New(http.StatusBadRequest, "OPENAI_OAUTH_INVALID_ACCOUNT", "account is not an OpenAI account")
	}
	if account.Type != AccountTypeOAuth {
		return nil, infraerrors.New(http.StatusBadRequest, "OPENAI_OAUTH_INVALID_ACCOUNT_TYPE", "account is not an OAuth account")
	}

	var proxyURL string
	_, hasRequestRoute := openAIRequestProxyFromContext(ctx, account.ID)
	if account.RequireInitialProxy() {
		var err error
		proxyURL, err = resolveInitialProxy(ctx, account, s.proxyRepo)
		if err != nil {
			return nil, err
		}
	} else if account.OpenAIRequestProxyEnabled() || hasRequestRoute {
		var err error
		proxyURL, err = resolveOpenAIMaintenanceProxy(ctx, account, s.proxyRepo)
		if err != nil {
			return nil, err
		}
	} else if account.ProxyID != nil && s.proxyRepo != nil {
		proxy, err := s.proxyRepo.GetByID(ctx, *account.ProxyID)
		if err == nil && proxy != nil {
			proxyURL = proxy.URL()
		}
	}
	if route, ok := ctx.Value(openAICooldownAuthProbeKey{}).(openAIAuthProbeProxy); ok &&
		(route.proxyID != valueOrZero(account.ProxyID) || route.proxyURL != proxyURL) {
		return nil, errors.New("OpenAI cooldown auth probe proxy changed before token refresh")
	}

	accessToken := account.GetCredential("access_token")
	if account.IsOpenAIPersonalAccessToken() {
		if accessToken == "" {
			return nil, infraerrors.New(http.StatusBadRequest, "OPENAI_CODEX_PAT_REQUIRED", "access token is required")
		}
		return s.ValidateCodexPersonalAccessToken(ctx, accessToken, proxyURL)
	}

	refreshToken := account.GetCredential("refresh_token")
	if refreshToken == "" {
		if accessToken != "" {
			tokenInfo := &OpenAITokenInfo{
				AccessToken:              accessToken,
				RefreshToken:             "",
				IDToken:                  account.GetCredential("id_token"),
				ClientID:                 account.GetCredential("client_id"),
				Email:                    account.GetCredential("email"),
				ChatGPTAccountID:         account.GetCredential("chatgpt_account_id"),
				ChatGPTUserID:            account.GetCredential("chatgpt_user_id"),
				OrganizationID:           account.GetCredential("organization_id"),
				PlanType:                 account.GetCredential("plan_type"),
				SubscriptionExpiresAt:    account.GetSubscriptionExpiresAt(),
				SubscriptionIsDelinquent: account.GetSubscriptionIsDelinquent(),
			}
			if expiresAt := account.GetCredentialAsTime("expires_at"); expiresAt != nil {
				tokenInfo.ExpiresAt = expiresAt.Unix()
				tokenInfo.ExpiresIn = int64(time.Until(*expiresAt).Seconds())
			}
			s.enrichTokenInfo(ctx, tokenInfo, proxyURL)
			return tokenInfo, nil
		}
		return nil, infraerrors.New(http.StatusBadRequest, "OPENAI_OAUTH_NO_REFRESH_TOKEN", "no refresh token available")
	}

	if account.GetCredential("oauth_client_registration") == openai.KeyPouchClientRegistration {
		clientID := account.GetCredential("client_id")
		response, err := openai.RefreshKeyPouchGrant(ctx, clientID, refreshToken, proxyURL)
		if err != nil {
			return nil, err
		}
		email, workspace, user := account.GetCredential("email"), account.GetCredential("chatgpt_account_id"), account.GetCredential("chatgpt_user_id")
		if response.IDToken != "" {
			claims, e := openai.DecodeKeyPouchCredentialClaims(response.IDToken)
			if e != nil || !claims.AgreesWith(email, workspace, user) {
				return nil, KeyPouchIdentityConflict
			}
		}
		if access, e := openai.DecodeKeyPouchCredentialClaims(response.AccessToken); e == nil && !access.AgreesWith(email, workspace, user) {
			return nil, KeyPouchIdentityConflict
		}
		// Identity fields verified during consent stay attached to this grant.
		return &OpenAITokenInfo{AccessToken: response.AccessToken, RefreshToken: response.RefreshToken,
			ClientID: clientID, ExpiresIn: int64(response.ExpiresIn),
			ExpiresAt: openAIRefreshedTokenExpiresAt(response.AccessToken, int64(response.ExpiresIn)), refreshedAt: time.Now().UTC()}, nil
	}

	ctx = openai.WithCodexAuthAccount(ctx, account.ID)
	ctx = WithCodexAuxiliaryAccount(ctx, account)
	if profile, ok := resolveCodexDeviceProfile(account); ok {
		ctx = openai.WithCodexClientUserAgent(ctx, profile.UserAgent)
	}
	clientID := account.GetCredential("client_id")
	info, err := s.RefreshTokenWithClientID(ctx, refreshToken, proxyURL, clientID)
	s.refreshRecorderMu.RLock()
	recorder := s.refreshFailureRecorder
	s.refreshRecorderMu.RUnlock()
	if err != nil && !errors.Is(err, errCodexRefreshAlreadyClaimed) && recorder != nil && !account.IsCredentialShadow() {
		// This is an observed failed attempt, not a claim about the final
		// background retry outcome or the account's present health.
		at := time.Now()
		failure := refreshOperationFailure(err, &at)
		persistCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		defer cancel()
		if recordErr := recorder.RecordRefreshFailure(persistCtx, account.ID, failure.Code, at); recordErr != nil {
			slog.Warn("credential_operation_refresh_failure_save_failed", "account_id", account.ID)
		}
	}
	if err != nil {
		return nil, err
	}
	// A throttled or failed web lookup must not replace a saved subscription
	// date with a potentially older ID-token snapshot of the same subscription.
	if info.subscriptionExpiryFromIDToken &&
		strings.EqualFold(strings.TrimSpace(info.ChatGPTAccountID), strings.TrimSpace(account.GetCredential("chatgpt_account_id"))) &&
		strings.EqualFold(strings.TrimSpace(info.PlanType), strings.TrimSpace(account.GetCredential("plan_type"))) {
		if existing := strings.TrimSpace(account.GetCredential("subscription_expires_at")); existing != "" {
			info.SubscriptionExpiresAt = existing
			info.SubscriptionIsDelinquent = account.GetSubscriptionIsDelinquent()
			info.subscriptionExpiryFromIDToken = false
		}
	}
	return info, nil
}

func (s *OpenAIOAuthService) retireAccountAuthClient(ctx context.Context, account *Account) {
	if s == nil || !canRecoverOpenAIOAuth(account) {
		return
	}
	client, ok := s.oauthClient.(interface {
		RetireAuthClient(context.Context, string, string)
	})
	if !ok {
		return
	}
	ctx = openai.WithCodexAuthAccount(ctx, account.ID)
	if profile, ok := resolveCodexDeviceProfile(account); ok {
		ctx = openai.WithCodexClientUserAgent(ctx, profile.UserAgent)
	}
	client.RetireAuthClient(ctx, account.GetOpenAIRefreshToken(), account.GetCredential("client_id"))
}

// AuthCredentialsPersisted publishes a new managed OAuth auth state only after
// its durable write commits. A failed or rolled-back update keeps the old client.
func (s *OpenAIOAuthService) AuthCredentialsPersisted(ctx context.Context, previous *Account) {
	if s == nil || !canRecoverOpenAIOAuth(previous) {
		return
	}
	snapshot := snapshotOAuthRefreshAccount(previous)
	AfterAccountCommit(ctx, func(committed context.Context) {
		s.retireAccountAuthClient(committed, snapshot)
	})
}

// BuildAccountCredentials builds credentials map from token info
func (s *OpenAIOAuthService) BuildAccountCredentials(tokenInfo *OpenAITokenInfo) map[string]any {
	creds := make(map[string]any)
	if strings.TrimSpace(tokenInfo.AccessToken) != "" {
		creds["access_token"] = tokenInfo.AccessToken
		if !tokenInfo.refreshedAt.IsZero() {
			creds["last_refresh"] = tokenInfo.refreshedAt.Format(time.RFC3339Nano)
		}
	}
	if tokenInfo.ExpiresAt > 0 {
		creds["expires_at"] = time.Unix(tokenInfo.ExpiresAt, 0).Format(time.RFC3339)
	}
	// 仅在刷新响应返回了新的 refresh_token 时才更新，防止用空值覆盖已有令牌
	if strings.TrimSpace(tokenInfo.RefreshToken) != "" {
		creds["refresh_token"] = tokenInfo.RefreshToken
	}

	if tokenInfo.IDToken != "" {
		creds["id_token"] = tokenInfo.IDToken
	}
	if tokenInfo.Email != "" {
		creds["email"] = tokenInfo.Email
	}
	if tokenInfo.ChatGPTAccountID != "" {
		creds["chatgpt_account_id"] = tokenInfo.ChatGPTAccountID
	}
	if tokenInfo.ChatGPTUserID != "" {
		creds["chatgpt_user_id"] = tokenInfo.ChatGPTUserID
	}
	if tokenInfo.OrganizationID != "" {
		creds["organization_id"] = tokenInfo.OrganizationID
	}
	if tokenInfo.PlanType != "" {
		creds["plan_type"] = tokenInfo.PlanType
	}
	if tokenInfo.SubscriptionExpiresAt != "" {
		creds["subscription_expires_at"] = tokenInfo.SubscriptionExpiresAt
		// Keep the state paired with its date; nil clears a previous snapshot's flag.
		creds["subscription_is_delinquent"] = nil
		if tokenInfo.SubscriptionIsDelinquent != nil {
			creds["subscription_is_delinquent"] = *tokenInfo.SubscriptionIsDelinquent
		}
	}
	if strings.TrimSpace(tokenInfo.ClientID) != "" {
		creds["client_id"] = strings.TrimSpace(tokenInfo.ClientID)
	}
	if tokenInfo.AuthMode == OpenAIAuthModePersonalAccessToken {
		creds[openAIAuthModeCredentialKey] = OpenAIAuthModePersonalAccessToken
		creds[openAIAuthModeLegacyCredentialKey] = "personal_access_token"
		creds["token_type"] = "Bearer"
		creds["chatgpt_account_is_fedramp"] = tokenInfo.ChatGPTAccountFedRAMP
	} else if tokenInfo.ChatGPTAccountFedRAMP {
		creds["chatgpt_account_is_fedramp"] = true
	}

	return NormalizeOpenAIPersonalAccessTokenCredentials(nil, tokenInfo, creds)
}

// CleanupSessions removes expired pending sessions from the request-serving store.
func (s *OpenAIOAuthService) CleanupSessions(ctx context.Context) error {
	if s == nil || s.sessionStore == nil {
		return nil
	}
	return s.sessionStore.CleanupExpiredSessions(ctx)
}

// Stop is retained for compatibility; session cleanup is owned by the worker runtime.
func (s *OpenAIOAuthService) Stop() {
	if s != nil && s.sessionStore != nil {
		s.sessionStore.Stop()
	}
}

func normalizeOpenAIOAuthPlatform(platform string) string {
	return openai.OAuthPlatformOpenAI
}
