package service

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/adminaccess"
	"github.com/Wei-Shaw/sub2api/internal/pkg/codextransport"
	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/imroc/req/v3"
)

// Endpoints used by the OpenAI/ChatGPT/Codex quota query and reset feature.
const (
	chatGPTUsageURL            = "https://chatgpt.com/backend-api/wham/usage"
	chatGPTRateLimitCreditsURL = "https://chatgpt.com/backend-api/wham/rate-limit-reset-credits"
	chatGPTRateLimitResetURL   = "https://chatgpt.com/backend-api/wham/rate-limit-reset-credits/consume"
	openaiQuotaUpstreamTimeout = 20 * time.Second
	openaiQuotaResetCreditsKey = "codex_reset_credit_snapshot"
	openaiQuotaCreditsKey      = "codex_credits_snapshot"
)

// OpenAIRateLimitWindow describes a single rate-limit window returned by
// /wham/usage. The upstream returns an explicit `null` window when the slot
// is unused, so consumers should treat a nil pointer as "no data".
type OpenAIRateLimitWindow struct {
	UsedPercent        float64 `json:"used_percent"`
	LimitWindowSeconds int64   `json:"limit_window_seconds"`
	ResetAfterSeconds  int64   `json:"reset_after_seconds"`
	ResetAt            int64   `json:"reset_at"`
	missingUsedPercent bool
	missingResetAfter  bool
}

// A partial upstream window can omit a percentage or reset deadline. Keep
// that distinct from an observed 0% or a window that actually resets now.
func (w *OpenAIRateLimitWindow) UnmarshalJSON(data []byte) error {
	var fields struct {
		UsedPercent        *float64 `json:"used_percent"`
		LimitWindowSeconds int64    `json:"limit_window_seconds"`
		ResetAfterSeconds  *int64   `json:"reset_after_seconds"`
		ResetAt            int64    `json:"reset_at"`
	}
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	*w = OpenAIRateLimitWindow{
		LimitWindowSeconds: fields.LimitWindowSeconds, ResetAt: fields.ResetAt,
		missingUsedPercent: fields.UsedPercent == nil, missingResetAfter: fields.ResetAfterSeconds == nil,
	}
	if fields.UsedPercent != nil {
		w.UsedPercent = *fields.UsedPercent
	}
	if fields.ResetAfterSeconds != nil {
		w.ResetAfterSeconds = *fields.ResetAfterSeconds
	}
	return nil
}

// OpenAIRateLimit is a rate-limit envelope (primary + optional secondary window).
type OpenAIRateLimit struct {
	Allowed             bool                   `json:"allowed"`
	LimitReached        bool                   `json:"limit_reached"`
	PrimaryWindow       *OpenAIRateLimitWindow `json:"primary_window,omitempty"`
	SecondaryWindow     *OpenAIRateLimitWindow `json:"secondary_window,omitempty"`
	missingLimitReached bool
}

func (r *OpenAIRateLimit) UnmarshalJSON(data []byte) error {
	type rateLimit OpenAIRateLimit
	var fields struct {
		rateLimit
		LimitReached *bool `json:"limit_reached"`
	}
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	*r = OpenAIRateLimit(fields.rateLimit)
	r.missingLimitReached = fields.LimitReached == nil
	if fields.LimitReached != nil {
		r.LimitReached = *fields.LimitReached
	}
	return nil
}

// OpenAIAdditionalRateLimit describes a per-feature rate limit.
type OpenAIAdditionalRateLimit struct {
	LimitName      string           `json:"limit_name"`
	MeteredFeature string           `json:"metered_feature"`
	RateLimit      *OpenAIRateLimit `json:"rate_limit,omitempty"`
}

// OpenAIRateLimitResetCreditDetail is the sanitized metadata surfaced for one
// available reset credit. Do not add upstream ids or tokens here.
type OpenAIRateLimitResetCreditDetail struct {
	ExpiresAt string `json:"expires_at,omitempty"`
}

// OpenAIRateLimitResetCredits captures the "available_count" surfaced for the
// rate_limit_reset_credit grant type, which the reset action consumes.
type OpenAIRateLimitResetCredits struct {
	AvailableCount int                                `json:"available_count"`
	Credits        []OpenAIRateLimitResetCreditDetail `json:"credits,omitempty"`
	FetchedAt      int64                              `json:"fetched_at,omitempty"`
	QueryStartedAt int64                              `json:"query_started_at_us,omitempty"`
}

// OpenAICredits is the spendable Codex credit balance from /wham/usage.
// It is separate from reset credits. Upstream represents the balance as a
// nullable decimal string; keep that representation to preserve precision.
// Source: Codex 41ece455b7fa, codex-backend-openapi-models/src/models/credit_status_details.rs.
type OpenAICredits struct {
	HasCredits bool    `json:"has_credits"`
	Unlimited  bool    `json:"unlimited"`
	Balance    *string `json:"balance"`
}

type openAICreditsSnapshot struct {
	Credits        *OpenAICredits `json:"credits"`
	FetchedAt      int64          `json:"fetched_at"`
	QueryStartedAt int64          `json:"query_started_at_us,omitempty"`
}

