package repository

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	dbent "github.com/Wei-Shaw/sub2api/ent"
	dbaccount "github.com/Wei-Shaw/sub2api/ent/account"
	"github.com/Wei-Shaw/sub2api/internal/service"
)

var _ service.OpenAIOAuthRefreshSuccessRepository = (*accountRepository)(nil)
var _ service.OpenAIOAuthRefreshErrorRepository = (*accountRepository)(nil)
var _ service.OpenAIInferenceAuthErrorRepository = (*accountRepository)(nil)
var _ service.OpenAIFreePlanRepository = (*accountRepository)(nil)
var _ service.OpenAICredentialDisableRepository = (*accountRepository)(nil)
var _ service.OpenAIModelCooldownRepository = (*accountRepository)(nil)

// GetOpenAICachedInferenceAccount reads the current credential owner and
// scheduling state without loading the account's groups or proxy records.
func (r *accountRepository) GetOpenAICachedInferenceAccount(ctx context.Context, id int64) (*service.Account, error) {
	if scoped := r.accountTransactionScope(ctx); scoped != r {
		return scoped.GetOpenAICachedInferenceAccount(ctx, id)
	}
	if reader := r.committedOpenAIReads(ctx); reader != nil {
		const query = `SELECT id,platform,type,status,schedulable,credentials,proxy_id
 FROM accounts WHERE id=$1 AND deleted_at IS NULL`
		var row dbent.Account
		var credentials []byte
		err := reader.scan(ctx, &reader.inference, query, id, &row.ID, &row.Platform, &row.Type, &row.Status, &row.Schedulable, &credentials, &row.ProxyID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, service.ErrAccountNotFound
		}
		if err != nil {
			return nil, err
		}
		if len(credentials) > 0 {
			if err := json.Unmarshal(credentials, &row.Credentials); err != nil {
				return nil, err
			}
		}
		return accountEntityToService(&row), nil
	}
	row, err := r.client.Account.Query().Where(dbaccount.IDEQ(id), dbaccount.DeletedAtIsNil()).Select(
		dbaccount.FieldPlatform, dbaccount.FieldType, dbaccount.FieldStatus, dbaccount.FieldSchedulable,
		dbaccount.FieldCredentials, dbaccount.FieldProxyID,
	).Only(ctx)
	if err != nil {
		return nil, translatePersistenceError(err, service.ErrAccountNotFound, nil)
	}
	return accountEntityToService(row), nil
}

// Error accounts are excluded from the ordinary background refresh pager.
func (r *accountRepository) ListOpenAIOAuthRefreshErrors(ctx context.Context, afterID int64, limit int, message string) ([]service.Account, error) {
	rows, err := r.client.Account.Query().Where(
		dbaccount.IDGT(afterID), dbaccount.DeletedAtIsNil(), dbaccount.PlatformEQ(service.PlatformOpenAI),
		dbaccount.TypeEQ(service.AccountTypeOAuth), dbaccount.SchedulableEQ(true),
		dbaccount.StatusEQ(service.StatusError), dbaccount.ErrorMessageEQ(message),
	).Order(dbent.Asc(dbaccount.FieldID)).Limit(limit).All(ctx)
	if err != nil {
		return nil, err
	}
	return r.accountsToService(ctx, rows)
}

const openAIRefreshAccountMatch = `
		WHERE a.id = $2
			AND a.deleted_at IS NULL
			AND a.platform = $3
			AND a.type = $4
			AND a.credentials = $5::jsonb
			AND a.proxy_id IS NOT DISTINCT FROM $6`

const openAIRefreshAccountChangedOutbox = `
		RETURNING a.id
		)
		INSERT INTO scheduler_outbox (event_type, account_id, group_id, payload)
		SELECT $7, updated.id, NULL, NULL FROM updated`

func (r *accountRepository) UpdateOpenAIOAuthCredentialsIfUnchanged(ctx context.Context, id int64, expectedCredentials map[string]any, expectedProxyID *int64, credentials map[string]any) (bool, error) {
	credentialsJSON, err := json.Marshal(normalizeJSONMap(credentials))
	if err != nil {
		return false, err
	}
	const query = `
		WITH updated AS (
		UPDATE accounts AS a
		SET credentials = $1::jsonb, updated_at = NOW()` + openAIRefreshAccountMatch + openAIRefreshAccountChangedOutbox
	return r.applyOpenAIAuthUpdate(ctx, id, service.PlatformOpenAI, service.AccountTypeOAuth, expectedCredentials, expectedProxyID, query, string(credentialsJSON))
}

