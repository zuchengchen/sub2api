package siwc

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

const (
	testHostID  = "urn:uuid:1e38d382-d985-4ef8-a69c-1528eac562da"
	testClient  = "oaiapp_test"
	testSubject = "sub-verified-test"
	testEmail   = "test@example.com"
	testProxy   = "https://proxy.example.com"
)

func TestSIWCStart(t *testing.T) {
	for _, tc := range []struct {
		name, clientID, expectedClient, appName string
	}{
		{"first registration", "", dynamicClientID, "Sub2API"},
		{"returning sign in", testClient, testClient, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			session, err := GenerateSession(tc.clientID, testHostID)
			if err != nil {
				t.Fatal(err)
			}
			other, err := GenerateSession(tc.clientID, testHostID)
			if err != nil {
				t.Fatal(err)
			}
			if session.State == other.State || session.Nonce == other.Nonce || session.Verifier == other.Verifier {
				t.Fatal("authorization did not issue fresh state, nonce and PKCE")
			}
			raw, err := (Auth{}).Start(session)
			if err != nil {
				t.Fatal(err)
			}
			link, err := url.Parse(raw)
			if err != nil {
				t.Fatal(err)
			}
			query := link.Query()
			hash := sha256.Sum256([]byte(session.Verifier))
			if link.Scheme != "https" || link.Host != "auth.openai.com" || link.Path != "/api/accounts/authorize" ||
				query.Get("client_id") != tc.expectedClient || query.Get("agent_name_hint") != tc.appName ||
				query.Get("state") != session.State || query.Get("nonce") != session.Nonce ||
				query.Get("ext_agent_host_id") != testHostID || query.Get("redirect_uri") != RedirectURI ||
				query.Get("resource") != resource || query.Get("response_type") != "code" ||
				!hasDirectScope(query.Get("scope")) || query.Get("code_challenge_method") != "S256" ||
				query.Get("code_challenge") != base64.RawURLEncoding.EncodeToString(hash[:]) ||
				strings.Contains(raw, session.Verifier) {
				t.Fatal("incorrect SIWC authorization link")
			}
		})
	}
}

func TestSIWCCallback(t *testing.T) {
	session := Session{State: "expected-state"}
	for _, tc := range []struct {
		name, raw, clientID string
		want                error
	}{
		{"first registration", RedirectURI + "?state=expected-state&code=code%2Bencoded&client_id=oaiapp_test", "", nil},
		{"returning client omitted", RedirectURI + "?state=expected-state&code=code%2Bencoded", testClient, nil},
		{"returning client agrees", RedirectURI + "?state=expected-state&code=code%2Bencoded&client_id=oaiapp_test", testClient, nil},
		{"declined", RedirectURI + "?state=expected-state&error=access_denied", "", ErrConsentDenied},
		{"declined wrong state", RedirectURI + "?state=wrong&error=access_denied", "", ErrInvalidCallback},
		{"missing first client", RedirectURI + "?state=expected-state&code=secret", "", ErrInvalidCallback},
		{"registration identifier", RedirectURI + "?state=expected-state&code=secret&client_id=dynamic_agent_client", "", ErrInvalidCallback},
		{"returning client changed", RedirectURI + "?state=expected-state&code=secret&client_id=oaiapp_other", testClient, ErrInvalidCallback},
		{"returning client empty", RedirectURI + "?state=expected-state&code=secret&client_id=", testClient, ErrInvalidCallback},
		{"state mismatch", RedirectURI + "?state=wrong&code=secret&client_id=oaiapp_test", "", ErrInvalidCallback},
		{"missing code", RedirectURI + "?state=expected-state&client_id=oaiapp_test", "", ErrInvalidCallback},
		{"duplicate client", RedirectURI + "?state=expected-state&code=secret&client_id=oaiapp_test&client_id=oaiapp_other", "", ErrInvalidCallback},
		{"duplicate state", RedirectURI + "?state=expected-state&code=secret&client_id=oaiapp_test&st%61te=expected-state", "", ErrInvalidCallback},
		{"duplicate code", RedirectURI + "?state=expected-state&code=secret&client_id=oaiapp_test&code=secret", "", ErrInvalidCallback},
		{"duplicate error", RedirectURI + "?state=expected-state&error=access_denied&error=access_denied", "", ErrInvalidCallback},
		{"foreign scheme", "https://127.0.0.1:1455/auth/callback?state=expected-state&code=secret&client_id=oaiapp_test", "", ErrInvalidCallback},
		{"foreign host", "http://localhost:1455/auth/callback?state=expected-state&code=secret&client_id=oaiapp_test", "", ErrInvalidCallback},
		{"foreign port", "http://127.0.0.1:3555/auth/callback?state=expected-state&code=secret&client_id=oaiapp_test", "", ErrInvalidCallback},
		{"foreign path", "http://127.0.0.1:1455/callback?state=expected-state&code=secret&client_id=oaiapp_test", "", ErrInvalidCallback},
		{"encoded path", "http://127.0.0.1:1455/auth/%63allback?state=expected-state&code=secret&client_id=oaiapp_test", "", ErrInvalidCallback},
		{"with fragment", RedirectURI + "?state=expected-state&code=secret&client_id=oaiapp_test#fragment", "", ErrInvalidCallback},
		{"with credentials", "http://user:pass@127.0.0.1:1455/auth/callback?state=expected-state&code=secret&client_id=oaiapp_test", "", ErrInvalidCallback},
		{"malformed escape", RedirectURI + "?state=expected-state&code=%qz&client_id=oaiapp_test", "", ErrInvalidCallback},
	} {
		t.Run(tc.name, func(t *testing.T) {
			session.ClientID = tc.clientID
			code, client, err := parseCallback(session, tc.raw)
			if !errors.Is(err, tc.want) {
				t.Fatalf("parse callback error %v, want %v", err, tc.want)
			}
			if tc.want == nil && (code != "code+encoded" || client != testClient) {
				t.Fatal("callback did not preserve decoded code and selected client")
			}
			if tc.want != nil && (code != "" || client != "" || strings.Contains(err.Error(), "secret")) {
				t.Fatal("rejected callback exposed data")
			}
		})
	}
}