// OpenAIQuotaUsage is the typed projection of /wham/usage we expose to the UI.
// Fields not relevant to the quota card are intentionally omitted to keep the
// surface narrow; full upstream payload preservation is unnecessary.
type OpenAIQuotaUsage struct {
	UserID                string                       `json:"user_id,omitempty"`
	AccountID             string                       `json:"account_id,omitempty"`
	Email                 string                       `json:"email,omitempty"`
	PlanType              string                       `json:"plan_type,omitempty"`
	RateLimit             *OpenAIRateLimit             `json:"rate_limit,omitempty"`
	AdditionalRateLimits  []OpenAIAdditionalRateLimit  `json:"additional_rate_limits,omitempty"`
	RateLimitResetCredits *OpenAIRateLimitResetCredits `json:"rate_limit_reset_credits,omitempty"`
	Credits               *OpenAICredits               `json:"credits,omitempty"`
	FetchedAt             int64                        `json:"fetched_at"`
	QueryStartedAt        int64                        `json:"query_started_at_us,omitempty"`
	autoResetCandidates   []openAIAutoResetCreditCandidate
	quotaCooldownAt       time.Time
	freePlanObserved      bool
}

func (u *OpenAIQuotaUsage) creditsSnapshot() openAICreditsSnapshot {
	return openAICreditsSnapshot{Credits: u.Credits, FetchedAt: u.FetchedAt, QueryStartedAt: u.QueryStartedAt}
}

func (u *OpenAIQuotaUsage) usageSnapshotUpdates() map[string]any {
	updates := buildOpenAIQuotaUsageWindowUpdates(u, time.Now())
	if updates == nil {
		updates = make(map[string]any)
	}
	updates[openaiQuotaCreditsKey] = u.creditsSnapshot()
	return updates
}

// OpenAIQuotaResetCredit captures the redeemed credit metadata returned by the
// reset endpoint.
type OpenAIQuotaResetCredit struct {
	ID              string `json:"id,omitempty"`
	ResetType       string `json:"reset_type,omitempty"`
	Status          string `json:"status,omitempty"`
	GrantedAt       string `json:"granted_at,omitempty"`
	ExpiresAt       string `json:"expires_at,omitempty"`
	RedeemStartedAt string `json:"redeem_started_at,omitempty"`
	RedeemedAt      string `json:"redeemed_at,omitempty"`
}

// OpenAIQuotaResetResult is the typed projection of /wham/rate-limit-reset-credits/consume.
// The inner Credit also carries `redeemed_at` (RFC3339 string); we deliberately do
// NOT add a top-level redeemed_at to avoid ambiguity with the nested field.
type OpenAIQuotaResetResult struct {
	Code         string                  `json:"code"`
	Credit       *OpenAIQuotaResetCredit `json:"credit,omitempty"`
	WindowsReset int                     `json:"windows_reset"`
}

// OpenAIQuotaService queries and consumes ChatGPT/Codex rate-limit reset credits
// for OpenAI OAuth accounts. It reuses the privacy client factory so all calls
// flow through the impersonated HTTP client (Cloudflare-friendly TLS fingerprint).
type OpenAIQuotaService struct {
	accountRepo          AccountRepository
	proxyRepo            ProxyRepository
	tokenProvider        *OpenAITokenProvider
	privacyClientFactory PrivacyClientFactory
	referralClient       OpenAIReferralClient
	agentIdentityTaskMu  sync.Mutex
	agentIdentityWS      agentIdentityWSConnectionInvalidator
}

// NewOpenAIQuotaService constructs a quota service. token provider is required —
// it ensures we always invoke upstream with a valid (refreshed-if-needed)
// access_token, sharing the same refresh/locking machinery used by the gateway.
func NewOpenAIQuotaService(
	accountRepo AccountRepository,
	proxyRepo ProxyRepository,
	tokenProvider *OpenAITokenProvider,
	privacyClientFactory PrivacyClientFactory,
	referralClient OpenAIReferralClient,
) *OpenAIQuotaService {
	return &OpenAIQuotaService{
		accountRepo:          accountRepo,
		proxyRepo:            proxyRepo,
		tokenProvider:        tokenProvider,
		privacyClientFactory: privacyClientFactory,
		referralClient:       referralClient,
	}
}

type openAIQuotaJobKey struct{}

func withOpenAIQuotaJob(ctx context.Context, job string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, openAIQuotaJobKey{}, job)
}

// QueryUsage fetches the latest rate-limit/usage snapshot for the given OpenAI
// OAuth account. Returns infraerrors so the handler layer can map them to
// stable error codes / HTTP statuses.
func (s *OpenAIQuotaService) QueryUsage(ctx context.Context, accountID int64) (*OpenAIQuotaUsage, error) {
	return s.queryUsage(ctx, accountID, false)
}

func (s *OpenAIQuotaService) queryUsageForRefresh(ctx context.Context, accountID int64) (*OpenAIQuotaUsage, error) {
	return s.queryUsage(ctx, accountID, true)
}

