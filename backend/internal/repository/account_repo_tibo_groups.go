package repository

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	dbent "github.com/Wei-Shaw/sub2api/ent"
	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/lib/pq"
)

const (
	tiboAutoGroupSampleKey          = "codex_tibo_verdict:auto_group"
	tiboDefaultDegradedWelfareGroup = "GPT-福利(默认降智)"
	tiboFastHealthyGroupName        = "GPT-高速不降智"
	tiboGPTGroupName                = "GPT"
)

var _ service.TiboAutoGroupRepository = (*accountRepository)(nil)

func (r *accountRepository) PersistTiboProbeResult(ctx context.Context, id int64, updates map[string]any, sample service.TiboAutoGroupSample) error {
	for attempt := 0; ; attempt++ {
		err := r.persistTiboProbeResult(ctx, id, updates, sample)
		var pgerr *pq.Error
		if err == nil || attempt >= 2 || !errors.As(err, &pgerr) ||
			(pgerr.Code != "23505" && pgerr.Code != "40P01" && pgerr.Code != "40001") {
			return err
		}
		// Retry the entire transaction with the same probe identity and fresh
		// membership checks after a concurrent insert, deadlock or serialization failure.
		if err := ctx.Err(); err != nil {
			return err
		}
	}
}

func (r *accountRepository) persistTiboProbeResult(ctx context.Context, id int64, updates map[string]any, sample service.TiboAutoGroupSample) error {
	if sample.Verdict != "healthy" && sample.Verdict != "degraded" || sample.StartedAt.IsZero() ||
		sample.CompletedAt.Before(sample.StartedAt) || sample.CompletedAt.After(time.Now()) {
		return fmt.Errorf("invalid fresh Tibo probe sample")
	}
	verdict, at := service.LatestOpenAIAstraSample(updates[service.OpenAIAstraPolicyExtraKey])
	if verdict != sample.Verdict || !at.Equal(sample.CompletedAt) {
		return fmt.Errorf("Tibo probe sample does not match its observation")
	}
	// This capability owns its transaction. It is never called by admin writes
	// or by historical sample recovery.
	tx, err := r.client.Tx(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	client := tx.Client()
	var platform, credentialType, status, planType string
	var raw []byte
	// Read only the subscription SKU, not the credentials document. The plan
	// can change while the upstream probe is in flight, so read it under lock.
	err = scanSingleRow(ctx, client, `SELECT platform, type, status, extra,
		CASE WHEN jsonb_typeof(credentials->'plan_type')='string' THEN credentials->>'plan_type' ELSE '' END
		FROM accounts WHERE id=$1 AND deleted_at IS NULL FOR NO KEY UPDATE`,
		[]any{id}, &platform, &credentialType, &status, &raw, &planType)
	if err != nil {
		return err
	}
	var extra map[string]any
	if err := json.Unmarshal(raw, &extra); err != nil {
		return err
	}
	var previous struct {
		StartedAt time.Time `json:"started_at"`
	}
	if marker, ok := extra[tiboAutoGroupSampleKey]; ok {
		encoded, err := json.Marshal(marker)
		if err != nil {
			return err
		}
		if err := json.Unmarshal(encoded, &previous); err != nil {
			return err
		}
	}
	if !previous.StartedAt.IsZero() && !sample.StartedAt.After(previous.StartedAt) {
		if err := tx.Rollback(); err != nil {
			return err
		}
		// A previous commit can have succeeded while its immediate cache
		// refresh failed. Retrying must refresh, without reapplying the move.
		return r.syncSchedulerAccountSnapshot(ctx, id)
	}
	var changes tiboGroupChanges
	if platform == service.PlatformOpenAI && credentialType == service.AccountTypeOAuth && status == service.StatusActive {
		changes, err = reconcileTiboAccountGroups(ctx, client, id, sample.Verdict == "healthy", eligibleForTiboPremiumGroups(planType))
		if err != nil {
			return err
		}
	}
	// Copy the caller's update; no shared probe state is mutated.
	write := make(map[string]any, len(updates)+1)
	for key, value := range updates {
		write[key] = value
	}
	// Business skips consume this probe too. Restoring a group or manually
	// enrolling an account must not make a historical retry move it later.
	write[tiboAutoGroupSampleKey] = map[string]any{
		"started_at":   sample.StartedAt.UTC().Format(time.RFC3339Nano),
		"completed_at": sample.CompletedAt.UTC().Format(time.RFC3339Nano), "verdict": sample.Verdict,
	}
	if err := r.UpdateExtra(dbent.NewTxContext(ctx, tx), id, write); err != nil {
		return err
	}
	if groupIDs := mergeGroupIDs(changes.added, changes.removed); len(groupIDs) > 0 {
		if err := enqueueSchedulerOutbox(ctx, client, service.SchedulerOutboxEventAccountGroupsChanged,
			&id, nil, buildSchedulerGroupPayload(groupIDs)); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if len(changes.added)+len(changes.removed) > 0 {
		logger.LegacyPrintf("repository.account", "[TiboAutoGroup] account=%d verdict=%s added=%v removed=%v", id, sample.Verdict, changes.added, changes.removed)
	}
	if changes.primaryUnavailable {
		logger.LegacyPrintf("repository.account", "[TiboAutoGroup] account=%d skipped=target_unavailable", id)
	} else if changes.premiumUnavailable {
		logger.LegacyPrintf("repository.account", "[TiboAutoGroup] account=%d skipped=premium_target_unavailable", id)
	}
	return r.syncSchedulerAccountSnapshot(ctx, id)
}

// Business Premium shares the two additional Tibo groups with Pro 500.
// This is a membership rule, independent of Pro 500 model and service tiers.
func eligibleForTiboPremiumGroups(planType string) bool {
	return service.IsOpenAIPro500PlanType(planType) ||
		service.NormalizeAccountPlanType(planType) == "selfservebusinessprolite"
}

type tiboGroupChanges struct {
	added, removed                         []int64
	primaryUnavailable, premiumUnavailable bool
}

type tiboGroupTargets struct {
	welfare, healthy int64
	premium, ids     []int64
}

func loadTiboGroupTargets(ctx context.Context, client *dbent.Client) (tiboGroupTargets, error) {
	rows, err := client.QueryContext(ctx, `SELECT id,name FROM groups WHERE name IN ($1,$2,$3,$4,$5)
		AND platform='openai' AND status='active' AND deleted_at IS NULL ORDER BY id FOR SHARE`,
		service.TiboWelfareGroupName, tiboDefaultDegradedWelfareGroup, service.TiboHealthyGroupName, tiboFastHealthyGroupName, tiboGPTGroupName)
	if err != nil {
		return tiboGroupTargets{}, err
	}
	defer func() { _ = rows.Close() }()
	var targets tiboGroupTargets
	welfareCount := 0
	for rows.Next() {
		var groupID int64
		var name string
		if err := rows.Scan(&groupID, &name); err != nil {
			return tiboGroupTargets{}, err
		}
		targets.ids = append(targets.ids, groupID)
		switch name {
		case service.TiboHealthyGroupName:
			targets.healthy = groupID
		case service.TiboWelfareGroupName, tiboDefaultDegradedWelfareGroup:
			targets.welfare = groupID
			welfareCount++
		case tiboFastHealthyGroupName, tiboGPTGroupName:
			targets.premium = append(targets.premium, groupID)
		}
	}
	if welfareCount != 1 {
		// Require exactly one active welfare alias to resolve the primary pair.
		targets.welfare = 0
	}
	return targets, rows.Err()
}

func lockTiboGroupMemberships(ctx context.Context, client *dbent.Client, accountID int64, groupIDs []int64) (map[int64]bool, error) {
	rows, err := client.QueryContext(ctx, `SELECT group_id FROM account_groups
		WHERE account_id=$1 AND group_id=ANY($2) ORDER BY group_id FOR UPDATE`, accountID, pq.Array(groupIDs))
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	memberships := make(map[int64]bool, len(groupIDs))
	for rows.Next() {
		var groupID int64
		if err := rows.Scan(&groupID); err != nil {
			return nil, err
		}
		memberships[groupID] = true
	}
	return memberships, rows.Err()
}

func reconcileTiboAccountGroups(ctx context.Context, client *dbent.Client, id int64, healthy, premiumEligible bool) (tiboGroupChanges, error) {
	var changes tiboGroupChanges
	targets, err := loadTiboGroupTargets(ctx, client)
	if err != nil {
		return changes, err
	}
	if len(targets.ids) == 0 {
		return changes, nil
	}
	memberships, err := lockTiboGroupMemberships(ctx, client, id, targets.ids)
	if err != nil || len(memberships) == 0 {
		// This also respects manual removal from every managed group while
		// the probe was in flight. Never re-enroll an opted-out account.
		return changes, err
	}
	changes.primaryUnavailable = targets.healthy == 0 || targets.welfare == 0
	var insertIDs, deleteIDs []int64
	if !changes.primaryUnavailable {
		from, to := targets.healthy, targets.welfare
		if healthy {
			from, to = to, from
		}
		switch {
		case memberships[from] && !memberships[to]:
			// Moving the locked link in place preserves its priority and timestamp.
			if _, err := client.ExecContext(ctx, `UPDATE account_groups SET group_id=$3 WHERE account_id=$1 AND group_id=$2`, id, from, to); err != nil {
				return tiboGroupChanges{}, err
			}
			changes.removed = append(changes.removed, from)
			changes.added = append(changes.added, to)
		case memberships[from]:
			// The correct link already exists; leave its metadata alone.
			deleteIDs = append(deleteIDs, from)
		case !memberships[to]:
			// Accounts currently only in a premium group still need a primary group.
			insertIDs = append(insertIDs, to)
		}
	}
	if !healthy || !premiumEligible {
		// An unavailable sibling must not leave an ineligible account in an
		// available premium group.
		for _, groupID := range targets.premium {
			if memberships[groupID] {
				deleteIDs = append(deleteIDs, groupID)
			}
		}
	} else if !changes.primaryUnavailable {
		changes.premiumUnavailable = len(targets.premium) != 2
		if !changes.premiumUnavailable {
			for _, groupID := range targets.premium {
				if !memberships[groupID] {
					insertIDs = append(insertIDs, groupID)
				}
			}
		}
	}
	if len(deleteIDs) > 0 {
		if _, err := client.ExecContext(ctx, `DELETE FROM account_groups WHERE account_id=$1 AND group_id=ANY($2)`, id, pq.Array(deleteIDs)); err != nil {
			return tiboGroupChanges{}, err
		}
		changes.removed = append(changes.removed, deleteIDs...)
	}
	if len(insertIDs) > 0 {
		if _, err := client.ExecContext(ctx, `INSERT INTO account_groups (account_id, group_id)
			SELECT $1::bigint, unnest($2::bigint[])`, id, pq.Array(insertIDs)); err != nil {
			return tiboGroupChanges{}, err
		}
		changes.added = append(changes.added, insertIDs...)
	}
	return changes, nil
}