func TestSIWCExchangeAndRefresh(t *testing.T) {
	privateKey, keySet := newSigningKey(t)
	session, err := GenerateSession("", testHostID)
	if err != nil {
		t.Fatal(err)
	}
	var posts int
	early := time.Now().Add(29 * time.Minute).Unix()
	auth := newTestAuth(t, func(req *http.Request) *http.Response {
		switch req.URL.String() {
		case jwksURL:
			if req.Method != http.MethodGet {
				t.Fatal("JWKS request must use GET")
			}
			return authResponse(http.StatusOK, keySet)
		case tokenURL:
			posts++
			validateTokenForm(t, req)
			if posts == 1 {
				if req.PostForm.Get("grant_type") != "authorization_code" ||
					req.PostForm.Get("code_verifier") != session.Verifier ||
					req.PostForm.Get("redirect_uri") != RedirectURI || req.PostForm.Get("code") != "auth-code" {
					t.Fatal("incorrect authorization exchange")
				}
				return authResponse(http.StatusOK, jsonBody(t, map[string]any{
					"access_token": "access-initial", "refresh_token": "refresh-initial",
					"id_token":   signIdentity(t, privateKey, issuer, testClient, session.Nonce, testSubject, time.Now().Add(time.Minute)),
					"token_type": "Bearer", "scope": requestedScopes, "expires_in": 3600, "earliest_refresh_at": early,
				}))
			}
			if req.PostForm.Get("grant_type") != "refresh_token" ||
				req.PostForm.Get("refresh_token") != "refresh-initial" || req.PostForm.Has("scope") {
				t.Fatal("incorrect refresh exchange")
			}
			return authResponse(http.StatusOK, jsonBody(t, map[string]any{
				"access_token": "access-new", "refresh_token": "refresh-new",
				"token_type": "Bearer", "expires_in": 3600,
			}))
		default:
			t.Fatal("unexpected authorization upstream")
			return nil
		}
	})
	callback := RedirectURI + "?" + url.Values{
		"state": {session.State}, "code": {"auth-code"}, "client_id": {testClient},
	}.Encode()
	initial, err := auth.Complete(context.Background(), session, callback, testProxy)
	if err != nil {
		t.Fatal(err)
	}
	if initial.Subject != testSubject || initial.Email != testEmail || initial.ClientID != testClient ||
		initial.HostID != testHostID || initial.AccessToken != "access-initial" ||
		initial.RefreshToken != "refresh-initial" || initial.EarliestRefreshAt.Unix() != early ||
		time.Until(initial.ExpiresAt) < 59*time.Minute {
		t.Fatal("validated initial grant is incomplete")
	}
	updated, err := auth.Refresh(context.Background(), initial, testProxy)
	if err != nil {
		t.Fatal(err)
	}
	if updated.Subject != initial.Subject || updated.Email != initial.Email || updated.ClientID != initial.ClientID ||
		updated.HostID != initial.HostID || updated.AccessToken != "access-new" || updated.RefreshToken != "refresh-new" ||
		!updated.EarliestRefreshAt.IsZero() || posts != 2 {
		t.Fatal("rotated grant did not preserve validated identity and update credentials")
	}
}