func (s *OpenAIQuotaService) queryUsage(ctx context.Context, accountID int64, observeFreePlan bool) (*OpenAIQuotaUsage, error) {
	// A slow poll can finish after a manual refresh or a post-redemption read.
	// Both observations use the same start time to order their writes.
	queryStartedAt := time.Now().UnixMicro()
	preparedAccount, err := s.loadQuotaAccount(ctx, accountID)
	if err != nil {
		return nil, err
	}
	accessToken, chatGPTAccountID, proxyURL, fedRAMP, err := s.prepareUpstreamCallForAccount(ctx, preparedAccount)
	if err != nil {
		return nil, err
	}
	proxyID := valueOrZero(preparedAccount.ProxyID)

	client, err := s.privacyClientFactory(proxyURL)
	if err != nil {
		return nil, infraerrors.Newf(http.StatusBadGateway, "OPENAI_QUOTA_CLIENT_ERROR", "failed to build upstream client: %v", err)
	}

	callCtx, cancel := context.WithTimeout(WithCodexAuxiliaryAccount(ctx, preparedAccount), openaiQuotaUpstreamTimeout)
	defer cancel()
	account, _ := s.accountRepo.GetByID(ctx, accountID)
	agentIdentity := account != nil && account.IsOpenAIAgentIdentity()
	var attempted *Account
	if observeFreePlan && adminaccess.FromContext(ctx) == nil && account != nil && account.IsOpenAIOAuth() && !agentIdentity &&
		accessToken == account.GetOpenAIAccessToken() && chatGPTAccountID == openAIQuotaChatGPTAccountID(account) &&
		proxyID == valueOrZero(account.ProxyID) && fedRAMP == account.IsChatGPTAccountFedRAMP() {
		// Token acquisition can rotate credentials. Use the snapshot that matches the request.
		attempted = snapshotOAuthRefreshAccount(account)
	}

	var payload OpenAIQuotaUsage
	for recovered := false; ; {
		quotaHeaders, expectedTaskID, readCtx, headerErr := s.codexQuotaReadHeaders(callCtx, accountID, accessToken, chatGPTAccountID, fedRAMP)
		if headerErr != nil {
			return nil, infraerrors.Newf(http.StatusBadGateway, "OPENAI_QUOTA_AUTH_FAILED", "failed to build upstream authentication: %v", headerErr)
		}
		request := client.R().
			SetContext(readCtx).
			SetHeaders(quotaHeaders).
			SetSuccessResult(&payload)
		resp, err := request.Get(chatGPTUsageURL)
		if err != nil {
			return nil, infraerrors.Newf(http.StatusBadGateway, "OPENAI_QUOTA_REQUEST_FAILED", "upstream request failed: %v", err)
		}
		if !resp.IsSuccessState() {
			if agentIdentity && !recovered && isAgentIdentityTaskInvalidHTTPResponse(resp.StatusCode, []byte(resp.String())) {
				recovered = true
				if err := s.recoverAgentIdentityTask(ctx, accountID, expectedTaskID); err != nil {
					return nil, infraerrors.Newf(http.StatusBadGateway, "OPENAI_QUOTA_AUTH_FAILED", "agent identity task recovery failed: %v", err)
				}
				continue
			}
			status := resp.StatusCode
			if job, ok := ctx.Value(openAIQuotaJobKey{}).(string); ok {
				slog.Warn("openai_quota_query_failed", "account_id", accountID, "status", status, "source", job)
				return nil, infraerrors.Newf(mapUpstreamStatus(status), "OPENAI_QUOTA_UPSTREAM_ERROR", "upstream returned %d", status)
			}
			body := truncate(s.redactQuotaErrorBody(ctx, accountID, resp.String()), 240)
			slog.Warn("openai_quota_query_failed", "account_id", accountID, "status", status, "body", body)
			return nil, infraerrors.Newf(mapUpstreamStatus(status), "OPENAI_QUOTA_UPSTREAM_ERROR", "upstream returned %d: %s", status, body)
		}
		// Older quota payloads omit account_id. Require the stored ChatGPT workspace in that case.
		if attempted != nil && isOpenAIFreePlanType(payload.PlanType) && firstNonEmpty(payload.AccountID, attempted.GetChatGPTAccountID()) == chatGPTAccountID &&
			sameOpenAIResponsesAuthAttempt(request.RawRequest, resp.Response.Request, "Bearer "+accessToken) &&
			resp.Response.Request.Header.Get("ChatGPT-Account-Id") == chatGPTAccountID {
			if _, err := applyOpenAIFreePlanObservation(ctx, s.accountRepo, attempted); err != nil {
				return nil, infraerrors.New(http.StatusInternalServerError, "OPENAI_QUOTA_FREE_PLAN_WRITE_FAILED", "failed to save the Free plan observation").WithCause(err)
			}
			// Skip credit reads and quota recovery for the observed Free credential.
			payload.freePlanObserved = true
		}
		break
	}

	payload.QueryStartedAt = queryStartedAt
	payload.FetchedAt = time.Now().Unix()
	if payload.freePlanObserved {
		return &payload, nil
	}
	if account != nil && account.IsOpenAIOAuth() && account.RateLimitedAt != nil && account.RateLimitResetAt != nil && account.RateLimitResetAt.After(time.Now()) {
		payload.quotaCooldownAt = *account.RateLimitedAt
	}
	details := s.queryResetCreditDetails(callCtx, client, accessToken, chatGPTAccountID, fedRAMP, accountID)
	if details != nil {
		payload.autoResetCandidates = details.AutoResetCandidates
		hasDetailCount := details.AvailableCount != nil
		if payload.RateLimitResetCredits == nil {
			payload.RateLimitResetCredits = &OpenAIRateLimitResetCredits{}
		}
		if details.CreditListPresent {
			payload.RateLimitResetCredits.Credits = details.Credits
		}
		switch {
		case hasDetailCount:
			payload.RateLimitResetCredits.AvailableCount = *details.AvailableCount
		case details.CreditListPresent:
			payload.RateLimitResetCredits.AvailableCount = details.AvailableCreditCount
		}
	}
	if credits := payload.RateLimitResetCredits; credits != nil {
		credits.FetchedAt = payload.FetchedAt
		credits.QueryStartedAt = queryStartedAt
	}
	return &payload, nil
}

