package service

import (
	"context"
	"encoding/json"
	"errors"
	"net/netip"
	"strings"
	"time"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
)

const oauthReauthProxyPolicySetting = "smart_ops_oauth_auto_config"

// The Worker uses the proxy policy from Ranxi's automatic OAuth settings.
type oauthReauthProxyPolicy struct {
	Enabled          bool    `json:"enabled"`
	Platform         string  `json:"platform"`
	AutoProxyEnabled bool    `json:"auto_proxy_enabled"`
	StaticProxyIDs   []int64 `json:"static_proxy_ids"`
}

func defaultOAuthReauthProxyPolicy() oauthReauthProxyPolicy {
	return oauthReauthProxyPolicy{Platform: PlatformOpenAI}
}

func loadOAuthReauthProxyPolicy(ctx context.Context, settings AccountTokenGuardV2Settings) (oauthReauthProxyPolicy, error) {
	cfg := defaultOAuthReauthProxyPolicy()
	if settings == nil {
		return cfg, nil
	}
	raw, err := settings.GetValue(ctx, oauthReauthProxyPolicySetting)
	if errors.Is(err, ErrSettingNotFound) {
		return cfg, nil
	}
	if err != nil {
		return cfg, err
	}
	if raw != "" {
		if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
			return cfg, err
		}
	}
	switch cfg.Platform {
	case PlatformOpenAI, PlatformAnthropic, PlatformGemini, PlatformAntigravity, PlatformGrok:
	default:
		return cfg, infraerrors.BadRequest("AUTO_CONFIG_INVALID", "unsupported OAuth platform")
	}
	return cfg, validateInitialProxyPool(cfg)
}

// Pool exhaustion is actionable and must reach every admin OAuth/import entry.
var ErrOAuthInitialProxyPoolExhausted = infraerrors.Conflict("OAUTH_INITIAL_PROXY_POOL_EXHAUSTED", "无法自动分配 IP，请补充 IP 代理池后再添加 OAuth 账号")

// A pool is an explicit set of static, public IP proxies. DNS aliases, internal
// relays, managed Mihomo nodes and any fallback configuration are excluded.
func IsInitialStaticProxy(p *Proxy, now time.Time) bool {
	if p == nil || !p.IsActive() || p.IsExpired(now) || p.MihomoNodeID != "" || p.BackupProxyID != nil || (p.FallbackMode != "" && p.FallbackMode != FallbackModeNone) || p.Port < 1 || p.Port > 65535 {
		return false
	}
	switch p.Protocol {
	case "http", "https", "socks5", "socks5h":
	default:
		return false
	}
	ip, err := netip.ParseAddr(strings.TrimSpace(p.Host))
	return err == nil && ip.Zone() == "" && !ip.Is4In6() && ip.IsGlobalUnicast() && !ip.IsPrivate() && !ip.IsLoopback() && !ip.IsLinkLocalUnicast()
}

func validateInitialProxyPool(c oauthReauthProxyPolicy) error {
	bad := func() error {
		return infraerrors.BadRequest("OAUTH_INITIAL_PROXY_POOL_INVALID", "Add unique static proxy IDs to the OAuth account proxy pool; direct fallback is disabled")
	}
	if c.AutoProxyEnabled && len(c.StaticProxyIDs) == 0 {
		return bad()
	}
	seen := map[int64]bool{}
	for _, id := range c.StaticProxyIDs {
		if id <= 0 || seen[id] {
			return bad()
		}
		seen[id] = true
	}
	return nil
}
