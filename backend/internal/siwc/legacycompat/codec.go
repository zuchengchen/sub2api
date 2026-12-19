// Package legacycompat preserves authorizations created by the private SIWC
// implementation during an upgrade and a rollback of the server binary.
package legacycompat

import (
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
)

// Encryptor protects a serialized grant using the key for its own storage format.
type Encryptor interface {
	Encrypt(string) (string, error)
	Decrypt(string) (string, error)
}

// These field names are the Go JSON layout written before the Ranxi port.
type legacyIdentity struct {
	Email     string
	Workspace string
	User      string
}

type legacyGrant struct {
	AccessToken, RefreshToken, Subject, Email, ClientID, HostID string
	ExpiresAt, EarliestRefreshAt                                time.Time
}

type legacyStoredGrant struct {
	Identity legacyIdentity
	Grant    legacyGrant
}

// nativeGrant matches the Ranxi side-grant JSON layout.
type nativeGrant struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	IDToken      string `json:"id_token"`
	ClientID     string `json:"client_id"`
	HostID       string `json:"host_id"`
	Subject      string `json:"subject"`
	Email        string `json:"email"`
	Workspace    string `json:"workspace"`
	Scope        string `json:"scope"`
	ExpiresAt    int64  `json:"expires_at"`
}

func readGrant[T any](cipher Encryptor, ciphertext string) (T, error) {
	var grant T
	if ciphertext == "" {
		return grant, nil
	}
	plain, err := cipher.Decrypt(ciphertext)
	if err != nil {
		return grant, errors.New("decrypt SIWC grant")
	}
	if err := json.Unmarshal([]byte(plain), &grant); err != nil {
		return grant, errors.New("decode SIWC grant")
	}
	return grant, nil
}

func writeGrant(cipher Encryptor, grant any) (string, error) {
	raw, err := json.Marshal(grant)
	if err != nil {
		return "", errors.New("encode SIWC grant")
	}
	ciphertext, err := cipher.Encrypt(string(raw))
	if err != nil {
		return "", errors.New("encrypt SIWC grant")
	}
	return ciphertext, nil
}

func importGrant(old legacyStoredGrant, current legacyIdentity, host string) (nativeGrant, error) {
	grant := old.Grant
	if old.Identity != current || grant.ClientID == "" || grant.Subject == "" {
		// The private implementation already treated a different account
		// snapshot or an empty grant as unavailable for inference.
		return nativeGrant{}, nil
	}
	if grant.HostID != host || !strings.EqualFold(grant.Email, current.Email) || current.Email == "" {
		return nativeGrant{}, errors.New("legacy SIWC grant identity differs from registration")
	}
	imported := nativeGrant{
		ClientID: grant.ClientID, HostID: host, Subject: grant.Subject,
		Email: grant.Email, Workspace: current.Workspace,
	}
	if grant.RefreshToken == "" {
		return imported, nil
	}
	if grant.AccessToken == "" {
		return nativeGrant{}, errors.New("legacy SIWC grant has no access token")
	}
	// The legacy token exchange required direct plan scope and persisted
	// neither the original scope string nor the optional ID token.
	imported.Scope = openai.SIWCDirectScope
	imported.AccessToken, imported.RefreshToken = grant.AccessToken, grant.RefreshToken
	if !grant.ExpiresAt.IsZero() {
		imported.ExpiresAt = grant.ExpiresAt.Unix()
	}
	return imported, nil
}

func projectGrant(current nativeGrant, old legacyStoredGrant, account legacyIdentity, host string) (legacyStoredGrant, error) {
	if current.ClientID == "" {
		// Keep the legacy registration and verified identity after local unlink,
		// but erase tokens so the old binary cannot use a revoked grant.
		old.Grant.AccessToken, old.Grant.RefreshToken = "", ""
		old.Grant.ExpiresAt, old.Grant.EarliestRefreshAt = time.Time{}, time.Time{}
		return old, nil
	}
	if current.Subject == "" || current.HostID != host || account.Email == "" ||
		!strings.EqualFold(current.Email, account.Email) || current.Workspace != account.Workspace {
		return legacyStoredGrant{}, errors.New("native SIWC grant identity differs from legacy registration")
	}
	result := legacyStoredGrant{
		Identity: account,
		Grant: legacyGrant{
			Subject: current.Subject, Email: current.Email, ClientID: current.ClientID, HostID: host,
		},
	}
	if !openai.HasSIWCPermission(current.Scope) || current.RefreshToken == "" {
		return result, nil
	}
	// Ranxi can invalidate an access token on a 401 while retaining the refresh
	// token. As a result the old binary must promptly attempt a refresh.
	result.Grant.AccessToken, result.Grant.RefreshToken = current.AccessToken, current.RefreshToken
	if current.ExpiresAt > 0 {
		result.Grant.ExpiresAt = time.Unix(current.ExpiresAt, 0).UTC()
	}
	if current.AccessToken == old.Grant.AccessToken && current.RefreshToken == old.Grant.RefreshToken {
		result.Grant.EarliestRefreshAt = old.Grant.EarliestRefreshAt
	}
	return result, nil
}
