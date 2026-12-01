package repository

import (
	"context"
	"encoding/json"
	"maps"
	"strings"
	"time"

	dbent "github.com/Wei-Shaw/sub2api/ent"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/lib/pq"
)

const (
	codexCreditsSnapshotKey       = "codex_credits_snapshot"
	codexResetCreditSnapshotKey   = "codex_reset_credit_snapshot"
	codexCreditOwnerChangedKey    = "codex_reset_credit_owner_changed_at_us"
	codexUsageObservedAtKey       = "codex_usage_observed_at_us"
	openAINonQuotaResetAtKey      = "openai_non_quota_rate_limit_reset_at"
	openAICreditsGuardResetAtKey  = "openai_credits_guard_rate_limit_reset_at"
	openAIQuotaLastRejectionAtKey = "openai_usage_limit_last_rejected_at_us"
	// Legacy writers derived one deadline from a relative header and another
	// from the absolute 429 reset. Allow a short gap when no source was stored.
	openAILegacyQuotaResetSkew = 10 * time.Second
)

var codexWindowKeys = []string{
	"codex_usage_updated_at", codexUsageObservedAtKey,
	"codex_primary_used_percent", "codex_primary_reset_after_seconds", "codex_primary_reset_at", "codex_primary_window_minutes",
	"codex_secondary_used_percent", "codex_secondary_reset_after_seconds", "codex_secondary_reset_at", "codex_secondary_window_minutes",
	"codex_primary_over_secondary_percent",
	"codex_5h_used_percent", "codex_5h_reset_after_seconds", "codex_5h_reset_at", "codex_5h_window_minutes",
	"codex_7d_used_percent", "codex_7d_reset_after_seconds", "codex_7d_reset_at", "codex_7d_window_minutes",
}

func hasCodexWindowFields(extra map[string]any) bool {
	for _, key := range codexWindowKeys {
		if _, ok := extra[key]; ok {
			return true
		}
	}
	return false
}

// Older callers supply only the RFC3339 sample time or a directly observed
// subset of window fields. Give those writes the same ordering as new probes.
func versionCodexWindowUpdates(updates map[string]any) map[string]any {
	if _, ok := updates[codexUsageObservedAtKey]; ok || !hasCodexWindowFields(updates) {
		return updates
	}
	raw, _ := updates["codex_usage_updated_at"].(string)
	at, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		at = time.Now()
	}
	versioned := maps.Clone(updates)
	versioned[codexUsageObservedAtKey] = at.UnixMicro()
	return versioned
}

// A refresh may complete after another refresh, a redemption, or an account
// reauthorization. Apply the comparison to each field on the locked UPDATE row
// so the windows, points and reset credits can advance independently.
var codexQuotaSnapshotPatchSQL = `COALESCE((
	SELECT jsonb_object_agg(patch.key, patch.value)
	FROM jsonb_each($1::jsonb) AS patch
	WHERE CASE
		WHEN patch.key IN ('` + codexCreditsSnapshotKey + `', '` + codexResetCreditSnapshotKey + `') THEN
			patch.value = 'null'::jsonb OR (platform = 'openai' AND type = 'oauth'
			AND NOT EXISTS (
				SELECT 1
				FROM (VALUES (extra -> patch.key -> 'query_started_at_us'),
				             (extra -> '` + codexCreditOwnerChangedKey + `')) AS version(started_at)
				WHERE jsonb_typeof(version.started_at) = 'number'
					AND (jsonb_typeof(patch.value -> 'query_started_at_us') IS DISTINCT FROM 'number'
						OR version.started_at > (patch.value -> 'query_started_at_us'))
			))
		WHEN patch.key IN ('` + strings.Join(codexWindowKeys, "', '") + `') THEN
			(NOT ($1::jsonb ?| ARRAY['` + codexCreditsSnapshotKey + `','` + codexResetCreditSnapshotKey + `'])
			 OR (platform = 'openai' AND type = 'oauth'))
			AND jsonb_typeof($1::jsonb -> '` + codexUsageObservedAtKey + `') = 'number'
			AND ($1::jsonb -> '` + codexUsageObservedAtKey + `') >= GREATEST(
				CASE WHEN jsonb_typeof(extra -> '` + codexUsageObservedAtKey + `') = 'number'
				     THEN extra -> '` + codexUsageObservedAtKey + `'
				     ELSE to_jsonb(EXTRACT(EPOCH FROM (` + ollamaCloudUsageParseRFC3339SQL("(extra ->> 'codex_usage_updated_at')") + `)::timestamptz) * 1000000) END,
				CASE WHEN jsonb_typeof(extra -> '` + codexCreditOwnerChangedKey + `') = 'number'
				     THEN extra -> '` + codexCreditOwnerChangedKey + `' END,
				'0'::jsonb)
		ELSE true
	END
), '{}'::jsonb)`

