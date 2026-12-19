package siwc

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
)

const (
	authorizationTTL = 15 * time.Minute
	protocolCodex    = "codex"
	protocolSIWC     = "siwc"
)

var errAccountChanged = errors.New("SIWC account changed during authorization")

type accountIdentity struct {
	Email     string
	Workspace string
	User      string
}

func identityOf(account *service.Account) accountIdentity {
	return accountIdentity{
		Email:     strings.ToLower(strings.TrimSpace(account.GetCredential("email"))),
		Workspace: account.GetCredential("chatgpt_account_id"),
		User:      account.GetCredential("chatgpt_user_id"),
	}
}

type storedGrant struct {
	Identity accountIdentity
	Grant    Grant
}

func (g storedGrant) bound(identity accountIdentity) bool {
	return g.Identity == identity && g.Grant.RefreshToken != ""
}

type pendingAuthorization struct {
	Session  Session
	Identity accountIdentity
	Revision int64
}

type store struct {
	db        *sql.DB
	sessions  *redis.Client
	encryptor service.SecretEncryptor
}

type grantRow struct {
	hostID   string
	revision int64
	protocol string
	proxyIDs []int64
	grant    storedGrant
}

func (s *store) read(ctx context.Context, ownerID, accountID int64) (grantRow, error) {
	row, err := s.scan(s.db.QueryRowContext(ctx, `
		SELECT host_id, revision, protocol, proxy_ids, grant_encrypted
		  FROM openai_siwc_grants WHERE account_id = $1 AND owner_user_id = $2`, accountID, ownerID))
	if errors.Is(err, sql.ErrNoRows) {
		return grantRow{protocol: protocolCodex, proxyIDs: []int64{}}, nil
	}
	return row, err
}

func (s *store) scan(source *sql.Row) (grantRow, error) {
	var row grantRow
	var ciphertext string
	var ids []byte
	if err := source.Scan(&row.hostID, &row.revision, &row.protocol, &ids, &ciphertext); err != nil {
		return grantRow{}, err
	}
	if err := json.Unmarshal(ids, &row.proxyIDs); err != nil {
		return grantRow{}, err
	}
	if ciphertext != "" {
		if err := s.open(ciphertext, &row.grant); err != nil {
			return grantRow{}, err
		}
	}
	return row, nil
}

// update serializes bind, revoke and refresh across replicas. It reads the
// current account identity under the same transaction as the grant update.
func (s *store) update(ctx context.Context, ownerID, accountID int64, identity accountIdentity, fn func(*grantRow) error) (grantRow, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return grantRow{}, err
	}
	defer tx.Rollback()

	var actual accountIdentity
	err = tx.QueryRowContext(ctx, `
		SELECT coalesce(credentials->>'email', ''),
		       coalesce(credentials->>'chatgpt_account_id', ''),
		       coalesce(credentials->>'chatgpt_user_id', '')
		  FROM accounts WHERE id = $1 AND deleted_at IS NULL AND platform = 'openai' AND type = 'oauth'
		  FOR SHARE`, accountID).Scan(&actual.Email, &actual.Workspace, &actual.User)
	actual.Email = strings.ToLower(strings.TrimSpace(actual.Email))
	if errors.Is(err, sql.ErrNoRows) || (err == nil && actual != identity) {
		return grantRow{}, errAccountChanged
	}
	if err != nil {
		return grantRow{}, err
	}

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO openai_siwc_grants (account_id, owner_user_id, host_id)
		VALUES ($1, $2, $3) ON CONFLICT (account_id) DO NOTHING`, accountID, ownerID, "urn:uuid:"+uuid.NewString()); err != nil {
		return grantRow{}, err
	}
	row, err := s.scan(tx.QueryRowContext(ctx, `
		SELECT host_id, revision, protocol, proxy_ids, grant_encrypted
		  FROM openai_siwc_grants WHERE account_id = $1 AND owner_user_id = $2 FOR UPDATE`, accountID, ownerID))
	if err != nil {
		return grantRow{}, err
	}
	previous, previousRevision := row.grant, row.revision
	previousProtocol, previousProxyIDs := row.protocol, row.proxyIDs
	if err := fn(&row); err != nil {
		return grantRow{}, err
	}
	if previous != row.grant && row.revision == previousRevision {
		row.revision++
	}
	if row.revision != previousRevision {
		ciphertext, err := s.seal(row.grant)
		if err != nil {
			return grantRow{}, err
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE openai_siwc_grants SET revision = $3, grant_encrypted = $4
			 WHERE account_id = $1 AND owner_user_id = $2`, accountID, ownerID, row.revision, ciphertext); err != nil {
			return grantRow{}, err
		}
	}
	if previousProtocol != row.protocol || !slices.Equal(previousProxyIDs, row.proxyIDs) {
		ids, err := json.Marshal(row.proxyIDs)
		if err != nil {
			return grantRow{}, err
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE openai_siwc_grants SET protocol = $3, proxy_ids = $4
			 WHERE account_id = $1 AND owner_user_id = $2`, accountID, ownerID, row.protocol, string(ids)); err != nil {
			return grantRow{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return grantRow{}, err
	}
	return row, nil
}

func authorizationKey(ownerID, accountID int64, state string) string {
	return "openai:siwc:authorize:" + strconv.FormatInt(ownerID, 10) + ":" + strconv.FormatInt(accountID, 10) + ":" + state
}

func (s *store) saveAuthorization(ctx context.Context, ownerID, accountID int64, pending pendingAuthorization) error {
	ciphertext, err := s.seal(pending)
	if err != nil {
		return err
	}
	return s.sessions.Set(ctx, authorizationKey(ownerID, accountID, pending.Session.State), ciphertext, authorizationTTL).Err()
}

func (s *store) takeAuthorization(ctx context.Context, ownerID, accountID int64, callback string) (pendingAuthorization, error) {
	var pending pendingAuthorization
	if len(callback) > maxCallbackLength || !strings.HasPrefix(callback, RedirectURI+"?") {
		return pending, ErrInvalidCallback
	}
	values, err := url.ParseQuery(strings.TrimPrefix(callback, RedirectURI+"?"))
	if err != nil || len(values["state"]) != 1 || len(values.Get("state")) > 128 || values.Get("state") == "" {
		return pending, ErrInvalidCallback
	}
	value, err := s.sessions.GetDel(ctx, authorizationKey(ownerID, accountID, values.Get("state"))).Result()
	if errors.Is(err, redis.Nil) {
		return pending, ErrInvalidCallback
	}
	if err != nil {
		return pending, err
	}
	err = s.open(value, &pending)
	return pending, err
}

func (s *store) seal(value any) (string, error) {
	plaintext, err := json.Marshal(value)
	if err != nil {
		return "", err
	}
	return s.encryptor.Encrypt(string(plaintext))
}

func (s *store) open(ciphertext string, target any) error {
	plaintext, err := s.encryptor.Decrypt(ciphertext)
	if err != nil {
		return err
	}
	return json.Unmarshal([]byte(plaintext), target)
}
