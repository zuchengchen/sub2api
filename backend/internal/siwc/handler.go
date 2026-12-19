package siwc

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/response"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
)

const maxProxyIDs = 32

var (
	errGrantRequired = errors.New("SIWC authorization required")
	errProtocol      = errors.New("SIWC request protocol is not selected")
	errProxy         = errors.New("no configured SIWC proxy is available")
)

type accountReader interface {
	GetByID(context.Context, int64) (*service.Account, error)
}

type proxyReader interface {
	ListByIDs(context.Context, []int64) ([]service.Proxy, error)
}

type authorizationClient interface {
	Start(Session) (string, error)
	Complete(context.Context, Session, string, string) (Grant, error)
	Refresh(context.Context, Grant, string) (Grant, error)
	Revoke(context.Context, Grant, string) error
}

// Handler serves a private, browser-authenticated account workflow. It never
// registers grants with the shared OpenAI account scheduler.
type Handler struct {
	ownerID     int64
	store       *store
	accounts    accountReader
	proxies     proxyReader
	auth        authorizationClient
	upstream    service.HTTPUpstream
	concurrency *service.ConcurrencyService
	proxyCursor sync.Map
}

func (h *Handler) Register(admin *gin.RouterGroup) {
	prefix := "/accounts/:id/siwc"
	admin.GET(prefix, h.withAccount(h.status))
	admin.PUT(prefix, h.withAccount(h.configure))
	admin.DELETE(prefix, h.withAccount(h.revoke))
	admin.POST(prefix+"/start", h.withAccount(h.start))
	admin.POST(prefix+"/callback", h.withAccount(h.complete))
	admin.POST(prefix+"/test", h.withAccount(h.test))
}

func (h *Handler) withAccount(next func(*gin.Context, *service.Account)) gin.HandlerFunc {
	return func(c *gin.Context) {
		subject, ok := middleware.GetAuthSubjectFromContext(c)
		if !ok || subject.UserID != h.ownerID || c.GetString("auth_method") != "jwt" || !localRequest(c.Request) {
			response.NotFound(c, "SIWC is unavailable")
			return
		}
		id, err := strconv.ParseInt(c.Param("id"), 10, 64)
		if err != nil || id <= 0 {
			response.BadRequest(c, "Invalid account ID")
			return
		}
		account, err := h.accounts.GetByID(c.Request.Context(), id)
		if errors.Is(err, service.ErrAccountNotFound) || (err == nil && (account == nil || !account.IsOpenAIOAuth() || identityOf(account).Email == "")) {
			response.NotFound(c, "SIWC account is unavailable")
			return
		}
		if err != nil {
			response.InternalError(c, "SIWC account lookup failed")
			return
		}
		c.Header("Cache-Control", "no-store")
		next(c, account)
	}
}

func localRequest(r *http.Request) bool {
	peer, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil || !net.ParseIP(peer).IsLoopback() {
		return false
	}
	host := r.Host
	if parsed, _, err := net.SplitHostPort(host); err == nil {
		host = parsed
	}
	return host == "localhost" || net.ParseIP(strings.Trim(host, "[]")).IsLoopback()
}

type accountStatus struct {
	Enabled                   bool    `json:"enabled"`
	Bound                     bool    `json:"bound"`
	Protocol                  string  `json:"protocol"`
	ProxyIDs                  []int64 `json:"proxy_ids"`
	RemoteRevocationConfirmed *bool   `json:"remote_revocation_confirmed,omitempty"`
}

func statusOf(account *service.Account, row grantRow) accountStatus {
	return accountStatus{Enabled: true, Bound: row.grant.bound(identityOf(account)), Protocol: row.protocol, ProxyIDs: row.proxyIDs}
}

func (h *Handler) status(c *gin.Context, account *service.Account) {
	row, err := h.store.read(c.Request.Context(), h.ownerID, account.ID)
	if err != nil {
		writeManagementError(c, err)
		return
	}
	response.Success(c, statusOf(account, row))
}