// RefreshQuotaSnapshots saves all quota data from one scheduled read. If
// card details are unavailable, the balance and observed windows still update.
func (s *OpenAIQuotaService) RefreshQuotaSnapshots(ctx context.Context, accountID int64) error {
	usage, err := s.queryUsageForRefresh(withOpenAIQuotaJob(ctx, "quota_refresh"), accountID)
	if err != nil {
		return err
	}
	if usage.freePlanObserved {
		return nil
	}
	return s.cacheResetCreditsSnapshot(ctx, accountID, usage.RateLimitResetCredits, usage)
}

// CacheResetCreditsSnapshot persists a complete reset-credit snapshot after an
// explicit UI refresh. The snapshot is written to the account that was queried
// so each row caches exactly what its own card renders.
//
// Missing expiration details leave the old cache intact:
// a snapshot claiming N>0 available credits without their expiration timestamps
// cannot be aged out by readers, so it would keep showing (and offering to
// consume) credits that already expired. Callers must treat this rejection as a
// partial success — the upstream read itself is still valid.
func (s *OpenAIQuotaService) CacheResetCreditsSnapshot(ctx context.Context, accountID int64, credits *OpenAIRateLimitResetCredits) error {
	return s.cacheResetCreditsSnapshot(ctx, accountID, credits, nil)
}

// CacheCreditsSnapshot stores the balance and any observed windows from a
// manual refresh independently of reset-credit expiration details.
func (s *OpenAIQuotaService) CacheCreditsSnapshot(ctx context.Context, accountID int64, usage *OpenAIQuotaUsage) error {
	if err := scopedAccountIDAccess(ctx, s.accountRepo, accountID, scopedAccountOperation(ctx, "openai.quota.read")); err != nil {
		return err
	}
	if usage == nil {
		return infraerrors.New(http.StatusBadGateway, "OPENAI_QUOTA_EMPTY_USAGE", "openai quota query returned an empty result")
	}
	if err := s.saveQuotaSnapshot(ctx, accountID, usage.usageSnapshotUpdates(), usage); err != nil {
		return infraerrors.New(http.StatusInternalServerError, "OPENAI_QUOTA_CACHE_WRITE_FAILED", "failed to cache Codex credits").WithCause(err)
	}
	return nil
}

// CachePostResetSnapshot persists the credits and usage windows observed after a reset.
func (s *OpenAIQuotaService) CachePostResetSnapshot(ctx context.Context, accountID int64, usage *OpenAIQuotaUsage) error {
	ctx = WithScopedAdminAccountOperation(ctx, "openai.quota.reset")
	if usage == nil {
		return s.cacheResetCreditsSnapshot(ctx, accountID, nil, nil)
	}
	return s.cacheResetCreditsSnapshot(ctx, accountID, usage.RateLimitResetCredits, usage)
}

func addResetCreditsSnapshot(updates map[string]any, credits *OpenAIRateLimitResetCredits) error {
	if credits == nil || (credits.AvailableCount > 0 && len(credits.Credits) == 0) {
		return infraerrors.New(
			http.StatusBadGateway,
			"OPENAI_QUOTA_RESET_CREDITS_REFRESH_FAILED",
			"failed to refresh reset-credit expiration details; cached data was preserved",
		)
	}
	updates[openaiQuotaResetCreditsKey] = credits
	return nil
}