func accountExtraPatchSQL(updates map[string]any) string {
	_, hasPoints := updates[codexCreditsSnapshotKey]
	_, hasCount := updates[codexResetCreditSnapshotKey]
	_, hasWindows := updates[codexUsageObservedAtKey]
	if hasPoints || hasCount || hasWindows {
		return codexQuotaSnapshotPatchSQL
	}
	return "$1::jsonb"
}

// RecoverOpenAIQuotaCooldown applies a healthy observation only if it is
// still current on the same OAuth account. The update and the scheduler event
// commit together.
func (r *accountRepository) RecoverOpenAIQuotaCooldown(ctx context.Context, id int64, queryStartedAt, limitedAt time.Time, missing5h, missing7d bool) error {
	repo := r.accountTransactionScope(ctx)
	keysToRemove := []string{service.OpenAIQuotaCooldownExtraKey, service.OpenAIQuotaProvisionalExtraKey,
		openAINonQuotaResetAtKey, openAICreditsGuardResetAtKey, openAIQuotaLastRejectionAtKey}
	for _, key := range codexWindowKeys {
		if (missing5h && strings.HasPrefix(key, "codex_5h_")) || (missing7d && strings.HasPrefix(key, "codex_7d_")) {
			keysToRemove = append(keysToRemove, key)
		}
	}
	result, err := repo.sql.ExecContext(ctx, `
		WITH updated AS (
			UPDATE accounts SET
				rate_limited_at = CASE WHEN `+openAINonQuotaDeadlineSQL+` IS NOT NULL THEN rate_limited_at END,
				rate_limit_reset_at = `+openAINonQuotaDeadlineSQL+`, updated_at = NOW(),
				extra = (extra - $4::text[]) || jsonb_build_object($5::text, $3::bigint)
			WHERE id = $1 AND platform = 'openai' AND type = 'oauth' AND deleted_at IS NULL
				AND rate_limit_reset_at > NOW() AND rate_limited_at = $12 AND rate_limited_at < $2
				AND extra -> $6::text = to_jsonb($3::bigint)
				AND (jsonb_typeof(`+codexCreditsObservationSQL+`) IS DISTINCT FROM 'number' OR `+codexCreditsObservationSQL+` <= to_jsonb($3::bigint))
				AND (jsonb_typeof(extra -> $7::text) IS DISTINCT FROM 'number' OR extra -> $7::text < to_jsonb($3::bigint))
				AND (jsonb_typeof(extra -> $8::text) = 'number' OR jsonb_typeof(extra -> $10::text) = 'number')
				AND (jsonb_typeof(extra -> $11::text) IS DISTINCT FROM 'number' OR extra -> $11::text < to_jsonb($3::bigint))
			RETURNING id
		)
		INSERT INTO scheduler_outbox (event_type, account_id)
		SELECT $13, updated.id FROM updated`,
		id, queryStartedAt, queryStartedAt.UnixMicro(), pq.Array(keysToRemove), service.OpenAIQuotaRecoveredAtExtraKey,
		codexUsageObservedAtKey, codexCreditOwnerChangedKey, service.OpenAIQuotaCooldownExtraKey,
		openAILegacyQuotaResetSkew.Seconds(), openAICreditsGuardResetAtKey, openAIQuotaLastRejectionAtKey, limitedAt, service.SchedulerOutboxEventAccountChanged)
	if err != nil {
		return err
	}
	changed, err := result.RowsAffected()
	if err != nil || changed == 0 {
		return err
	}
	service.AfterAccountCommit(ctx, func(propagationCtx context.Context) {
		r.syncSchedulerAccountSnapshotDetached(propagationCtx, id)
	})
	return nil
}