func (h *Handler) configure(c *gin.Context, account *service.Account) {
	var input struct {
		Protocol string  `json:"protocol"`
		ProxyIDs []int64 `json:"proxy_ids"`
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 4096)
	if err := c.ShouldBindJSON(&input); err != nil || len(input.ProxyIDs) > maxProxyIDs || (input.Protocol != protocolCodex && input.Protocol != protocolSIWC) {
		response.BadRequest(c, "Invalid SIWC settings")
		return
	}

	ctx := c.Request.Context()
	if input.ProxyIDs == nil {
		input.ProxyIDs = []int64{}
	}
	if len(input.ProxyIDs) > 0 {
		proxies, err := h.availableProxies(ctx, input.ProxyIDs)
		if err != nil {
			writeManagementError(c, err)
			return
		}
		if len(proxies) != len(input.ProxyIDs) {
			writeManagementError(c, errProxy)
			return
		}
	}
	identity := identityOf(account)
	row, err := h.store.update(ctx, h.ownerID, account.ID, identity, func(row *grantRow) error {
		if input.Protocol == protocolSIWC && !row.grant.bound(identity) {
			return errGrantRequired
		}
		row.protocol, row.proxyIDs = input.Protocol, input.ProxyIDs
		return nil
	})
	if err != nil {
		writeManagementError(c, err)
		return
	}
	response.Success(c, statusOf(account, row))
}

func (h *Handler) start(c *gin.Context, account *service.Account) {
	ctx := c.Request.Context()
	identity := identityOf(account)
	row, err := h.store.update(ctx, h.ownerID, account.ID, identity, func(*grantRow) error { return nil })
	if err != nil {
		writeManagementError(c, err)
		return
	}
	clientID := ""
	if row.grant.Identity == identity {
		clientID = row.grant.Grant.ClientID
	}
	session, err := GenerateSession(clientID, row.hostID)
	if err != nil {
		writeManagementError(c, err)
		return
	}
	link, err := h.auth.Start(session)
	if err == nil {
		err = h.store.saveAuthorization(ctx, h.ownerID, account.ID, pendingAuthorization{
			Session: session, Identity: identity, Revision: row.revision,
		})
	}
	if err != nil {
		writeManagementError(c, err)
		return
	}
	response.Success(c, gin.H{"url": link})
}

func (h *Handler) complete(c *gin.Context, account *service.Account) {
	var input struct {
		Callback string `json:"callback"`
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 2*maxCallbackLength)
	if err := c.ShouldBindJSON(&input); err != nil {
		writeManagementError(c, ErrInvalidCallback)
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(c.Request.Context()), 40*time.Second)
	defer cancel()
	identity := identityOf(account)
	pending, err := h.store.takeAuthorization(ctx, h.ownerID, account.ID, strings.TrimSpace(input.Callback))
	if err != nil {
		writeManagementError(c, err)
		return
	}
	if identity != pending.Identity {
		writeManagementError(c, errAccountChanged)
		return
	}
	current, err := h.store.read(ctx, h.ownerID, account.ID)
	if err != nil {
		writeManagementError(c, err)
		return
	}
	proxyURL, err := h.selectProxy(ctx, account, current.proxyIDs, false)
	if err != nil {
		writeManagementError(c, err)
		return
	}
	row, err := h.store.update(ctx, h.ownerID, account.ID, identity, func(row *grantRow) error {
		if row.revision != pending.Revision || row.hostID != pending.Session.HostID || !slices.Equal(row.proxyIDs, current.proxyIDs) {
			return errAccountChanged
		}
		exchangeCtx, cancel := context.WithTimeout(ctx, 25*time.Second)
		defer cancel()
		grant, err := h.auth.Complete(exchangeCtx, pending.Session, strings.TrimSpace(input.Callback), proxyURL)
		if err != nil {
			return err
		}
		if !strings.EqualFold(strings.TrimSpace(grant.Email), identity.Email) ||
			(row.grant.Identity == identity && row.grant.Grant.Subject != "" && row.grant.Grant.Subject != grant.Subject) {
			return errAccountChanged
		}
		row.grant = storedGrant{Identity: identity, Grant: grant}
		return nil
	})
	if err != nil {
		writeManagementError(c, err)
		return
	}
	response.Success(c, statusOf(account, row))
}