func (s *OpenAIQuotaService) cacheResetCreditsSnapshot(ctx context.Context, accountID int64, credits *OpenAIRateLimitResetCredits, usage *OpenAIQuotaUsage) error {
	if err := scopedAccountIDAccess(ctx, s.accountRepo, accountID, scopedAccountOperation(ctx, "openai.quota.read")); err != nil {
		return err
	}
	updates := make(map[string]any, 1)
	if usage != nil {
		updates = usage.usageSnapshotUpdates()
	}
	detailsErr := addResetCreditsSnapshot(updates, credits)
	if len(updates) == 0 {
		return detailsErr
	}
	if err := s.saveQuotaSnapshot(ctx, accountID, updates, usage); err != nil {
		return infraerrors.New(
			http.StatusInternalServerError,
			"OPENAI_QUOTA_CACHE_WRITE_FAILED",
			"failed to save quota snapshots",
		).WithCause(err)
	}
	return detailsErr
}

func (s *OpenAIQuotaService) saveQuotaSnapshot(ctx context.Context, accountID int64, updates map[string]any, usage *OpenAIQuotaUsage) error {
	if err := s.accountRepo.UpdateExtra(ctx, accountID, updates); err != nil {
		return err
	}
	if usage == nil || usage.quotaCooldownAt.IsZero() || usage.QueryStartedAt <= 0 || !openAIQuotaAvailable(usage.RateLimit) ||
		adminaccess.FromContext(ctx) != nil {
		return nil
	}
	repo, ok := s.accountRepo.(openAIQuotaRecoveryRepository)
	if !ok {
		return nil
	}
	// A complete quota response can omit a window. Drop its old values when
	// recovering so cached utilization cannot keep the account parked.
	snapshot := codexUsageSnapshotFromQuota(usage, time.Now()).Normalize()
	return repo.RecoverOpenAIQuotaCooldown(ctx, accountID, time.UnixMicro(usage.QueryStartedAt), usage.quotaCooldownAt, snapshot.Used5hPercent == nil, snapshot.Used7dPercent == nil)
}

func buildOpenAIQuotaUsageWindowUpdates(usage *OpenAIQuotaUsage, now time.Time) map[string]any {
	return buildCodexUsageExtraUpdates(codexUsageSnapshotFromQuota(usage, now), now)
}

func (s *OpenAIQuotaService) queryResetCreditDetails(ctx context.Context, client *req.Client, accessToken, chatGPTAccountID string, fedRAMP bool, accountID int64) *openAIRateLimitResetCreditDetails {
	quotaHeaders, _, readCtx, headerErr := s.codexQuotaReadHeaders(ctx, accountID, accessToken, chatGPTAccountID, fedRAMP)
	if headerErr != nil {
		slog.Warn("openai_quota_reset_credit_details_auth_failed", "account_id", accountID, "error", headerErr)
		return nil
	}
	resp, err := client.R().
		SetContext(readCtx).
		SetHeaders(quotaHeaders).
		Get(chatGPTRateLimitCreditsURL)
	if err != nil {
		slog.Warn("openai_quota_reset_credit_details_failed", "account_id", accountID, "error", err)
		return nil
	}
	if !resp.IsSuccessState() {
		slog.Warn("openai_quota_reset_credit_details_failed", "account_id", accountID, "status", resp.StatusCode)
		return nil
	}

	details, err := parseOpenAIRateLimitResetCreditDetails(resp.Bytes())
	if err != nil {
		slog.Warn("openai_quota_reset_credit_details_parse_failed", "account_id", accountID, "error", err)
		if details.AvailableCount == nil {
			return nil
		}
	}
	if details.AvailableCount == nil && !details.CreditListPresent {
		return nil
	}
	return &details
}

// ResetCredit consumes one rate_limit_reset_credit for the given OpenAI account.
// It targets the credit that expires first when the credit details name it,
// and otherwise lets upstream choose. The redeem_request_id is auto-generated
// (uuid-like) — upstream uses it for idempotency. Returns the consumed credit
// metadata so the UI can refresh.
func (s *OpenAIQuotaService) ResetCredit(ctx context.Context, accountID int64) (*OpenAIQuotaResetResult, error) {
	if s == nil || s.accountRepo == nil || s.privacyClientFactory == nil {
		return nil, infraerrors.New(http.StatusInternalServerError, "OPENAI_QUOTA_NOT_CONFIGURED", "openai quota service is not configured")
	}
	redeemRequestID, err := generateRedeemRequestID()
	if err != nil {
		return nil, infraerrors.Newf(http.StatusInternalServerError, "OPENAI_QUOTA_REDEEM_ID_FAILED", "failed to generate redeem id: %v", err)
	}
	return s.resetCredit(ctx, accountID, "", redeemRequestID, false)
}

// ResetCreditTargeted 使用固定卡 ID 与兑换 ID执行自动消费。调用方必须在重试时
// 复用同一组参数；本方法不会回退到不带 credit_id 的旧消费方式。
func (s *OpenAIQuotaService) ResetCreditTargeted(ctx context.Context, accountID int64, creditID, redeemRequestID string) (*OpenAIQuotaResetResult, error) {
	creditID = strings.TrimSpace(creditID)
	redeemRequestID = strings.TrimSpace(redeemRequestID)
	if creditID == "" || redeemRequestID == "" {
		return nil, infraerrors.New(http.StatusBadRequest, "OPENAI_QUOTA_TARGETED_RESET_INVALID", "credit_id and redeem_request_id are required")
	}
	return s.resetCredit(ctx, accountID, creditID, redeemRequestID, true)
}

