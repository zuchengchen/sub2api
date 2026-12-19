package siwc

import (
	"context"
	"crypto/rsa"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/big"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/httpclient"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/golang-jwt/jwt/v5"
)

const (
	issuer            = "https://auth.openai.com"
	authorizeURL      = issuer + "/api/accounts/authorize"
	tokenURL          = issuer + "/api/accounts/oauth/token"
	jwksURL           = issuer + "/.well-known/jwks.json"
	discoveryURL      = issuer + "/.well-known/openid-configuration"
	resource          = "https://api.openai.com/v1"
	dynamicClientID   = "dynamic_agent_client"
	redirectHost      = "127.0.0.1:1455"
	redirectPath      = "/auth/callback"
	RedirectURI       = "http://" + redirectHost + redirectPath
	directScope       = "chatgpt.tokens.use.direct"
	requestedScopes   = "openid profile email offline_access resource.invoke " + directScope
	maxCallbackLength = 16 << 10
	maxResponseBytes  = 1 << 20
)

var (
	ErrInvalidCallback = errors.New("invalid SIWC callback")
	ErrConsentDenied   = errors.New("SIWC authorization was declined")
	ErrPlanUsageDenied = errors.New("SIWC authorization does not allow ChatGPT plan usage")
	ErrRefreshRejected = errors.New("SIWC refresh token is no longer usable; authorize the account again")
)

const accountIneligibleCode = "subscription_sharing_user_not_eligible"

var errAccountIneligible = errors.New("ChatGPT plan usage is unavailable for the selected user or workspace")

// Session is the transient secret material for one browser authorization.
// The caller binds it to the account and actor, sets its TTL and consumes it once.
type Session struct {
	State, Nonce, Verifier, ClientID, HostID string
}

// Grant holds the validated identity and credentials for one issued client.
type Grant struct {
	AccessToken, RefreshToken, Subject, Email, ClientID, HostID string
	ExpiresAt, EarliestRefreshAt                                time.Time
}

// Auth executes the browser authorization, token exchange, refresh and revocation.
type Auth struct {
	// httpClient is reserved for package tests; production uses the configured
	// egress with redirects disabled.
	httpClient func(proxyURL string) (*http.Client, error)
}

func GenerateSession(clientID, hostID string) (Session, error) {
	state, err := openai.GenerateState()
	if err != nil {
		return Session{}, err
	}
	nonce, err := openai.GenerateState()
	if err != nil {
		return Session{}, err
	}
	verifier, err := openai.GenerateCodeVerifier()
	if err != nil {
		return Session{}, err
	}

	session := Session{State: state, Nonce: nonce, Verifier: verifier, ClientID: clientID, HostID: hostID}
	return session, validateSession(session)
}

func validateSession(s Session) error {
	if s.State == "" || s.Nonce == "" || s.Verifier == "" || s.HostID == "" {
		return errors.New("incomplete SIWC authorization session")
	}
	if s.ClientID != "" && !validIssuedClientID(s.ClientID) {
		return errors.New("invalid SIWC issued client ID")
	}
	return nil
}

func (Auth) Start(s Session) (string, error) {
	if err := validateSession(s); err != nil {
		return "", err
	}
	query := url.Values{
		"client_id":             {s.ClientID},
		"response_type":         {"code"},
		"redirect_uri":          {RedirectURI},
		"resource":              {resource},
		"scope":                 {requestedScopes},
		"state":                 {s.State},
		"nonce":                 {s.Nonce},
		"ext_agent_host_id":     {s.HostID},
		"code_challenge_method": {"S256"},
		"code_challenge":        {openai.GenerateCodeChallenge(s.Verifier)},
	}
	if s.ClientID == "" {
		query.Set("client_id", dynamicClientID)
		query.Set("agent_name_hint", "Sub2API")
	}
	return authorizeURL + "?" + query.Encode(), nil
}

func parseCallback(s Session, callback string) (code, clientID string, err error) {
	if len(callback) > maxCallbackLength || !strings.HasPrefix(callback, RedirectURI+"?") || strings.Contains(callback, "#") {
		return "", "", ErrInvalidCallback
	}
	callbackURL, err := url.Parse(callback)
	if err != nil || callbackURL.Scheme != "http" || callbackURL.Host != redirectHost ||
		callbackURL.Path != redirectPath || callbackURL.RawPath != "" || callbackURL.User != nil {
		return "", "", ErrInvalidCallback
	}
	values, err := url.ParseQuery(callbackURL.RawQuery)
	if err != nil {
		return "", "", ErrInvalidCallback
	}
	for _, name := range []string{"state", "code", "client_id", "error"} {
		if len(values[name]) > 1 {
			return "", "", ErrInvalidCallback
		}
	}
	if s.State == "" || subtle.ConstantTimeCompare([]byte(values.Get("state")), []byte(s.State)) != 1 {
		return "", "", ErrInvalidCallback
	}
	if values.Has("error") {
		if values.Get("error") == "access_denied" && !values.Has("code") {
			return "", "", ErrConsentDenied
		}
		return "", "", ErrInvalidCallback
	}
	code, clientID = values.Get("code"), values.Get("client_id")
	if code == "" {
		return "", "", ErrInvalidCallback
	}
	if s.ClientID != "" {
		if values.Has("client_id") && clientID != s.ClientID {
			return "", "", ErrInvalidCallback
		}
		clientID = s.ClientID
	}
	if !validIssuedClientID(clientID) {
		return "", "", ErrInvalidCallback
	}
	return code, clientID, nil
}