func (h *Handler) revoke(c *gin.Context, account *service.Account) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(c.Request.Context()), 40*time.Second)
	defer cancel()
	current, err := h.store.read(ctx, h.ownerID, account.ID)
	if err != nil {
		writeManagementError(c, err)
		return
	}
	proxyURL, proxyErr := h.selectProxy(ctx, account, current.proxyIDs, false)
	var confirmed *bool
	row, err := h.store.update(ctx, h.ownerID, account.ID, identityOf(account), func(row *grantRow) error {
		if !slices.Equal(row.proxyIDs, current.proxyIDs) {
			return errAccountChanged
		}
		if row.grant.Grant.RefreshToken != "" {
			revoked := false
			if proxyErr == nil {
				revokeCtx, cancel := context.WithTimeout(ctx, 25*time.Second)
				defer cancel()
				revoked = h.auth.Revoke(revokeCtx, row.grant.Grant, proxyURL) == nil
			}
			confirmed = &revoked
		}
		clearTokens(&row.grant.Grant)
		row.protocol = protocolCodex
		// Invalidate pending authorizations even when no grant was bound.
		row.revision++
		return nil
	})
	if err != nil {
		writeManagementError(c, err)
		return
	}
	status := statusOf(account, row)
	status.RemoteRevocationConfirmed = confirmed
	response.Success(c, status)
}

func clearTokens(grant *Grant) {
	grant.AccessToken = ""
	grant.RefreshToken = ""
	grant.ExpiresAt = time.Time{}
	grant.EarliestRefreshAt = time.Time{}
}

func (h *Handler) availableProxies(ctx context.Context, ids []int64) ([]service.Proxy, error) {
	proxies, err := h.proxies.ListByIDs(ctx, ids)
	if err != nil {
		return nil, err
	}
	byID := make(map[int64]service.Proxy, len(proxies))
	now := time.Now()
	for _, proxy := range proxies {
		if proxy.IsActive() && !proxy.IsExpired(now) {
			byID[proxy.ID] = proxy
		}
	}
	result := make([]service.Proxy, 0, len(ids))
	for _, id := range ids {
		if proxy, ok := byID[id]; ok {
			result = append(result, proxy)
			delete(byID, id)
		}
	}
	return result, nil
}

func (h *Handler) selectProxy(ctx context.Context, account *service.Account, ids []int64, rotate bool) (string, error) {
	if len(ids) == 0 {
		if account.ProxyID == nil {
			return "", nil
		}
		ids = []int64{*account.ProxyID}
	}
	proxies, err := h.availableProxies(ctx, ids)
	if err != nil {
		return "", err
	}
	switch len(proxies) {
	case 0:
		return "", errProxy
	case 1:
		return proxies[0].URL(), nil
	}
	if !rotate {
		return proxies[0].URL(), nil
	}
	cursor, _ := h.proxyCursor.LoadOrStore(account.ID, new(atomic.Uint64))
	index := cursor.(*atomic.Uint64).Add(1) - 1
	return proxies[index%uint64(len(proxies))].URL(), nil
}

func (h *Handler) test(c *gin.Context, account *service.Account) {
	body, err := json.Marshal(service.OpenAITiboProbePayload())
	if err != nil {
		response.InternalError(c, "SIWC test request could not be created")
		return
	}
	c.Request.Body = io.NopCloser(bytes.NewReader(body))
	h.forward(Responses)(c, account)
}

func (h *Handler) forward(format Format) func(*gin.Context, *service.Account) {
	return func(c *gin.Context, account *service.Account) {
		slot, err := h.concurrency.AcquireAccountSlot(c.Request.Context(), account.ID, max(1, account.Concurrency))
		if err != nil {
			response.Error(c, http.StatusServiceUnavailable, "SIWC account capacity is unavailable")
			return
		}
		if !slot.Acquired {
			response.Error(c, http.StatusTooManyRequests, "SIWC account is at capacity")
			return
		}
		defer slot.ReleaseFunc()
		ctx, cancel := context.WithTimeout(c.Request.Context(), 3*time.Minute)
		defer cancel()
		c.Request = c.Request.WithContext(ctx)
		Forward(c, format, func(ctx context.Context, body []byte) (*http.Response, error) {
			return h.send(ctx, account, body)
		})
	}
}