func (s *OpenAIQuotaService) resetCredit(ctx context.Context, accountID int64, creditID, redeemRequestID string, targeted bool) (*OpenAIQuotaResetResult, error) {
	ctx = WithScopedAdminAccountOperation(ctx, "openai.quota.reset")
	if err := scopedAccountIDAccess(ctx, s.accountRepo, accountID, "openai.quota.reset"); err != nil {
		return nil, err
	}
	// Check the manual/automatic exclusion only after authorization, on
	// the same account snapshot used to obtain the upstream credential.
	account, err := s.loadQuotaAccount(ctx, accountID)
	if err != nil {
		return nil, err
	}
	if !targeted {
		if err := validateOpenAIManualReset(account, time.Now()); err != nil {
			return nil, err
		}
	}
	accessToken, chatGPTAccountID, proxyURL, fedRAMP, err := s.prepareUpstreamCallForAccount(ctx, account)
	if err != nil {
		return nil, err
	}

	client, err := s.privacyClientFactory(proxyURL)
	if err != nil {
		return nil, infraerrors.Newf(http.StatusBadGateway, "OPENAI_QUOTA_CLIENT_ERROR", "failed to build upstream client: %v", err)
	}

	callCtx, cancel := context.WithTimeout(WithCodexAuxiliaryAccount(ctx, account), openaiQuotaUpstreamTimeout)
	defer cancel()
	agentIdentity := s.isAgentIdentityAccount(ctx, accountID)
	if !targeted {
		// A manual reset spends the credit that expires first, like the automatic reset.
		creditID = earliestOpenAIResetCreditID(s.queryResetCreditDetails(callCtx, client, accessToken, chatGPTAccountID, fedRAMP, accountID))
	}

	var payload OpenAIQuotaResetResult
	for recovered := false; ; {
		headers, expectedTaskID, requestCtx, headerErr := s.codexQuotaReadHeaders(callCtx, accountID, accessToken, chatGPTAccountID, fedRAMP)
		if headerErr != nil {
			return nil, infraerrors.Newf(http.StatusBadGateway, "OPENAI_QUOTA_AUTH_FAILED", "failed to build upstream authentication: %v", headerErr)
		}
		headers["content-type"] = "application/json"
		body := map[string]string{"redeem_request_id": redeemRequestID}
		if creditID != "" {
			body["credit_id"] = creditID
		}
		resp, err := client.R().
			SetContext(requestCtx).
			SetHeaders(headers).
			SetBody(body).
			SetSuccessResult(&payload).
			Post(chatGPTRateLimitResetURL)
		if err != nil {
			return nil, infraerrors.Newf(http.StatusBadGateway, "OPENAI_QUOTA_RESET_REQUEST_FAILED", "upstream request failed: %v", err)
		}
		if !resp.IsSuccessState() {
			if agentIdentity && !recovered && isAgentIdentityTaskInvalidHTTPResponse(resp.StatusCode, []byte(resp.String())) {
				recovered = true
				if err := s.recoverAgentIdentityTask(ctx, accountID, expectedTaskID); err != nil {
					return nil, infraerrors.Newf(http.StatusBadGateway, "OPENAI_QUOTA_AUTH_FAILED", "agent identity task recovery failed: %v", err)
				}
				continue
			}
			status := resp.StatusCode
			if targeted {
				slog.Warn("openai_quota_targeted_reset_failed", "account_id", accountID, "status", status)
				return nil, infraerrors.Newf(mapUpstreamStatus(status), "OPENAI_QUOTA_RESET_UPSTREAM_ERROR", "upstream returned %d", status)
			}
			body := truncate(s.redactQuotaErrorBody(callCtx, accountID, resp.String()), 240)
			slog.Warn("openai_quota_reset_failed", "account_id", accountID, "status", status, "body", body)
			return nil, infraerrors.Newf(mapUpstreamStatus(status), "OPENAI_QUOTA_RESET_UPSTREAM_ERROR", "upstream returned %d: %s", status, body)
		}
		break
	}

	slog.Info("openai_quota_reset_success",
		"account_id", accountID,
		"code", payload.Code,
		"windows_reset", payload.WindowsReset,
	)
	return &payload, nil
}

// prepareUpstreamCall loads the account, validates it, obtains a fresh access
// token via the shared TokenProvider, and resolves the chatgpt-account-id and
// proxy URL. Centralized so QueryUsage / ResetCredit share validation.
func (s *OpenAIQuotaService) prepareUpstreamCall(ctx context.Context, accountID int64) (accessToken, chatGPTAccountID, proxyURL string, fedRAMP bool, err error) {
	account, err := s.loadQuotaAccount(ctx, accountID)
	if err != nil {
		return "", "", "", false, err
	}
	return s.prepareUpstreamCallForAccount(ctx, account)
}