func (r *accountRepository) ApplyOpenAIFreePlanIfUnchanged(ctx context.Context, attempted *service.Account) (bool, error) {
	if !attempted.IsOpenAIOAuthLike() {
		return false, nil
	}
	const query = `
		WITH updated AS (
		UPDATE accounts AS a
		SET credentials = a.credentials || '{"plan_type":"free","subscription_expires_at":"","subscription_is_delinquent":null}'::jsonb,
			status = $1, schedulable = FALSE, updated_at = NOW()` + openAIRefreshAccountMatch + `
			AND (a.status <> $1 OR a.schedulable OR a.credentials ->> 'plan_type' IS DISTINCT FROM 'free')` + openAIRefreshAccountChangedOutbox
	return r.applyOpenAIAuthUpdate(ctx, attempted.ID, attempted.Platform, attempted.Type, attempted.Credentials, attempted.ProxyID, query, service.AccountStatusInactive)
}

// An inactive snapshot may predate a manual reactivation with the same credentials.
const disableOpenAIAccountIfUnchanged = `
		WITH updated AS (
		UPDATE accounts AS a
		SET status = $1, schedulable = FALSE, updated_at = NOW()` + openAIRefreshAccountMatch + `
			AND (a.status <> $1 OR a.schedulable)
			AND (NOT $8::boolean OR a.status = $1)`

func (r *accountRepository) DisableOpenAICredentialIfUnchanged(ctx context.Context, attempted *service.Account) (bool, error) {
	if !attempted.IsOpenAIOAuthLike() {
		return false, nil
	}
	const query = disableOpenAIAccountIfUnchanged + openAIRefreshAccountChangedOutbox
	return r.applyOpenAIAuthUpdate(ctx, attempted.ID, attempted.Platform, attempted.Type, attempted.Credentials, attempted.ProxyID, query,
		service.AccountStatusInactive, attempted.Status == service.AccountStatusInactive)
}

func openAIModelCooldownExpiredSQL(limit string) string {
	reset := ollamaCloudUsageParseRFC3339SQL("(" + limit + "->>'rate_limit_reset_at')")
	return "(" + reset + ")::timestamptz <= statement_timestamp()"
}

// Merge into the current row so concurrent rejections of distinct models do
// not overwrite one another. Recheck the deadline on that same row: a second
// response cannot extend an active cooldown or shorten a longer provider limit.
// Drop only this policy's expired entries, since clients can try arbitrary IDs.
var setOpenAIModelCooldownSQL = `
		WITH updated AS (
		UPDATE accounts AS a
		SET extra = jsonb_set(COALESCE(a.extra, '{}'::jsonb), '{model_rate_limits}',
				COALESCE((
					SELECT jsonb_object_agg(l.key, l.value)
					FROM jsonb_each(CASE WHEN jsonb_typeof(a.extra->'model_rate_limits') = 'object'
						THEN a.extra->'model_rate_limits' ELSE '{}'::jsonb END) AS l
					WHERE l.value->>'reason' IS DISTINCT FROM $11::text
						OR (` + openAIModelCooldownExpiredSQL("l.value") + `) IS NOT TRUE
				), '{}'::jsonb) || jsonb_build_object($8::text, $1::jsonb)),
			updated_at = NOW()` + openAIRefreshAccountMatch + `
			AND a.status = $10 AND a.schedulable
			AND jsonb_build_array(a.extra->'openai_passthrough', a.extra->'openai_oauth_passthrough',
				a.extra->'openai_passthrough_model_filter') = $9::jsonb
			AND COALESCE(` + openAIModelCooldownExpiredSQL("a.extra->'model_rate_limits'->$8::text") + `, TRUE)` + openAIRefreshAccountChangedOutbox

func (r *accountRepository) SetOpenAIModelCooldownIfUnchanged(ctx context.Context, attempted *service.Account, model string, until time.Time, reason string) (bool, error) {
	now := time.Now().UTC()
	if !attempted.IsOpenAICompatible() || !attempted.IsActive() || !attempted.Schedulable ||
		!service.ValidOpenAIModelCooldownKey(model) || !until.After(now) {
		return false, nil
	}
	// Model mappings and endpoint keys live in credentials. Match the passthrough
	// settings as well, without depending on volatile usage metadata.
	route, err := json.Marshal(service.OpenAIModelUnavailableRoute(attempted))
	if err != nil {
		return false, err
	}
	payload := map[string]string{
		"rate_limited_at":     now.Format(time.RFC3339Nano),
		"rate_limit_reset_at": until.UTC().Format(time.RFC3339Nano),
	}
	if reason = strings.TrimSpace(reason); reason != "" {
		payload["reason"] = reason
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return false, err
	}
	return r.applyOpenAIAuthUpdate(ctx, attempted.ID, attempted.Platform, attempted.Type, attempted.Credentials, attempted.ProxyID,
		setOpenAIModelCooldownSQL, string(raw), model, string(route), service.StatusActive, string(service.OpenAIModelUnavailableReason))
}