func validIssuedClientID(value string) bool {
	if value == "" || value == dynamicClientID || len(value) > 256 {
		return false
	}
	return strings.IndexFunc(value, func(r rune) bool {
		return r < 0x21 || r > 0x7e
	}) < 0
}

func (a Auth) Complete(ctx context.Context, s Session, callback, proxyURL string) (Grant, error) {
	if err := validateSession(s); err != nil {
		return Grant{}, err
	}
	code, clientID, err := parseCallback(s, callback)
	if err != nil {
		return Grant{}, err
	}
	return a.exchange(ctx, proxyURL, Grant{ClientID: clientID, HostID: s.HostID}, s.Nonce, url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"code_verifier": {s.Verifier},
		"redirect_uri":  {RedirectURI},
	})
}

func (a Auth) Refresh(ctx context.Context, grant Grant, proxyURL string) (Grant, error) {
	if !validIssuedClientID(grant.ClientID) || grant.RefreshToken == "" || grant.Subject == "" || grant.Email == "" {
		return Grant{}, errors.New("incomplete SIWC grant")
	}
	return a.exchange(ctx, proxyURL, grant, "", url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {grant.RefreshToken},
	})
}

type tokenResponse struct {
	AccessToken       string  `json:"access_token"`
	RefreshToken      string  `json:"refresh_token"`
	IDToken           string  `json:"id_token"`
	TokenType         string  `json:"token_type"`
	Scope             *string `json:"scope"`
	ExpiresIn         int64   `json:"expires_in"`
	EarliestRefreshAt int64   `json:"earliest_refresh_at"`
}

func (a Auth) exchange(ctx context.Context, proxyURL string, grant Grant, nonce string, form url.Values) (Grant, error) {
	client, err := a.client(proxyURL)
	if err != nil {
		return Grant{}, err
	}

	// Obtain the signing keys before OpenAI can consume the rotating refresh token.
	keys, status, err := authRequest(ctx, client, jwksURL, nil)
	if err != nil || status != http.StatusOK {
		return Grant{}, errors.New("OpenAI signing keys are unavailable")
	}
	form.Set("client_id", grant.ClientID)
	form.Set("resource", resource)
	body, status, err := authRequest(ctx, client, tokenURL, form)
	if err != nil {
		return Grant{}, errors.New("SIWC token endpoint is unavailable")
	}
	refreshing := form.Get("grant_type") == "refresh_token"
	if status != http.StatusOK {
		return Grant{}, tokenEndpointError(status, body, refreshing)
	}

	var token tokenResponse
	if json.Unmarshal(body, &token) != nil || token.AccessToken == "" || token.RefreshToken == "" ||
		!strings.EqualFold(token.TokenType, "Bearer") || token.ExpiresIn <= 0 ||
		token.ExpiresIn > int64(math.MaxInt64/int64(time.Second)) {
		return Grant{}, errors.New("SIWC token response is incomplete or malformed")
	}
	if (token.Scope == nil && !refreshing) || (token.Scope != nil && !hasDirectScope(*token.Scope)) {
		return Grant{}, ErrPlanUsageDenied
	}
	if token.IDToken != "" {
		identity, err := verifyIdentity(token.IDToken, grant.ClientID, nonce, keys)
		if err != nil {
			return Grant{}, err
		}
		if refreshing && (grant.Subject != identity.Subject || !strings.EqualFold(grant.Email, identity.Email)) {
			return Grant{}, ErrRefreshRejected
		}
		grant.Subject, grant.Email = identity.Subject, identity.Email
	} else if !refreshing {
		return Grant{}, errors.New("SIWC token response has no identity token")
	}
	grant.AccessToken, grant.RefreshToken = token.AccessToken, token.RefreshToken
	grant.ExpiresAt = time.Now().UTC().Add(time.Duration(token.ExpiresIn) * time.Second)
	grant.EarliestRefreshAt = time.Time{}
	if token.EarliestRefreshAt > 0 {
		grant.EarliestRefreshAt = time.Unix(token.EarliestRefreshAt, 0).UTC()
	}
	return grant, nil
}

// OAuth descriptions are upstream text and can contain credentials. Map only
// documented terminal error codes and return the HTTP status for other failures.
func tokenEndpointError(status int, body []byte, refresh bool) error {
	var result struct {
		Code string `json:"error"`
	}
	if json.Unmarshal(body, &result) == nil {
		if status == http.StatusForbidden && result.Code == accountIneligibleCode {
			return errAccountIneligible
		}
		if refresh && (status == http.StatusBadRequest || status == http.StatusUnauthorized) {
			switch result.Code {
			case "invalid_grant", "invalid_refresh_token", "token_expired", "refresh_token_expired",
				"refresh_token_invalidated", "refresh_token_reused":
				return ErrRefreshRejected
			}
		}
	}
	return fmt.Errorf("SIWC token request failed with HTTP %d", status)
}