func TestSIWCIdentityValidation(t *testing.T) {
	privateKey, keySet := newSigningKey(t)
	for _, tc := range []struct {
		name, issuer, clientID, nonce, subject string
		exp                                    time.Time
		valid                                  bool
	}{
		{"valid", issuer, testClient, "nonce", testSubject, time.Now().Add(time.Minute), true},
		{"wrong issuer", "https://other.example.com", testClient, "nonce", testSubject, time.Now().Add(time.Minute), false},
		{"wrong audience", issuer, "oaiapp_other", "nonce", testSubject, time.Now().Add(time.Minute), false},
		{"wrong nonce", issuer, testClient, "wrong", testSubject, time.Now().Add(time.Minute), false},
		{"missing subject", issuer, testClient, "nonce", "", time.Now().Add(time.Minute), false},
		{"expired", issuer, testClient, "nonce", testSubject, time.Now().Add(-time.Minute), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			token := signIdentity(t, privateKey, tc.issuer, tc.clientID, tc.nonce, tc.subject, tc.exp)
			subject, err := verifyIdentity(token, testClient, "nonce", []byte(keySet))
			if tc.valid {
				if err != nil || subject == nil || subject.Subject != testSubject || subject.Email != testEmail {
					t.Fatalf("valid signed identity failed validation: %v", err)
				}
			} else if err == nil || subject != nil {
				t.Fatal("invalid signed identity was accepted")
			}
		})
	}
	if _, err := verifyIdentity("not-an-id-token", testClient, "nonce", []byte(keySet)); err == nil {
		t.Fatal("malformed JWT was accepted")
	}
}

func TestSIWCRefreshErrors(t *testing.T) {
	_, keySet := newSigningKey(t)
	grant := Grant{ClientID: testClient, HostID: testHostID, Subject: testSubject, Email: testEmail, RefreshToken: "test-secret"}
	for _, tc := range []struct {
		name, body string
		status     int
		want       error
	}{
		{"terminal", `{"error":"refresh_token_reused","error_description":"test-secret"}`, 400, ErrRefreshRejected},
		{"ineligible", `{"error":"subscription_sharing_user_not_eligible","error_description":"test-secret"}`, 403, errAccountIneligible},
		{"temporary", `{"error":"server_error","error_description":"test-secret"}`, 503, nil},
		{"narrowed scope", `{"access_token":"new","refresh_token":"replacement","token_type":"Bearer","expires_in":3600,"scope":"offline_access"}`, 200, ErrPlanUsageDenied},
		{"missing rotated token", `{"access_token":"new","token_type":"Bearer","expires_in":3600}`, 200, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			auth := newTestAuth(t, func(req *http.Request) *http.Response {
				if req.URL.String() == jwksURL {
					return authResponse(http.StatusOK, keySet)
				}
				if req.URL.String() != tokenURL {
					t.Fatal("unexpected refresh upstream")
				}
				return authResponse(tc.status, tc.body)
			})
			result, err := auth.Refresh(context.Background(), grant, testProxy)
			if err == nil || result != (Grant{}) || (tc.want != nil && !errors.Is(err, tc.want)) ||
				(tc.want == nil && errors.Is(err, ErrRefreshRejected)) || strings.Contains(err.Error(), grant.RefreshToken) {
				t.Fatalf("unexpected refresh failure classification: %v", err)
			}
		})
	}
}

