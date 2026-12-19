package legacycompat

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

const (
	protocolKey  = "openai_siwc"
	proxyModeKey = "openai_proxy_mode"
	proxyIDsKey  = "openai_proxy_ids"
)

type Store struct {
	private Encryptor
	native  Encryptor
}

// New takes the old server encryptor and the native credential encryptor.
func New(private, native Encryptor) *Store {
	return &Store{private: private, native: native}
}

type nativeSlot struct {
	hostID, ciphertext, digest string
	found                      bool
}

type legacyRow struct {
	hostID, protocol, ciphertext string
	ownerID, revision            int64
	proxyIDs                     []byte
	found                        bool
}

type accountRow struct {
	identity legacyIdentity
	extra    map[string]json.RawMessage
	active   bool
}

func loadAccount(ctx context.Context, tx *sql.Tx, accountID int64) (accountRow, error) {
	var account accountRow
	var extra []byte
	err := tx.QueryRowContext(ctx, `
		SELECT COALESCE(credentials->>'email',''),
		       COALESCE(credentials->>'chatgpt_account_id',''),
		       COALESCE(credentials->>'chatgpt_user_id',''),
		       CASE WHEN jsonb_typeof(extra) = 'object' THEN extra ELSE '{}'::jsonb END,
		       deleted_at IS NULL AND platform = 'openai' AND type = 'oauth'
		         AND parent_account_id IS NULL
		  FROM accounts WHERE id = $1 FOR UPDATE`, accountID).Scan(
		&account.identity.Email, &account.identity.Workspace, &account.identity.User, &extra, &account.active)
	if err != nil {
		return account, err
	}
	account.identity.Email = strings.ToLower(strings.TrimSpace(account.identity.Email))
	return account, json.Unmarshal(extra, &account.extra)
}

func loadNative(ctx context.Context, tx *sql.Tx, accountID int64) (nativeSlot, error) {
	var slot nativeSlot
	err := tx.QueryRowContext(ctx, `
		SELECT host_id, credentials_ciphertext, legacy_projection_digest
		  FROM openai_siwc_credentials WHERE account_id = $1 FOR UPDATE`, accountID).
		Scan(&slot.hostID, &slot.ciphertext, &slot.digest)
	slot.found = err == nil
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return slot, err
}

func loadLegacy(ctx context.Context, tx *sql.Tx, accountID int64) (legacyRow, error) {
	var old legacyRow
	err := tx.QueryRowContext(ctx, `
		SELECT host_id, owner_user_id, revision, protocol, proxy_ids, grant_encrypted
		  FROM openai_siwc_grants WHERE account_id = $1 FOR UPDATE`, accountID).
		Scan(&old.hostID, &old.ownerID, &old.revision, &old.protocol, &old.proxyIDs, &old.ciphertext)
	old.found = err == nil
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return old, err
}

func (r legacyRow) digest() string {
	hash := sha256.New()
	// Fixed integers and length-prefixed strings delimit the persisted values,
	// including settings that the old binary updates without a new revision.
	fmt.Fprintf(hash, "%d:%d:%d:", r.ownerID, r.revision, len(r.hostID))
	hash.Write([]byte(r.hostID))
	fmt.Fprintf(hash, "%d:", len(r.protocol))
	hash.Write([]byte(r.protocol))
	fmt.Fprintf(hash, "%d:", len(r.proxyIDs))
	hash.Write(r.proxyIDs)
	hash.Write([]byte(r.ciphertext))
	return hex.EncodeToString(hash.Sum(nil))
}

// Reconcile imports the private records before the new binary accepts traffic.
// During a rollback, the old binary may have changed a projected record. Its
// changes are imported on the next startup. Old and new binaries must run in
// separate deployments so that only one can spend a rotating refresh token.
func (s *Store) Reconcile(ctx context.Context, db *sql.DB) ([]int64, error) {
	return visitAccounts(ctx, db, `
		SELECT account_id FROM openai_siwc_grants
		UNION
		SELECT account_id FROM openai_siwc_credentials WHERE legacy_projection_digest <> ''
		ORDER BY account_id`, s.reconcile)
}