func hasDirectScope(scopes string) bool {
	for _, scope := range strings.Fields(scopes) {
		if scope == directScope {
			return true
		}
	}
	return false
}

type identityClaims struct {
	jwt.RegisteredClaims
	Nonce string `json:"nonce"`
	Email string `json:"email"`
}

// Adapted from ranxi2001/sub2api e48c0a5b0, backend/internal/pkg/openai/siwc.go
// (LGPL-3.0). Trust keys only from OpenAI's fixed signing-key endpoint.
func verifyIdentity(raw, clientID, nonce string, keySet []byte) (*identityClaims, error) {
	var jwks struct {
		Keys []struct {
			Type     string `json:"kty"`
			ID       string `json:"kid"`
			Modulus  string `json:"n"`
			Exponent string `json:"e"`
		} `json:"keys"`
	}
	if json.Unmarshal(keySet, &jwks) != nil {
		return nil, errors.New("invalid OpenAI signing keys")
	}
	identity := new(identityClaims)
	_, err := jwt.ParseWithClaims(raw, identity, func(token *jwt.Token) (any, error) {
		kid, ok := token.Header["kid"].(string)
		if !ok || kid == "" {
			return nil, errors.New("missing signing key identifier")
		}
		for _, key := range jwks.Keys {
			if key.Type != "RSA" || key.ID != kid {
				continue
			}
			n, nErr := base64.RawURLEncoding.DecodeString(key.Modulus)
			e, eErr := base64.RawURLEncoding.DecodeString(key.Exponent)
			if nErr != nil || eErr != nil || len(n) < 256 || len(e) == 0 || len(e) > 4 {
				break
			}
			exp := new(big.Int).SetBytes(e).Int64()
			if exp < 3 || exp > math.MaxInt32 || exp%2 == 0 {
				break
			}
			return &rsa.PublicKey{N: new(big.Int).SetBytes(n), E: int(exp)}, nil
		}
		return nil, errors.New("OpenAI signing key not found")
	}, jwt.WithValidMethods([]string{"RS256"}), jwt.WithIssuer(issuer),
		jwt.WithAudience(clientID), jwt.WithExpirationRequired())
	if err != nil || strings.TrimSpace(identity.Subject) == "" || strings.TrimSpace(identity.Email) == "" ||
		(nonce != "" && subtle.ConstantTimeCompare([]byte(identity.Nonce), []byte(nonce)) != 1) {
		return nil, errors.New("SIWC identity validation failed")
	}
	return identity, nil
}

func (a Auth) Revoke(ctx context.Context, grant Grant, proxyURL string) error {
	if !validIssuedClientID(grant.ClientID) || grant.RefreshToken == "" {
		return errors.New("incomplete SIWC grant")
	}
	client, err := a.client(proxyURL)
	if err != nil {
		return err
	}
	body, status, err := authRequest(ctx, client, discoveryURL, nil)
	if err != nil || status != http.StatusOK {
		return errors.New("SIWC revocation metadata is unavailable")
	}
	var metadata struct {
		RevocationEndpoint string `json:"revocation_endpoint"`
	}
	if json.Unmarshal(body, &metadata) != nil || !validRevocationEndpoint(metadata.RevocationEndpoint) {
		return errors.New("SIWC revocation endpoint is missing or invalid")
	}
	_, status, err = authRequest(ctx, client, metadata.RevocationEndpoint, url.Values{
		"client_id":       {grant.ClientID},
		"token":           {grant.RefreshToken},
		"token_type_hint": {"refresh_token"},
	})
	if err != nil || status != http.StatusOK {
		return errors.New("SIWC remote token revocation was not confirmed")
	}
	return nil
}

func validRevocationEndpoint(raw string) bool {
	endpoint, err := url.Parse(raw)
	return err == nil && endpoint.Scheme == "https" && endpoint.Host == "auth.openai.com" &&
		endpoint.User == nil && endpoint.Path != "" && endpoint.RawQuery == "" &&
		!endpoint.ForceQuery && !strings.Contains(raw, "#")
}

func (a Auth) client(proxyURL string) (*http.Client, error) {
	var base *http.Client
	var err error
	if a.httpClient != nil {
		base, err = a.httpClient(proxyURL)
	} else {
		base, err = httpclient.GetClient(httpclient.Options{ProxyURL: proxyURL, Timeout: 15 * time.Second})
	}
	if err != nil || base == nil {
		return nil, errors.New("SIWC auth egress is unavailable")
	}
	client := *base
	client.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	return &client, nil
}

func authRequest(ctx context.Context, client *http.Client, endpoint string, form url.Values) ([]byte, int, error) {
	method := http.MethodGet
	var payload io.Reader
	if form != nil {
		method = http.MethodPost
		payload = strings.NewReader(form.Encode())
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, payload)
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Accept", "application/json")
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil || len(body) > maxResponseBytes {
		return nil, resp.StatusCode, errors.New("invalid SIWC authorization response body")
	}
	return body, resp.StatusCode, nil
}