func (r *accountRepository) SetOpenAIOAuthRefreshErrorIfCredentialsUnchanged(ctx context.Context, id int64, expectedCredentials map[string]any, expectedProxyID *int64, errorMsg string) (bool, error) {
	// Status excludes this account. Preserve schedulable so ClearError after
	// a successful access test restores only accounts the administrator enabled.
	const query = `
		WITH updated AS (
		UPDATE accounts AS a
		SET error_message = $1, status = $8, updated_at = NOW()` + openAIRefreshAccountMatch + `
			AND a.status = $9` + openAIRefreshAccountChangedOutbox
	return r.applyOpenAIAuthUpdate(ctx, id, service.PlatformOpenAI, service.AccountTypeOAuth, expectedCredentials, expectedProxyID, query, errorMsg, service.StatusError, service.StatusActive)
}

func (r *accountRepository) SetOpenAIInferenceAuthErrorIfUnchanged(ctx context.Context, attempted *service.Account, errorMsg string) (bool, error) {
	if attempted == nil || !attempted.IsOpenAI() {
		return false, nil
	}
	const query = `
		WITH updated AS (
		UPDATE accounts AS a
		SET error_message = $1, status = $8, schedulable = FALSE, updated_at = NOW()` + openAIRefreshAccountMatch + `
			AND a.status = $9` + openAIRefreshAccountChangedOutbox
	return r.applyOpenAIAuthUpdate(ctx, attempted.ID, attempted.Platform, attempted.Type, attempted.Credentials, attempted.ProxyID, query, errorMsg, service.StatusError, service.StatusActive)
}

// The worker passes the error produced by this credential's rejected refresh.
// Match it again at write time so an administrator's stop or a later failure wins.
func (r *accountRepository) ClearOpenAIOAuthRefreshErrorIfCredentialsUnchanged(ctx context.Context, id int64, expectedCredentials map[string]any, expectedProxyID *int64, expectedErrorMessage string) (bool, error) {
	const query = `
		WITH updated AS (
		UPDATE accounts AS a
		SET error_message = '', status = $8, updated_at = NOW()` + openAIRefreshAccountMatch + `
			AND a.status = $9 AND a.schedulable AND a.error_message = $1` + openAIRefreshAccountChangedOutbox
	return r.applyOpenAIAuthUpdate(ctx, id, service.PlatformOpenAI, service.AccountTypeOAuth, expectedCredentials, expectedProxyID, query, expectedErrorMessage, service.StatusActive, service.StatusError)
}

func (r *accountRepository) applyOpenAIAuthUpdate(ctx context.Context, id int64, platform, accountType string, expectedCredentials map[string]any, expectedProxyID *int64, query, value string, extraArgs ...any) (bool, error) {
	if r == nil || r.sql == nil {
		return false, errors.New("account repository SQL executor is not configured")
	}
	if scoped := r.accountTransactionScope(ctx); scoped != r {
		applied, err := scoped.applyOpenAIAuthUpdate(ctx, id, platform, accountType, expectedCredentials, expectedProxyID, query, value, extraArgs...)
		if applied && err == nil {
			service.AfterAccountCommit(ctx, func(committed context.Context) { r.syncSchedulerAccountSnapshotDetached(committed, id) })
		}
		return applied, err
	}
	expectedJSON, err := json.Marshal(normalizeJSONMap(expectedCredentials))
	if err != nil {
		return false, err
	}
	args := []any{value, id, platform, accountType, string(expectedJSON), expectedProxyID, service.SchedulerOutboxEventAccountChanged}
	result, err := r.sql.ExecContext(ctx, query, append(args, extraArgs...)...)
	if err != nil {
		return false, err
	}
	rows, err := result.RowsAffected()
	if err != nil || rows == 0 {
		return false, err
	}
	r.syncSchedulerAccountSnapshotDetached(ctx, id)
	return true, nil
}