func (s *Store) reconcile(ctx context.Context, tx *sql.Tx, accountID int64) error {
	account, err := loadAccount(ctx, tx, accountID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	slot, err := loadNative(ctx, tx, accountID)
	if err != nil {
		return err
	}
	old, err := loadLegacy(ctx, tx, accountID)
	if err != nil {
		return err
	}
	if !old.found {
		// A deletion by the private binary must also invalidate the projection.
		if slot.digest != "" {
			if err := saveAccountProtocol(ctx, tx, accountID, false); err != nil {
				return err
			}
			_, err = tx.ExecContext(ctx, `
				UPDATE openai_siwc_credentials
				   SET credentials_ciphertext = '', legacy_projection_digest = '',
				       updated_at = NOW() WHERE account_id = $1`, accountID)
		}
		return err
	}
	digest := old.digest()
	if digest == slot.digest {
		return nil
	}
	if !account.active {
		return errors.New("legacy SIWC grant belongs to an ineligible account")
	}
	if slot.digest == "" && slot.found {
		return errors.New("legacy and native SIWC registrations both exist")
	}
	legacy, err := readGrant[legacyStoredGrant](s.private, old.ciphertext)
	if err != nil {
		return err
	}
	grant, err := importGrant(legacy, account.identity, old.hostID)
	if err != nil {
		return err
	}
	var ciphertext string
	if grant.ClientID != "" {
		// If only the old protocol or proxies changed, retain the native hint
		// associated with the same issued identity and registration.
		prior, err := readGrant[nativeGrant](s.native, slot.ciphertext)
		if err != nil {
			return err
		}
		if prior.ClientID == grant.ClientID && prior.Subject == grant.Subject &&
			prior.HostID == grant.HostID && prior.AccessToken == grant.AccessToken &&
			prior.RefreshToken == grant.RefreshToken && grant.Scope != "" {
			grant.IDToken, grant.Scope = prior.IDToken, prior.Scope
		}
		ciphertext, err = writeGrant(s.native, grant)
		if err != nil {
			return err
		}
	}
	if err := importSettings(ctx, tx, accountID, account, old, slot.digest != ""); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `
		INSERT INTO openai_siwc_credentials
		    (account_id, host_id, credentials_ciphertext, legacy_projection_digest)
		VALUES ($1, $2, $3, $4)
		ON CONFLICT (account_id) DO UPDATE
		   SET host_id = EXCLUDED.host_id,
		       credentials_ciphertext = EXCLUDED.credentials_ciphertext,
		       legacy_projection_digest = EXCLUDED.legacy_projection_digest, updated_at = NOW()`,
		accountID, old.hostID, ciphertext, digest)
	return err
}

func saveAccountProtocol(ctx context.Context, tx *sql.Tx, accountID int64, enabled bool) error {
	_, err := tx.ExecContext(ctx, `
		WITH changed AS (
		    UPDATE accounts
		       SET extra = (CASE WHEN jsonb_typeof(extra) = 'object' THEN extra ELSE '{}'::jsonb END)
		                   || jsonb_build_object('openai_siwc', $2::boolean), updated_at = NOW()
		     WHERE id = $1 AND deleted_at IS NULL
		       AND extra->'openai_siwc' IS DISTINCT FROM to_jsonb($2::boolean)
		     RETURNING id
		)
		INSERT INTO scheduler_outbox (event_type, account_id)
		SELECT 'account_changed', id FROM changed`, accountID, enabled)
	return err
}

func importSettings(ctx context.Context, tx *sql.Tx, accountID int64, account accountRow, old legacyRow, known bool) error {
	account.extra[protocolKey] = json.RawMessage("false")
	if old.protocol == "siwc" {
		account.extra[protocolKey] = json.RawMessage("true")
		var ids []int64
		if err := json.Unmarshal(old.proxyIDs, &ids); err != nil {
			return errors.New("invalid legacy SIWC proxy configuration")
		}
		if len(ids) != 0 {
			if previous := account.extra[proxyModeKey]; !known && len(previous) != 0 {
				return errors.New("legacy SIWC proxies conflict with existing account proxy mode")
			}
			account.extra[proxyIDsKey] = json.RawMessage(old.proxyIDs)
			account.extra[proxyModeKey] = json.RawMessage(`"request"`)
		} else if known {
			if string(account.extra[proxyModeKey]) == `"request"` {
				account.extra[proxyModeKey] = json.RawMessage(`"single"`)
				delete(account.extra, proxyIDsKey)
			}
		}
	}
	raw, err := json.Marshal(account.extra)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `
		WITH changed AS (
		    UPDATE accounts SET extra = $2::jsonb, updated_at = NOW()
		     WHERE id = $1 AND extra IS DISTINCT FROM $2::jsonb
		     RETURNING id
		)
		INSERT INTO scheduler_outbox (event_type, account_id)
		SELECT 'account_changed', id FROM changed`, accountID, string(raw))
	return err
}