func (s *OpenAIQuotaService) loadQuotaAccount(ctx context.Context, accountID int64) (*Account, error) {
	if s == nil || s.accountRepo == nil || s.privacyClientFactory == nil {
		return nil, infraerrors.New(http.StatusInternalServerError, "OPENAI_QUOTA_NOT_CONFIGURED", "openai quota service is not configured")
	}

	account, err := s.accountRepo.GetByID(ctx, accountID)
	if err != nil {
		return nil, infraerrors.Newf(http.StatusNotFound, "OPENAI_QUOTA_ACCOUNT_NOT_FOUND", "account not found: %v", err)
	}
	if account == nil {
		return nil, infraerrors.New(http.StatusNotFound, "OPENAI_QUOTA_ACCOUNT_NOT_FOUND", "account not found")
	}
	if err := scopedAccountAccess(ctx, account, scopedAccountOperation(ctx, "openai.quota.read")); err != nil {
		return nil, err
	}
	if account.Platform != PlatformOpenAI {
		return nil, infraerrors.New(http.StatusBadRequest, "OPENAI_QUOTA_INVALID_PLATFORM", "account is not an OpenAI account")
	}
	if account.Type != AccountTypeOAuth {
		return nil, infraerrors.New(http.StatusBadRequest, "OPENAI_QUOTA_INVALID_TYPE", "account is not an OAuth account")
	}
	return account, nil
}

func openAIQuotaChatGPTAccountID(account *Account) string {
	// Some legacy accounts only persisted poid as the organization ID.
	return firstNonEmpty(account.GetChatGPTAccountID(), account.GetCredential("organization_id"))
}

func (s *OpenAIQuotaService) prepareUpstreamCallForAccount(ctx context.Context, account *Account) (accessToken, chatGPTAccountID, proxyURL string, fedRAMP bool, err error) {
	chatGPTAccountID = openAIQuotaChatGPTAccountID(account)
	if chatGPTAccountID == "" {
		return "", "", "", false, infraerrors.New(http.StatusBadRequest, "OPENAI_QUOTA_MISSING_ACCOUNT_ID", "chatgpt_account_id is missing; please re-authorize this account")
	}

	if !account.IsOpenAIAgentIdentity() {
		if s.tokenProvider == nil {
			return "", "", "", false, infraerrors.New(http.StatusInternalServerError, "OPENAI_QUOTA_NOT_CONFIGURED", "openai quota token provider is not configured")
		}
		accessToken, err = s.tokenProvider.GetAccessToken(ctx, account)
		if err != nil {
			return "", "", "", false, infraerrors.Newf(http.StatusBadGateway, "OPENAI_QUOTA_TOKEN_UNAVAILABLE", "failed to acquire access token: %v", err)
		}
		if strings.TrimSpace(accessToken) == "" {
			return "", "", "", false, infraerrors.New(http.StatusBadGateway, "OPENAI_QUOTA_TOKEN_UNAVAILABLE", "access token is empty")
		}
	}
	fedRAMP = account.IsChatGPTAccountFedRAMP()

	// account.Proxy is eager-loaded by accountRepo.GetByID (see
	// repository.accountsToService), so we can read the proxy URL directly
	// instead of round-tripping the DB again. Fall back to proxyRepo only
	// when Proxy isn't pre-populated (defensive — e.g. callers that built
	// the Account by hand).
	if account.ProxyID != nil {
		switch {
		case account.Proxy != nil:
			proxyURL = account.Proxy.URL()
		case s.proxyRepo != nil:
			if proxy, perr := s.proxyRepo.GetByID(ctx, *account.ProxyID); perr == nil && proxy != nil {
				proxyURL = proxy.URL()
			}
		}
	}

	return accessToken, chatGPTAccountID, proxyURL, fedRAMP, nil
}

func (s *OpenAIQuotaService) recoverAgentIdentityTask(ctx context.Context, accountID int64, expectedTaskID string) error {
	if s == nil || s.accountRepo == nil {
		return fmt.Errorf("account repository is unavailable")
	}
	account, err := s.accountRepo.GetByID(ctx, accountID)
	if err != nil || account == nil {
		return fmt.Errorf("account is unavailable")
	}
	if scopeErr := scopedAccountAccess(ctx, account, scopedAccountOperation(ctx, "openai.quota.read")); scopeErr != nil {
		return scopeErr
	}
	if !account.IsOpenAIAgentIdentity() {
		return nil
	}
	return ensureAgentIdentityTaskForAccount(ctx, s.accountRepo, s.agentIdentityWS, &s.agentIdentityTaskMu, account, expectedTaskID)
}

func (s *OpenAIQuotaService) isAgentIdentityAccount(ctx context.Context, accountID int64) bool {
	if s == nil || s.accountRepo == nil {
		return false
	}
	account, err := s.accountRepo.GetByID(ctx, accountID)
	if err != nil || account == nil {
		return false
	}
	return account.IsOpenAIAgentIdentity()
}

func (s *OpenAIQuotaService) buildCodexQuotaHeaders(ctx context.Context, accountID int64, accessToken, chatGPTAccountID string, fedRAMP bool) (map[string]string, string, error) {
	headers, taskID, _, err := s.codexQuotaReadHeaders(ctx, accountID, accessToken, chatGPTAccountID, fedRAMP)
	return headers, taskID, err
}