func TestSIWCRejectRedirectAndForeignRevocationEndpoint(t *testing.T) {
	grant := Grant{ClientID: testClient, RefreshToken: "revoke-secret"}
	const endpoint = issuer + "/api/accounts/oauth/revoke"
	for _, tc := range []struct {
		name, advertised string
		redirect, valid  bool
	}{
		{"same issuer", endpoint, false, true},
		{"different issuer", "https://other.example.com/steal", false, false},
		{"redirect after post", endpoint, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			posts := 0
			auth := newTestAuth(t, func(req *http.Request) *http.Response {
				switch req.URL.String() {
				case discoveryURL:
					return authResponse(http.StatusOK, jsonBody(t, map[string]any{"revocation_endpoint": tc.advertised}))
				case endpoint:
					posts++
					if req.Method != http.MethodPost || req.ParseForm() != nil || req.PostForm.Get("token") != grant.RefreshToken ||
						req.PostForm.Get("client_id") != grant.ClientID || req.PostForm.Get("token_type_hint") != "refresh_token" {
						t.Fatal("incorrect SIWC revocation form")
					}
					if tc.redirect {
						resp := authResponse(http.StatusTemporaryRedirect, "")
						resp.Header.Set("Location", "https://other.example.com/steal")
						return resp
					}
					return authResponse(http.StatusOK, "")
				default:
					t.Fatal("revocation followed an unexpected URL")
					return nil
				}
			})
			err := auth.Revoke(context.Background(), grant, testProxy)
			if (err == nil) != tc.valid {
				t.Fatalf("revocation returned incorrect outcome: %v", err)
			}
			if (tc.advertised == endpoint && posts != 1) || (tc.advertised != endpoint && posts != 0) {
				t.Fatalf("revocation made %d external POST requests", posts)
			}
		})
	}
}

func validateTokenForm(t *testing.T, req *http.Request) {
	t.Helper()
	if req.Method != http.MethodPost || req.Header.Get("Content-Type") != "application/x-www-form-urlencoded" ||
		req.ParseForm() != nil || req.PostForm.Get("client_id") != testClient || req.PostForm.Get("resource") != resource {
		t.Fatal("incorrect SIWC token request")
	}
}

func newSigningKey(t *testing.T) (*rsa.PrivateKey, string) {
	t.Helper()
	privateKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	keySet := jsonBody(t, map[string]any{"keys": []map[string]string{{
		"kid": "test", "kty": "RSA", "n": base64.RawURLEncoding.EncodeToString(privateKey.N.Bytes()),
		"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(privateKey.E)).Bytes()),
	}}})
	return privateKey, keySet
}

func signIdentity(t *testing.T, key *rsa.PrivateKey, issuer, client, nonce, subject string, expiresAt time.Time) string {
	t.Helper()
	token := jwt.NewWithClaims(jwt.SigningMethodRS256, identityClaims{
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer: issuer, Subject: subject, Audience: jwt.ClaimStrings{client}, ExpiresAt: jwt.NewNumericDate(expiresAt),
		},
		Email: testEmail, Nonce: nonce,
	})
	token.Header["kid"] = "test"
	raw, err := token.SignedString(key)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func jsonBody(t *testing.T, data any) string {
	t.Helper()
	buffer, err := json.Marshal(data)
	if err != nil {
		t.Fatal(err)
	}
	return string(buffer)
}

func authResponse(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}
}

type authTransport func(*http.Request) *http.Response

func (transport authTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	defer func() {
		if req.Body != nil {
			_ = req.Body.Close()
		}
	}()
	return transport(req), nil
}

func newTestAuth(t *testing.T, transport authTransport) Auth {
	t.Helper()
	return Auth{httpClient: func(proxyURL string) (*http.Client, error) {
		if proxyURL != testProxy {
			t.Fatal("SIWC did not use the selected proxy")
		}
		return &http.Client{Transport: transport}, nil
	}}
}