// Project updates the rollback copy inside the native credential transaction.
// Call it after locking the account and writing the native side grant, before
// the transaction commits.
func (s *Store) Project(ctx context.Context, tx *sql.Tx, accountID int64) error {
	return s.project(ctx, tx, accountID, true)
}

func (s *Store) project(ctx context.Context, tx *sql.Tx, accountID int64, credentialsChanged bool) error {
	slot, err := loadNative(ctx, tx, accountID)
	if err != nil || slot.digest == "" {
		return err
	}
	account, err := loadAccount(ctx, tx, accountID)
	if err != nil {
		return err
	}
	old, err := loadLegacy(ctx, tx, accountID)
	if err != nil {
		return err
	}
	if !account.active || !old.found || old.digest() != slot.digest || slot.hostID != old.hostID {
		return errors.New("legacy SIWC rollback record changed; reconcile before continuing")
	}
	if credentialsChanged {
		current, err := readGrant[nativeGrant](s.native, slot.ciphertext)
		if err != nil {
			return err
		}
		previous, err := readGrant[legacyStoredGrant](s.private, old.ciphertext)
		if err != nil {
			return err
		}
		projected, err := projectGrant(current, previous, account.identity, old.hostID)
		if err != nil {
			return err
		}
		if projected != previous {
			old.ciphertext, err = writeGrant(s.private, projected)
			if err != nil {
				return err
			}
			old.revision++
		}
	}
	if err := projectSettings(account.extra, &old); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `
		UPDATE openai_siwc_grants
		   SET revision = $3, grant_encrypted = $4, protocol = $5, proxy_ids = $6::jsonb
		 WHERE account_id = $1 AND owner_user_id = $2`,
		accountID, old.ownerID, old.revision, old.ciphertext, old.protocol, string(old.proxyIDs))
	if err != nil {
		return err
	}
	// PostgreSQL normalizes JSONB whitespace. Reload the projected value so
	// both readers fingerprint exactly the same representation.
	old, err = loadLegacy(ctx, tx, accountID)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `
		UPDATE openai_siwc_credentials SET legacy_projection_digest = $2 WHERE account_id = $1`,
		accountID, old.digest())
	return err
}

func projectSettings(extra map[string]json.RawMessage, row *legacyRow) error {
	row.protocol = "codex"
	if string(extra[protocolKey]) == "true" {
		row.protocol = "siwc"
	}
	switch string(extra[proxyModeKey]) {
	case "":
		// Old dedicated proxies may be dormant on a Codex-selected account.
	case `"single"`:
		row.proxyIDs = []byte("[]")
	case `"request"`:
		var ids []int64
		if err := json.Unmarshal(extra[proxyIDsKey], &ids); err != nil || len(ids) == 0 {
			return errors.New("invalid native SIWC proxy configuration for rollback")
		}
		row.proxyIDs = extra[proxyIDsKey]
	default:
		return errors.New("unknown native SIWC proxy mode for rollback")
	}
	return nil
}

// PrepareRollback copies settings saved independently of a native grant
// mutation. Stop the new API and its Worker before calling this operation.
func (s *Store) PrepareRollback(ctx context.Context, db *sql.DB) error {
	_, err := visitAccounts(ctx, db, `
		SELECT account_id FROM openai_siwc_credentials
		 WHERE legacy_projection_digest <> '' ORDER BY account_id`,
		func(ctx context.Context, tx *sql.Tx, accountID int64) error {
			return s.project(ctx, tx, accountID, false)
		})
	return err
}

func visitAccounts(ctx context.Context, db *sql.DB, query string, visit func(context.Context, *sql.Tx, int64) error) ([]int64, error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	for _, id := range ids {
		if err := visit(ctx, tx, id); err != nil {
			return nil, fmt.Errorf("SIWC legacy compatibility for account %d: %w", id, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return ids, nil
}