func (s *OpenAIQuotaService) codexQuotaReadHeaders(ctx context.Context, accountID int64, accessToken, chatGPTAccountID string, fedRAMP bool) (map[string]string, string, context.Context, error) {
	readCtx := WithCodexAuxiliaryAccount(ctx, nil)
	headers := buildCodexCommonHeaders(accessToken, chatGPTAccountID, fedRAMP)
	if s == nil || s.accountRepo == nil {
		if adminaccess.FromContext(ctx) != nil {
			return nil, "", nil, infraerrors.NotFound("SCOPED_ACCOUNT_NOT_FOUND", "账号不存在")
		}
		return headers, "", readCtx, nil
	}
	account, err := s.accountRepo.GetByID(ctx, accountID)
	if scopeErr := scopedAccountAccess(ctx, account, scopedAccountOperation(ctx, "openai.quota.read")); scopeErr != nil {
		return nil, "", nil, scopeErr
	}
	if err != nil || account == nil {
		if adminaccess.FromContext(ctx) != nil {
			return nil, "", nil, infraerrors.NotFound("SCOPED_ACCOUNT_NOT_FOUND", "账号不存在")
		}
		if strings.TrimSpace(accessToken) == "" {
			return nil, "", nil, fmt.Errorf("agent identity account credentials are unavailable")
		}
		return headers, "", readCtx, nil
	}
	if profile, ok := resolveCodexDeviceProfile(account); ok {
		headers["user-agent"] = profile.UserAgent
	}
	if !account.IsOpenAIAgentIdentity() {
		// Verify the current header owner as well as the account that supplied
		// the original proxy and token. Never promote an inherited marker.
		if accountID > 0 && account.ID == accountID && CodexAuxiliaryAccountFromContext(ctx) == accountID && RustCodexEligible(account) {
			readCtx = ctx
			if ua := openai.SetCodexUserAgentVersion(headers["user-agent"], codextransport.Version); ua != "" {
				headers["user-agent"] = ua
			}
		}
		return headers, "", readCtx, nil
	}
	if err := ensureAgentIdentityTaskForAccount(ctx, s.accountRepo, s.agentIdentityWS, &s.agentIdentityTaskMu, account, ""); err != nil {
		return nil, "", nil, err
	}
	key, err := agentIdentityKeyFromAccount(account)
	if err != nil {
		return nil, "", nil, err
	}
	assertion, err := buildAgentAssertion(key, time.Now())
	if err != nil {
		return nil, "", nil, err
	}
	headers["authorization"] = assertion
	return headers, key.taskID, readCtx, nil
}

func (s *OpenAIQuotaService) redactQuotaErrorBody(ctx context.Context, accountID int64, body string) string {
	if s == nil || s.accountRepo == nil {
		return body
	}
	account, err := s.accountRepo.GetByID(ctx, accountID)
	if err != nil || account == nil {
		return body
	}
	return string(redactAgentIdentitySensitiveBodyForAccount(ctx, s.accountRepo, account, []byte(body)))
}

// buildCodexCommonHeaders returns the headers the Codex CLI's backend-client
// sends on wham/* calls (codex-rs backend-client/src/client.rs headers():
// user-agent, authorization, ChatGPT-Account-Id, X-OpenAI-Fedramp; reqwest
// adds accept: */*). No originator, openai-beta or browser headers — the
// account must present the same client identity as its /responses traffic.
func buildCodexCommonHeaders(accessToken, chatGPTAccountID string, fedRAMP bool) map[string]string {
	headers := map[string]string{
		"user-agent":         CodexCanonicalUserAgent(),
		"authorization":      "Bearer " + accessToken,
		"chatgpt-account-id": chatGPTAccountID,
	}
	if fedRAMP {
		headers["x-openai-fedramp"] = "true"
	}
	return headers
}

// generateRedeemRequestID produces a UUID-v4-shaped string without pulling in a
// new dependency. ChatGPT uses this as an idempotency key for the consume call.
func generateRedeemRequestID() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	// Set version (4) and variant (RFC 4122) bits.
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	hexStr := hex.EncodeToString(b)
	return fmt.Sprintf("%s-%s-%s-%s-%s", hexStr[0:8], hexStr[8:12], hexStr[12:16], hexStr[16:20], hexStr[20:]), nil
}

// mapUpstreamStatus collapses upstream HTTP statuses into a stable set we
// surface from the admin handler. 4xx upstream errors are surfaced as 502
// (BadGateway) so callers can distinguish "your input is bad" (400) from
// "upstream said no" (502); 401/403 are bubbled directly to hint at re-auth.
func mapUpstreamStatus(status int) int {
	switch {
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return status
	case status == http.StatusTooManyRequests:
		return http.StatusTooManyRequests
	case status >= 400 && status < 500:
		return http.StatusBadGateway
	case status >= 500:
		return http.StatusBadGateway
	default:
		return http.StatusBadGateway
	}
}
