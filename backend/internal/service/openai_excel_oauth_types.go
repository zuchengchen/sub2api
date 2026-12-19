package service

import (
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
)

const SettingKeyExcelBPSEnabled = "excel_bps_enabled"

// Only the primary Excel grant is BPS-only. A Codex account with an independent
// Excel grant still supports native Codex requests.
func (a *Account) IsExcelOAuth() bool {
	return a != nil && a.IsOpenAIOAuthLike() && strings.TrimSpace(a.GetCredential("client_id")) == openai.ExcelClientID
}

// IsExcelBPSEnabled routes an existing ChatGPT OAuth account to the Excel gateway.
// Credentials and refresh remain on the original account; no sidecar is involved.
func (a *Account) IsExcelBPSEnabled() bool {
	if a.IsSIWCEnabled() {
		return false
	}
	if a == nil || a.Platform != PlatformOpenAI || a.Type != AccountTypeOAuth || a.IsShadow() || a.IsOpenAIAgentIdentity() || a.IsOpenAIPersonalAccessToken() {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(a.GetCredential("plan_type")), "free") {
		return false
	}
	enabled, _ := a.Extra["openai_excel_bps"].(bool)
	return enabled && a.Extra[ExcelBPSAuthorizationPendingKey] != true
}

// The requested switch stays on while the worker prepares the independent grant.
const ExcelBPSAuthorizationPendingKey = "openai_excel_bps_authorization_pending"

func QualityBPSEligible(account *Account) bool {
	return account != nil && account.Platform == PlatformOpenAI && account.Type == AccountTypeOAuth &&
		!account.IsShadow() && !account.IsOpenAIAgentIdentity() && !account.IsOpenAIPersonalAccessToken() &&
		!strings.EqualFold(strings.TrimSpace(account.GetCredential("plan_type")), "free")
}