// Every quota response updates this envelope, even without usage windows.
const codexCreditsObservationSQL = `(extra -> '` + codexCreditsSnapshotKey + `' -> 'query_started_at_us')`

// A recorded independent limit wins. Older rows lack that provenance, so
// keep a deadline that materially exceeds the provider's quota reset.
const openAINonQuotaDeadlineSQL = `CASE
	WHEN ` + openAINonQuotaResetEpochSQL + ` > EXTRACT(EPOCH FROM NOW()) THEN to_timestamp(` + openAINonQuotaResetEpochSQL + `)
	WHEN NOT (extra ?| ARRAY['` + openAINonQuotaResetAtKey + `', $10::text])
		AND EXTRACT(EPOCH FROM rate_limit_reset_at) > (extra ->> $8::text)::numeric + $9::numeric
		THEN rate_limit_reset_at
END`

const openAINonQuotaResetEpochSQL = `(CASE WHEN jsonb_typeof(extra -> '` + openAINonQuotaResetAtKey + `') = 'number'
	THEN (extra ->> '` + openAINonQuotaResetAtKey + `')::numeric ELSE 0 END)`

// Called while an ordinary edit holds the account row lock. Quota observations
// belong to the upstream owner, including across a token or proxy rotation.
func mergeCodexQuotaSnapshots(ctx context.Context, client *dbent.Client, account *service.Account, extra, current map[string]any, identityUnchanged bool) error {
	keys := [...]string{codexCreditsSnapshotKey, codexResetCreditSnapshotKey, codexCreditOwnerChangedKey}
	for _, key := range keys {
		delete(extra, key)
	}
	isOAuth := account.IsOpenAIOAuth()
	if isOAuth {
		// Keep the cooldown and its provenance in step with the scalar fields
		// while an ordinary account edit holds the row lock.
		for _, key := range []string{service.OpenAIQuotaCooldownExtraKey, service.OpenAIQuotaProvisionalExtraKey,
			service.OpenAIQuotaRecoveredAtExtraKey, openAINonQuotaResetAtKey, openAICreditsGuardResetAtKey, openAIQuotaLastRejectionAtKey} {
			delete(extra, key)
			if value, ok := current[key]; ok {
				extra[key] = value
			}
		}
	}
	wasOAuth := isOAuth
	if !identityUnchanged && (isOAuth || hasCodexWindowFields(current)) {
		var raw []byte
		err := scanSingleRow(ctx, client, `
			SELECT CASE WHEN platform = 'openai' AND type = 'oauth' THEN credentials END
			FROM accounts WHERE id = $1 AND deleted_at IS NULL`, []any{account.ID}, &raw)
		if err != nil {
			return err
		}
		wasOAuth = len(raw) > 0
		if wasOAuth && isOAuth {
			previous := &service.Account{ID: account.ID, Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth}
			if err := json.Unmarshal(raw, &previous.Credentials); err != nil {
				return err
			}
			identityUnchanged = service.SameOpenAIOAuthOwner(previous, account)
		}
	}
	if !isOAuth && !wasOAuth {
		if changedAt, ok := current[codexCreditOwnerChangedKey]; ok {
			extra[codexCreditOwnerChangedKey] = changedAt
		}
		return nil
	}
	for _, key := range codexWindowKeys {
		delete(extra, key)
		if value, ok := current[key]; identityUnchanged && ok {
			extra[key] = value
		}
	}
	if !identityUnchanged {
		extra[codexCreditOwnerChangedKey] = time.Now().UnixMicro()
		return nil
	}
	for _, key := range keys {
		if value, ok := current[key]; ok {
			extra[key] = value
		}
	}
	return nil
}
