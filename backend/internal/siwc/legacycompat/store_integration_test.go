//go:build integration

package legacycompat_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/repository"
	"github.com/Wei-Shaw/sub2api/internal/siwc/legacycompat"
	"github.com/Wei-Shaw/sub2api/migrations"
	_ "github.com/lib/pq"
	"github.com/stretchr/testify/require"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
)

func TestLegacySIWCRollbackUsesCurrentRotatingGrant(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()

	pg, err := tcpostgres.Run(ctx, "postgres:18.1-alpine3.23",
		tcpostgres.WithDatabase("siwc_legacy_compat"), tcpostgres.WithUsername("postgres"),
		tcpostgres.WithPassword("postgres"), tcpostgres.BasicWaitStrategies())
	require.NoError(t, err)
	t.Cleanup(func() { _ = pg.Terminate(context.Background()) })
	dsn, err := pg.ConnectionString(ctx, "sslmode=disable")
	require.NoError(t, err)
	db, err := sql.Open("postgres", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	_, err = db.ExecContext(ctx, `
		CREATE TABLE users (id BIGINT PRIMARY KEY, deleted_at TIMESTAMPTZ);
		CREATE TABLE accounts (
		    id BIGINT PRIMARY KEY, deleted_at TIMESTAMPTZ,
		    parent_account_id BIGINT, platform TEXT NOT NULL DEFAULT 'openai',
		    type TEXT NOT NULL DEFAULT 'oauth', credentials JSONB NOT NULL,
		    extra JSONB, updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		);
		CREATE TABLE scheduler_outbox (
		    id BIGSERIAL PRIMARY KEY, event_type TEXT NOT NULL, account_id BIGINT NOT NULL
		);
		CREATE TABLE openai_siwc_credentials (
		    account_id BIGINT PRIMARY KEY REFERENCES accounts(id) ON DELETE CASCADE,
		    host_id TEXT NOT NULL,
		    credentials_ciphertext TEXT NOT NULL DEFAULT '',
		    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		);`)
	require.NoError(t, err)
	for _, migration := range []string{"278_openai_siwc.sql", "303_ranxi_siwc_legacy_compat.sql"} {
		script, err := migrations.FS.ReadFile(migration)
		require.NoError(t, err)
		_, err = db.ExecContext(ctx, string(script))
		require.NoError(t, err)
	}

	serverCipher, err := repository.NewAESEncryptor(&config.Config{Totp: config.TotpConfig{EncryptionKey: strings.Repeat("ab", 32)}})
	require.NoError(t, err)
	nativeCipher, err := repository.NewAESEncryptor(&config.Config{Totp: config.TotpConfig{EncryptionKey: strings.Repeat("bc", 32)}})
	require.NoError(t, err)
	bridge := legacycompat.New(serverCipher, nativeCipher)
	account := legacyIdentity{Email: "fixture@example.test", Workspace: "workspace", User: "codex-user"}
	const host = "urn:uuid:synthetic-host"
	const primary = `{"email":"fixture@example.test","chatgpt_account_id":"workspace","chatgpt_user_id":"codex-user","access_token":"codex-primary"}`

	_, err = db.ExecContext(ctx, `
		INSERT INTO users(id) VALUES (10);
		INSERT INTO accounts(id,credentials,extra) VALUES
			(20, '{"email":"fixture@example.test","chatgpt_account_id":"workspace","chatgpt_user_id":"codex-user","access_token":"codex-primary"}', '{"unrelated":12}'),
			(21, '{"email":"fixture@example.test","chatgpt_account_id":"workspace","chatgpt_user_id":"codex-user","access_token":"codex-primary"}', '{}');`)
	require.NoError(t, err)

	// The fixture uses the raw JSON layout produced by the old binary.
	// Tokens are synthetic and their lifecycle is checked by the mock issuer.
	const oldEncoded = `{"Identity":{"Email":"fixture@example.test","Workspace":"workspace","User":"codex-user"},"Grant":{"AccessToken":"old-access","RefreshToken":"old-refresh","Subject":"subscriber","Email":"fixture@example.test","ClientID":"issued-client","HostID":"urn:uuid:synthetic-host","ExpiresAt":"2026-12-01T00:00:00Z","EarliestRefreshAt":"2026-11-30T00:00:00Z"}}`
	oldCiphertext, err := serverCipher.Encrypt(oldEncoded)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `
		INSERT INTO openai_siwc_grants(account_id,owner_user_id,host_id,revision,protocol,proxy_ids,grant_encrypted)
		VALUES (20,10,$1,5,'siwc','[61,62]',$2), (21,10,$1,0,'codex','[63]','')`, host, oldCiphertext)
	require.NoError(t, err)

	readNative := func() (nativeGrant, string) {
		t.Helper()
		var ciphertext string
		require.NoError(t, db.QueryRowContext(ctx, `
			SELECT credentials_ciphertext FROM openai_siwc_credentials WHERE account_id=20`).Scan(&ciphertext))
		grant := decodeFixture[nativeGrant](t, nativeCipher, ciphertext)
		return grant, ciphertext
	}
	readPrivate := func() (legacyStoredGrant, string) {
		t.Helper()
		var ciphertext string
		require.NoError(t, db.QueryRowContext(ctx, `
			SELECT grant_encrypted FROM openai_siwc_grants WHERE account_id=20`).Scan(&ciphertext))
		grant := decodeFixture[legacyStoredGrant](t, serverCipher, ciphertext)
		return grant, ciphertext
	}
	writeNative := func(expected string, grant nativeGrant) {
		t.Helper()
		tx, err := db.BeginTx(ctx, nil)
		require.NoError(t, err)
		defer tx.Rollback()
		var id int64
		require.NoError(t, tx.QueryRowContext(ctx, "SELECT id FROM accounts WHERE id=20 FOR UPDATE").Scan(&id))
		ciphertext := encodeFixture(t, nativeCipher, grant)
		res, err := tx.ExecContext(ctx, `
			UPDATE openai_siwc_credentials SET credentials_ciphertext=$1 WHERE account_id=20 AND credentials_ciphertext=$2`,
			ciphertext, expected)
		require.NoError(t, err)
		count, err := res.RowsAffected()
		require.NoError(t, err)
		require.EqualValues(t, 1, count, "only the current native ciphertext can commit")
		require.NoError(t, bridge.Project(ctx, tx, 20))
		require.NoError(t, tx.Commit())
	}

	reconciled, err := bridge.Reconcile(ctx, db)
	require.NoError(t, err)
	require.Equal(t, []int64{20, 21}, reconciled)
	var events int
	require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM scheduler_outbox WHERE event_type='account_changed'").Scan(&events))
	require.Equal(t, 2, events)
	grant, expected := readNative()
	require.Equal(t, nativeGrant{
		AccessToken: "old-access", RefreshToken: "old-refresh", ClientID: "issued-client",
		HostID: host, Subject: "subscriber", Email: account.Email, Workspace: "workspace",
		Scope: "chatgpt.tokens.use.direct", ExpiresAt: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC).Unix(),
	}, grant)
	var savedCredentials, savedExtra string
	require.NoError(t, db.QueryRowContext(ctx, "SELECT credentials, extra FROM accounts WHERE id=20").Scan(&savedCredentials, &savedExtra))
	require.JSONEq(t, primary, savedCredentials)
	require.JSONEq(t, `{"openai_siwc":true,"openai_proxy_mode":"request","openai_proxy_ids":[61,62],"unrelated":12}`, savedExtra)
	var unbound, dormant string
	require.NoError(t, db.QueryRowContext(ctx, `
		SELECT credentials_ciphertext, extra FROM openai_siwc_credentials JOIN accounts ON accounts.id=account_id WHERE account_id=21`).
		Scan(&unbound, &dormant))
	require.Empty(t, unbound)
	require.JSONEq(t, `{"openai_siwc":false}`, dormant)
	_, err = bridge.Reconcile(ctx, db)
	require.NoError(t, err)
	_, same := readNative()
	require.Equal(t, expected, same, "restart cannot rewrite a still current grant")

	_, err = db.ExecContext(ctx, "UPDATE openai_siwc_grants SET proxy_ids='[60,61]' WHERE account_id=20")
	require.NoError(t, err)
	_, err = bridge.Reconcile(ctx, db)
	require.NoError(t, err)
	grant, expected = readNative()
	require.Equal(t, "old-refresh", grant.RefreshToken)
	require.NoError(t, db.QueryRowContext(ctx, "SELECT extra->'openai_proxy_ids' FROM accounts WHERE id=20").Scan(&savedExtra))
	require.JSONEq(t, `[60,61]`, savedExtra, "legacy proxy changes are visible even without a revision change")

	issuer := syntheticIssuer{current: "old-refresh"}
	a, rotated, ok := issuer.rotate(grant.RefreshToken, "ranxi")
	require.True(t, ok)
	grant.AccessToken, grant.RefreshToken, grant.IDToken = a, rotated, "synthetic-hint"
	grant.ExpiresAt = time.Date(2027, 1, 2, 0, 0, 0, 0, time.UTC).Unix()
	writeNative(expected, grant)
	_, _, reused := issuer.rotate("old-refresh", "duplicate")
	require.False(t, reused)

	readBeforeRollback, _ := readPrivate()
	require.Equal(t, "ranxi-refresh", readBeforeRollback.Grant.RefreshToken)
	require.Equal(t, account, readBeforeRollback.Identity)
	_, err = db.ExecContext(ctx, `
		UPDATE accounts SET extra = jsonb_set(extra, '{openai_proxy_ids}', '[62]'::jsonb) WHERE id=20`)
	require.NoError(t, err)
	require.NoError(t, bridge.PrepareRollback(ctx, db))

	private, _ := readPrivate()
	a, rotated, ok = issuer.rotate(private.Grant.RefreshToken, "private")
	require.True(t, ok)
	require.Equal(t, "private-refresh", rotated)
	private.Grant.AccessToken, private.Grant.RefreshToken = a, rotated
	legacyUpdated := encodeFixture(t, serverCipher, private)
	_, err = db.ExecContext(ctx, `
		UPDATE openai_siwc_grants SET grant_encrypted=$1, revision=revision+1,
		                              proxy_ids='[66]', protocol='siwc' WHERE account_id=20`, legacyUpdated)
	require.NoError(t, err)

	_, err = bridge.Reconcile(ctx, db)
	require.NoError(t, err)
	grant, expected = readNative()
	require.Equal(t, "private-refresh", grant.RefreshToken)
	require.Equal(t, "subscriber", grant.Subject)
	require.NoError(t, db.QueryRowContext(ctx, "SELECT credentials, extra FROM accounts WHERE id=20").Scan(&savedCredentials, &savedExtra))
	require.JSONEq(t, primary, savedCredentials)
	require.JSONEq(t, `{"openai_siwc":true,"openai_proxy_mode":"request","openai_proxy_ids":[66],"unrelated":12}`, savedExtra)

	// Make a native grant incapable of inference while retaining its client
	// registration. The old binary sees revoked credentials after rollback.
	grant.Scope = "openid email"
	writeNative(expected, grant)
	cleared, _ := readPrivate()
	require.Empty(t, cleared.Grant.RefreshToken)
	require.Equal(t, "issued-client", cleared.Grant.ClientID)
	require.Equal(t, "subscriber", cleared.Grant.Subject)
	require.Equal(t, 2, issuer.spent)
}