func (h *Handler) send(ctx context.Context, account *service.Account, body []byte) (*http.Response, error) {
	current, err := h.store.read(ctx, h.ownerID, account.ID)
	if err != nil {
		return nil, err
	}
	identity := identityOf(account)
	if current.protocol != protocolSIWC {
		return nil, RequestError(http.StatusConflict, "siwc_protocol_not_selected", "Select SIWC in account settings and save.")
	}
	if !current.grant.bound(identity) {
		return nil, RequestError(http.StatusUnauthorized, "siwc_authorization_required", "Authorize this account with Sign in with ChatGPT.")
	}
	proxyURL, err := h.selectProxy(ctx, account, current.proxyIDs, true)
	if err != nil {
		return nil, RequestError(http.StatusServiceUnavailable, "siwc_proxy_unavailable", "The configured SIWC proxy is unavailable.")
	}
	row, err := h.accessGrant(ctx, account, identity, current.proxyIDs, proxyURL)
	switch {
	case errors.Is(err, errProtocol):
		return nil, RequestError(http.StatusConflict, "siwc_protocol_not_selected", "Select SIWC in account settings and save.")
	case errors.Is(err, errGrantRequired), errors.Is(err, ErrRefreshRejected):
		return nil, RequestError(http.StatusUnauthorized, "siwc_authorization_required", "Authorize this account with Sign in with ChatGPT.")
	case errors.Is(err, errAccountIneligible):
		return nil, classifyErrorCode(accountIneligibleCode, upstreamFailure)
	case err != nil:
		return nil, err
	}
	req, err := http.NewRequestWithContext(service.WithHTTPUpstreamRedirectsDisabled(ctx), http.MethodPost,
		resource+"/responses", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+row.grant.Grant.AccessToken)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	return h.upstream.Do(req, proxyURL, account.ID, max(1, account.Concurrency))
}

func (h *Handler) accessGrant(ctx context.Context, account *service.Account, identity accountIdentity, proxyIDs []int64, proxyURL string) (grantRow, error) {
	if err := ctx.Err(); err != nil {
		return grantRow{}, err
	}
	// Once rotation starts, reserve time to persist it even if the caller disconnects.
	refreshCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 35*time.Second)
	defer cancel()
	var rejected bool
	row, err := h.store.update(refreshCtx, h.ownerID, account.ID, identity, func(row *grantRow) error {
		if row.protocol != protocolSIWC {
			return errProtocol
		}
		if !row.grant.bound(identity) {
			return errGrantRequired
		}
		if !slices.Equal(row.proxyIDs, proxyIDs) {
			return errAccountChanged
		}
		grant := row.grant.Grant
		now := time.Now()
		if grant.ExpiresAt.After(now) && grant.AccessToken != "" &&
			(grant.ExpiresAt.After(now.Add(time.Minute)) || grant.EarliestRefreshAt.After(now)) {
			return nil
		}
		rotationCtx, cancel := context.WithTimeout(refreshCtx, 25*time.Second)
		defer cancel()
		replacement, err := h.auth.Refresh(rotationCtx, grant, proxyURL)
		if errors.Is(err, ErrRefreshRejected) || errors.Is(err, ErrPlanUsageDenied) {
			rejected = true
			clearTokens(&row.grant.Grant)
			return nil
		}
		if err != nil {
			return err
		}
		row.grant.Grant = replacement
		return nil
	})
	if err == nil && rejected {
		err = ErrRefreshRejected
	}
	return row, err
}

func writeManagementError(c *gin.Context, err error) {
	switch {
	case errors.Is(err, errAccountIneligible):
		response.Error(c, http.StatusForbidden, err.Error())
	case errors.Is(err, ErrInvalidCallback), errors.Is(err, ErrConsentDenied), errors.Is(err, ErrPlanUsageDenied):
		response.BadRequest(c, err.Error())
	case errors.Is(err, errAccountChanged), errors.Is(err, errGrantRequired):
		response.Error(c, http.StatusConflict, err.Error())
	case errors.Is(err, errProxy):
		response.BadRequest(c, err.Error())
	default:
		response.Error(c, http.StatusBadGateway, "SIWC operation failed")
	}
}