type syntheticIssuer struct {
	mu      sync.Mutex
	current string
	spent   int
}

func (s *syntheticIssuer) rotate(presented, next string) (string, string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if presented == "" || presented != s.current {
		return "", "", false
	}
	s.spent++
	s.current = next + "-refresh"
	return next + "-access", s.current, true
}

// Fixtures deliberately deserialize the public data formats without reusing
// the conversion code under test.
type legacyIdentity struct {
	Email, Workspace, User string
}

type legacyStoredGrant struct {
	Identity legacyIdentity
	Grant    struct {
		AccessToken, RefreshToken, Subject, Email, ClientID, HostID string
		ExpiresAt, EarliestRefreshAt                                time.Time
	}
}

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

func decodeFixture[T any](t *testing.T, cipher legacycompat.Encryptor, encoded string) T {
	t.Helper()
	plain, err := cipher.Decrypt(encoded)
	require.NoError(t, err)
	var grant T
	require.NoError(t, json.Unmarshal([]byte(plain), &grant))
	return grant
}

func encodeFixture(t *testing.T, cipher legacycompat.Encryptor, grant any) string {
	t.Helper()
	raw, err := json.Marshal(grant)
	require.NoError(t, err)
	encoded, err := cipher.Encrypt(string(raw))
	require.NoError(t, err)
	return encoded
}
