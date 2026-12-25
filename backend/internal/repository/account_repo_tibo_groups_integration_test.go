//go:build integration

package repository

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	dbent "github.com/Wei-Shaw/sub2api/ent"
	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

const (
	testTiboFastGroupName = "GPT-高速不降智"
	testTiboGPTGroupName  = "GPT"
)

type tiboGroupFixture struct {
	t                       *testing.T
	ctx                     context.Context
	client                  *dbent.Client
	repo                    *accountRepository
	cache                   *schedulerCacheRecorder
	welfare, healthy, other int64
}

func newTiboGroupFixture(t *testing.T) *tiboGroupFixture {
	t.Helper()
	f := &tiboGroupFixture{t: t, ctx: context.Background(), client: testEntClient(t), cache: &schedulerCacheRecorder{}}
	f.repo = newAccountRepositoryWithSQL(f.client, integrationDB, f.cache)
	f.welfare = f.group(service.TiboWelfareGroupName)
	f.healthy = f.group(service.TiboHealthyGroupName)
	f.other = f.group("tibo-unrelated-" + t.Name())
	return f
}

func (f *tiboGroupFixture) group(name string) int64 {
	f.t.Helper()
	group := mustCreateGroup(f.t, f.client, &service.Group{Name: name, Platform: service.PlatformOpenAI})
	f.t.Cleanup(func() {
		_, err := integrationDB.ExecContext(f.ctx, "DELETE FROM groups WHERE id=$1", group.ID)
		require.NoError(f.t, err)
	})
	return group.ID
}

func (f *tiboGroupFixture) premiumGroups() (fast, gpt int64) {
	f.t.Helper()
	return f.group(testTiboFastGroupName), f.group(testTiboGPTGroupName)
}

func (f *tiboGroupFixture) account(kind, platform string, groups ...int64) *service.Account {
	f.t.Helper()
	a := mustCreateAccount(f.t, f.client, &service.Account{Name: "tibo-test", Platform: platform, Type: kind,
		Extra: map[string]any{"unrelated": "keep"}, Credentials: map[string]any{"access_token": "fixture-only"}})
	f.t.Cleanup(func() {
		_, err := integrationDB.ExecContext(context.Background(), "DELETE FROM accounts WHERE id=$1", a.ID)
		require.NoError(f.t, err)
	})
	for i, g := range groups {
		_, err := f.client.AccountGroup.Create().SetAccountID(a.ID).SetGroupID(g).SetPriority(77 + i).SetCreatedAt(time.Now().Add(-time.Hour)).Save(f.ctx)
		require.NoError(f.t, err)
	}
	return a
}

func (f *tiboGroupFixture) setPlan(id int64, plan any) {
	f.t.Helper()
	require.NoError(f.t, f.client.Account.UpdateOneID(id).SetCredentials(map[string]any{
		"access_token": "fixture-only",
		"plan_type":    plan,
	}).Exec(f.ctx))
}

func tiboGroupObservation(verdict string, start, finish time.Time) (map[string]any, service.TiboAutoGroupSample) {
	return map[string]any{service.OpenAIAstraPolicyExtraKey: map[string]any{
		"model": "gpt-6-astra", "verdict": "healthy", "checked_at": finish.UTC().Format(time.RFC3339Nano),
		"recent_samples": []map[string]any{{"verdict": verdict, "at": finish.UTC().Format(time.RFC3339Nano)}},
	}}, service.TiboAutoGroupSample{Verdict: verdict, StartedAt: start, CompletedAt: finish}
}

func (f *tiboGroupFixture) sample(id int64, verdict string) {
	f.t.Helper()
	now := time.Now()
	updates, sample := tiboGroupObservation(verdict, now.Add(-time.Millisecond), now)
	require.NoError(f.t, f.repo.PersistTiboProbeResult(f.ctx, id, updates, sample))
}

func (f *tiboGroupFixture) memberships(id int64) map[int64]service.AccountGroup {
	f.t.Helper()
	a, err := f.repo.GetByID(f.ctx, id)
	require.NoError(f.t, err)
	out := map[int64]service.AccountGroup{}
	for _, g := range a.AccountGroups {
		g.Account = nil
		g.Group = nil
		out[g.GroupID] = g
	}
	return out
}

func (f *tiboGroupFixture) requireMemberships(id int64, want ...int64) map[int64]service.AccountGroup {
	f.t.Helper()
	actual := f.memberships(id)
	require.Len(f.t, actual, len(want))
	for _, groupID := range want {
		require.Contains(f.t, actual, groupID)
	}
	return actual
}

func TestTiboAutoGroupMappingAndMetadata(t *testing.T) {
	f := newTiboGroupFixture(t)
	a := f.account(service.AccountTypeOAuth, service.PlatformOpenAI, f.healthy, f.other)
	_, err := f.client.Account.UpdateOneID(a.ID).SetSchedulable(false).Save(f.ctx)
	require.NoError(t, err)
	before := f.memberships(a.ID)
	_, err = integrationDB.ExecContext(f.ctx, `DELETE FROM scheduler_dirty_membership_sources WHERE account_id=$1`, a.ID)
	require.NoError(t, err)
	f.sample(a.ID, "degraded")
	after := f.memberships(a.ID)
	require.Len(t, after, 2)
	require.NotContains(t, after, f.healthy)
	require.Equal(t, before[f.other], after[f.other])
	require.Equal(t, before[f.healthy].Priority, after[f.welfare].Priority)
	require.Equal(t, before[f.healthy].CreatedAt, after[f.welfare].CreatedAt)
	current, err := f.repo.GetByID(f.ctx, a.ID)
	require.NoError(t, err)
	require.False(t, current.Schedulable)
	require.Equal(t, a.Credentials, current.Credentials)
	require.Equal(t, "keep", current.Extra["unrelated"])
	require.ElementsMatch(t, []int64{f.welfare, f.other}, f.cache.accounts[a.ID].GroupIDs)
	var oldDirty, newDirty bool
	require.NoError(t, integrationDB.QueryRowContext(f.ctx, `SELECT EXISTS(SELECT 1 FROM scheduler_dirty_membership_sources WHERE account_id=$1 AND group_id=$2),EXISTS(SELECT 1 FROM scheduler_dirty_membership_sources WHERE account_id=$1 AND group_id=$3)`, a.ID, f.healthy, f.welfare).Scan(&oldDirty, &newDirty))
	require.True(t, oldDirty)
	require.True(t, newDirty)
	var payload string
	require.NoError(t, integrationDB.QueryRowContext(f.ctx, `SELECT payload::text FROM scheduler_outbox WHERE event_type=$1 AND account_id=$2 ORDER BY id DESC LIMIT 1`, service.SchedulerOutboxEventAccountGroupsChanged, a.ID).Scan(&payload))
	require.Contains(t, payload, fmt.Sprint(f.healthy))
	require.Contains(t, payload, fmt.Sprint(f.welfare))
	f.sample(a.ID, "degraded")
	require.Equal(t, after, f.memberships(a.ID), "same-color sample must not rebuild links")
	f.sample(a.ID, "healthy")
	require.Equal(t, before, f.memberships(a.ID), "round trip preserves priority and creation timestamp")
	both := f.account(service.AccountTypeOAuth, service.PlatformOpenAI, f.welfare, f.healthy, f.other)
	beforeBoth := f.memberships(both.ID)
	f.sample(both.ID, "healthy")
	afterBoth := f.memberships(both.ID)
	require.Len(t, afterBoth, 2)
	require.Equal(t, beforeBoth[f.healthy], afterBoth[f.healthy])
	require.Equal(t, beforeBoth[f.other], afterBoth[f.other])
}

func TestTiboAutoGroupPremiumEligibility(t *testing.T) {
	for _, tc := range []struct {
		name     string
		plan     any
		eligible bool
	}{
		{name: "promax", plan: "promax", eligible: true},
		{name: "normalized-promax", plan: " PrO-MaX\t", eligible: true},
		{name: "pro500", plan: "pro500", eligible: true},
		{name: "normalized-pro500", plan: " PRO_ 500\t", eligible: true},
		{name: "business-premium", plan: "self_serve_business_prolite", eligible: true},
		{name: "normalized-business-premium", plan: " Self-Serve_BUSINESS ProLite\t", eligible: true},
		{name: "business-usage-based", plan: "self_serve_business_usage_based"},
		{name: "business", plan: "business"},
		{name: "team", plan: "team"},
		{name: "display-label", plan: "Business Premium"},
		{name: "pro200", plan: "pro"},
		{name: "pro100", plan: "prolite"},
		{name: "plus", plan: "plus"},
		{name: "missing"},
		{name: "malformed", plan: map[string]string{"plan_type": "promax"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newTiboGroupFixture(t)
			fast, gpt := f.premiumGroups()
			a := f.account(service.AccountTypeOAuth, service.PlatformOpenAI, f.welfare, f.other)
			if tc.plan != nil {
				f.setPlan(a.ID, tc.plan)
			}
			before := f.memberships(a.ID)
			f.sample(a.ID, "healthy")
			want := []int64{f.healthy, f.other}
			if tc.eligible {
				want = append(want, fast, gpt)
			}
			after := f.requireMemberships(a.ID, want...)
			require.Equal(t, before[f.other], after[f.other])
			require.Equal(t, before[f.welfare].Priority, after[f.healthy].Priority)
			require.Equal(t, before[f.welfare].CreatedAt, after[f.healthy].CreatedAt)
			require.ElementsMatch(t, want, f.cache.accounts[a.ID].GroupIDs)
		})
	}
}

func TestTiboAutoGroupPro500ReconcilesFreshSamples(t *testing.T) {
	f := newTiboGroupFixture(t)
	fast, gpt := f.premiumGroups()
	a := f.account(service.AccountTypeOAuth, service.PlatformOpenAI, fast, f.other)
	f.setPlan(a.ID, "promax")
	before := f.memberships(a.ID)

	f.sample(a.ID, "healthy")
	healthy := f.requireMemberships(a.ID, f.healthy, fast, gpt, f.other)
	require.Equal(t, before[fast], healthy[fast], "an existing eligible premium membership keeps its metadata")
	require.Equal(t, before[f.other], healthy[f.other])
	f.sample(a.ID, "healthy")
	require.Equal(t, healthy, f.memberships(a.ID), "a repeated healthy verdict keeps existing memberships")

	f.setPlan(a.ID, "pro")
	f.sample(a.ID, "healthy")
	downgraded := f.requireMemberships(a.ID, f.healthy, f.other)
	require.Equal(t, healthy[f.healthy], downgraded[f.healthy], "the same health verdict must honor the current saved plan")
	require.Equal(t, before[f.other], downgraded[f.other])

	f.setPlan(a.ID, "pro500")
	f.sample(a.ID, "healthy")
	f.requireMemberships(a.ID, f.healthy, fast, gpt, f.other)
	f.sample(a.ID, "degraded")
	degraded := f.requireMemberships(a.ID, f.welfare, f.other)
	require.Equal(t, before[f.other], degraded[f.other])
	require.Equal(t, healthy[f.healthy].Priority, degraded[f.welfare].Priority)
	require.Equal(t, healthy[f.healthy].CreatedAt, degraded[f.welfare].CreatedAt)
}

func TestTiboAutoGroupBusinessPremiumReconcilesFreshSamples(t *testing.T) {
	f := newTiboGroupFixture(t)
	fast, gpt := f.premiumGroups()
	a := f.account(service.AccountTypeOAuth, service.PlatformOpenAI, f.healthy, f.other)
	f.setPlan(a.ID, "self_serve_business_prolite")
	before := f.memberships(a.ID)

	// A fresh green result must fill both links even when the primary group is unchanged.
	f.sample(a.ID, "healthy")
	healthy := f.requireMemberships(a.ID, f.healthy, fast, gpt, f.other)
	require.Equal(t, before[f.healthy], healthy[f.healthy])
	require.Equal(t, before[f.other], healthy[f.other])
	require.ElementsMatch(t, []int64{f.healthy, fast, gpt, f.other}, f.cache.accounts[a.ID].GroupIDs)
	f.sample(a.ID, "healthy")
	require.Equal(t, healthy, f.memberships(a.ID))

	f.setPlan(a.ID, "self_serve_business_usage_based")
	f.sample(a.ID, "healthy")
	require.Equal(t, before, f.memberships(a.ID))
	f.setPlan(a.ID, "self_serve_business_prolite")
	f.sample(a.ID, "healthy")
	f.requireMemberships(a.ID, f.healthy, fast, gpt, f.other)
	f.sample(a.ID, "degraded")
	f.requireMemberships(a.ID, f.welfare, f.other)
	require.ElementsMatch(t, []int64{f.welfare, f.other}, f.cache.accounts[a.ID].GroupIDs)
}

func TestTiboAutoGroupUnavailablePremiumPool(t *testing.T) {
	for _, tc := range []struct {
		name, available, unavailable string
	}{
		{"missing", testTiboFastGroupName, testTiboGPTGroupName},
		{"disabled", testTiboGPTGroupName, testTiboFastGroupName},
		{"wrong-platform", testTiboFastGroupName, testTiboGPTGroupName},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newTiboGroupFixture(t)
			available := f.group(tc.available)
			switch tc.name {
			case "disabled":
				id := f.group(tc.unavailable)
				require.NoError(t, f.client.Group.UpdateOneID(id).SetStatus(service.StatusDisabled).Exec(f.ctx))
			case "wrong-platform":
				id := f.group(tc.unavailable)
				require.NoError(t, f.client.Group.UpdateOneID(id).SetPlatform(service.PlatformAnthropic).Exec(f.ctx))
			}

			healthy := f.account(service.AccountTypeOAuth, service.PlatformOpenAI, f.welfare, f.other)
			f.setPlan(healthy.ID, "promax")
			f.sample(healthy.ID, "healthy")
			f.requireMemberships(healthy.ID, f.healthy, f.other)

			premium := f.account(service.AccountTypeOAuth, service.PlatformOpenAI, f.healthy, f.other)
			f.setPlan(premium.ID, "self_serve_business_prolite")
			f.sample(premium.ID, "healthy")
			f.requireMemberships(premium.ID, f.healthy, f.other)

			enrolled := f.account(service.AccountTypeOAuth, service.PlatformOpenAI, available, f.other)
			f.setPlan(enrolled.ID, "promax")
			before := f.memberships(enrolled.ID)
			f.sample(enrolled.ID, "healthy")
			after := f.requireMemberships(enrolled.ID, f.healthy, available, f.other)
			require.Equal(t, before[available], after[available])
			f.setPlan(enrolled.ID, "pro")
			f.sample(enrolled.ID, "healthy")
			f.requireMemberships(enrolled.ID, f.healthy, f.other)

			degraded := f.account(service.AccountTypeOAuth, service.PlatformOpenAI, available, f.other)
			f.setPlan(degraded.ID, "promax")
			f.sample(degraded.ID, "degraded")
			f.requireMemberships(degraded.ID, f.welfare, f.other)
		})
	}
}

func TestTiboAutoGroupScopeAndUnavailableTargets(t *testing.T) {
	f := newTiboGroupFixture(t)
	fast, gpt := f.premiumGroups()
	for _, tc := range []struct {
		name, kind, platform string
		groups               []int64
	}{
		{"other-only", service.AccountTypeOAuth, service.PlatformOpenAI, []int64{f.other}},
		{"ungrouped", service.AccountTypeOAuth, service.PlatformOpenAI, nil},
		{"api-key", service.AccountTypeAPIKey, service.PlatformOpenAI, []int64{f.healthy, fast, f.other}},
		{"setup", service.AccountTypeSetupToken, service.PlatformOpenAI, []int64{fast}},
		{"claude", service.AccountTypeOAuth, service.PlatformAnthropic, []int64{gpt}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := f.account(tc.kind, tc.platform, tc.groups...)
			f.setPlan(a.ID, "promax")
			before := f.memberships(a.ID)
			f.sample(a.ID, "degraded")
			require.Equal(t, before, f.memberships(a.ID))
		})
	}
	a := f.account(service.AccountTypeOAuth, service.PlatformOpenAI, f.healthy)
	before := f.memberships(a.ID)
	_, err := f.client.Group.UpdateOneID(f.welfare).SetStatus(service.StatusDisabled).Save(f.ctx)
	require.NoError(t, err)
	f.sample(a.ID, "degraded")
	require.Equal(t, before, f.memberships(a.ID))
	_, err = f.client.Group.UpdateOneID(f.welfare).SetStatus(service.StatusActive).SetName("renamed-welfare").Save(f.ctx)
	require.NoError(t, err)
	f.sample(a.ID, "degraded")
	require.Equal(t, before, f.memberships(a.ID))
}

func TestTiboAutoGroupWelfareNames(t *testing.T) {
	t.Run("current name with deleted legacy group", func(t *testing.T) {
		f := newTiboGroupFixture(t)
		_, err := f.client.Group.UpdateOneID(f.welfare).SetDeletedAt(time.Now()).Save(f.ctx)
		require.NoError(t, err)
		welfareID := f.group("GPT-福利(默认降智)")
		a := f.account(service.AccountTypeOAuth, service.PlatformOpenAI, f.healthy, f.other)
		before := f.memberships(a.ID)

		f.sample(a.ID, "degraded")
		after := f.memberships(a.ID)
		require.Len(t, after, 2)
		require.NotContains(t, after, f.healthy)
		require.Contains(t, after, welfareID)
		require.Equal(t, before[f.healthy].Priority, after[welfareID].Priority)
		require.Equal(t, before[f.healthy].CreatedAt, after[welfareID].CreatedAt)
		require.Equal(t, before[f.other], after[f.other])
		require.ElementsMatch(t, []int64{welfareID, f.other}, f.cache.accounts[a.ID].GroupIDs)

		f.sample(a.ID, "healthy")
		require.Equal(t, before, f.memberships(a.ID))
	})

	t.Run("both welfare names active", func(t *testing.T) {
		f := newTiboGroupFixture(t)
		f.group("GPT-福利(默认降智)")
		a := f.account(service.AccountTypeOAuth, service.PlatformOpenAI, f.healthy)
		before := f.memberships(a.ID)

		f.sample(a.ID, "degraded")
		require.Equal(t, before, f.memberships(a.ID))
	})
}

func TestTiboAutoGroupOldAndDuplicateSamples(t *testing.T) {
	f := newTiboGroupFixture(t)
	a := f.account(service.AccountTypeOAuth, service.PlatformOpenAI, f.welfare, f.other)
	now := time.Now()
	newUpdate, newSample := tiboGroupObservation("healthy", now.Add(-time.Second), now.Add(-time.Millisecond))
	require.NoError(t, f.repo.PersistTiboProbeResult(f.ctx, a.ID, newUpdate, newSample))
	oldUpdate, oldSample := tiboGroupObservation("degraded", now.Add(-2*time.Second), now)
	require.NoError(t, f.repo.PersistTiboProbeResult(f.ctx, a.ID, oldUpdate, oldSample))
	require.Contains(t, f.memberships(a.ID), f.healthy)
	current, err := f.repo.GetByID(f.ctx, a.ID)
	require.NoError(t, err)
	verdict, _ := service.LatestOpenAIAstraSample(current.Extra[service.OpenAIAstraPolicyExtraKey])
	require.Equal(t, "healthy", verdict, "late old probe must not overwrite newer history")
	require.NoError(t, f.repo.BindGroups(f.ctx, a.ID, []int64{f.welfare, f.other}))
	before := f.memberships(a.ID)
	require.NoError(t, f.repo.PersistTiboProbeResult(f.ctx, a.ID, newUpdate, newSample))
	require.Equal(t, before, f.memberships(a.ID), "duplicate must not override later manual move")
	// Generic historical persistence has no automatic movement authority.
	require.NoError(t, f.repo.UpdateExtra(f.ctx, a.ID, newUpdate))
	require.Equal(t, before, f.memberships(a.ID))
}

func TestTiboAutoGroupManualRemovalWhileProbeWaits(t *testing.T) {
	f := newTiboGroupFixture(t)
	a := f.account(service.AccountTypeOAuth, service.PlatformOpenAI, f.healthy, f.other)
	manual, err := integrationDB.BeginTx(f.ctx, nil)
	require.NoError(t, err)
	defer manual.Rollback()
	var id int64
	require.NoError(t, manual.QueryRowContext(f.ctx, `SELECT group_id FROM account_groups WHERE account_id=$1 AND group_id=$2 FOR UPDATE`, a.ID, f.healthy).Scan(&id))
	now := time.Now()
	updates, sample := tiboGroupObservation("degraded", now.Add(-time.Second), now)
	ctx, cancel := context.WithTimeout(f.ctx, 10*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- f.repo.PersistTiboProbeResult(ctx, a.ID, updates, sample) }()
	require.Eventually(t, func() bool {
		var waiting bool
		err := integrationDB.QueryRowContext(f.ctx, `SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE datname=current_database() AND wait_event_type='Lock' AND query LIKE 'SELECT group_id FROM account_groups%')`).Scan(&waiting)
		return err == nil && waiting
	}, 5*time.Second, 10*time.Millisecond, "probe actually blocked on the source membership")
	_, err = manual.ExecContext(f.ctx, `DELETE FROM account_groups WHERE account_id=$1 AND group_id=$2`, a.ID, f.healthy)
	require.NoError(t, err)
	require.NoError(t, manual.Commit())
	require.NoError(t, <-done)
	remaining := f.memberships(a.ID)
	require.Len(t, remaining, 1)
	require.Contains(t, remaining, f.other)
}

func TestTiboAutoGroupOutboxFailureRollsBackAndRetries(t *testing.T) {
	f := newTiboGroupFixture(t)
	fast, gpt := f.premiumGroups()
	a := f.account(service.AccountTypeOAuth, service.PlatformOpenAI, f.healthy, fast, gpt, f.other)
	f.setPlan(a.ID, "promax")
	before := f.memberships(a.ID)
	_, err := integrationDB.ExecContext(f.ctx, `CREATE FUNCTION test_tibo_outbox_failure() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN
		IF NEW.event_type='account_groups_changed' THEN RAISE EXCEPTION 'test injected Tibo notification failure'; END IF;
		RETURN NEW; END $$;
		CREATE TRIGGER test_tibo_outbox_failure BEFORE INSERT ON scheduler_outbox FOR EACH ROW EXECUTE FUNCTION test_tibo_outbox_failure()`)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := integrationDB.ExecContext(f.ctx, `DROP TRIGGER IF EXISTS test_tibo_outbox_failure ON scheduler_outbox; DROP FUNCTION IF EXISTS test_tibo_outbox_failure()`)
		require.NoError(t, err)
	})
	now := time.Now()
	updates, sample := tiboGroupObservation("degraded", now.Add(-time.Second), now)
	require.ErrorContains(t, f.repo.PersistTiboProbeResult(f.ctx, a.ID, updates, sample), "test injected")
	require.Equal(t, before, f.memberships(a.ID))
	current, err := f.repo.GetByID(f.ctx, a.ID)
	require.NoError(t, err)
	require.NotContains(t, current.Extra, service.OpenAIAstraPolicyExtraKey)
	require.NotContains(t, current.Extra, tiboAutoGroupSampleKey)
	_, err = integrationDB.ExecContext(f.ctx, `DROP TRIGGER test_tibo_outbox_failure ON scheduler_outbox`)
	require.NoError(t, err)
	require.NoError(t, f.repo.PersistTiboProbeResult(f.ctx, a.ID, updates, sample))
	f.requireMemberships(a.ID, f.welfare, f.other)
}

func TestTiboAutoGroupSkippedSampleIsConsumed(t *testing.T) {
	f := newTiboGroupFixture(t)
	for _, outside := range []bool{false, true} {
		groups := []int64{f.healthy}
		if outside {
			groups = []int64{f.other}
		}
		a := f.account(service.AccountTypeOAuth, service.PlatformOpenAI, groups...)
		if !outside {
			_, err := f.client.Group.UpdateOneID(f.welfare).SetStatus(service.StatusDisabled).Save(f.ctx)
			require.NoError(t, err)
		}
		now := time.Now()
		updates, sample := tiboGroupObservation("degraded", now.Add(-time.Second), now)
		require.NoError(t, f.repo.PersistTiboProbeResult(f.ctx, a.ID, updates, sample))
		_, err := f.client.Group.UpdateOneID(f.welfare).SetStatus(service.StatusActive).Save(f.ctx)
		require.NoError(t, err)
		require.NoError(t, f.repo.BindGroups(f.ctx, a.ID, []int64{f.healthy, f.other}))
		require.NoError(t, f.repo.PersistTiboProbeResult(f.ctx, a.ID, updates, sample))
		require.Contains(t, f.memberships(a.ID), f.healthy, "restoration must wait for a new probe")
		finish := time.Now()
		fresh, freshSample := tiboGroupObservation("degraded", sample.StartedAt.Add(time.Millisecond), finish)
		require.NoError(t, f.repo.PersistTiboProbeResult(f.ctx, a.ID, fresh, freshSample))
		require.Contains(t, f.memberships(a.ID), f.welfare)
	}
}

type tiboFailingSnapshotCache struct {
	*schedulerCacheRecorder
	fail bool
}

func (c *tiboFailingSnapshotCache) SetAccount(ctx context.Context, a *service.Account) error {
	if c.fail {
		return errors.New("test Tibo cache unavailable")
	}
	return c.schedulerCacheRecorder.SetAccount(ctx, a)
}

func TestTiboAutoGroupCommittedCacheFailureRetry(t *testing.T) {
	f := newTiboGroupFixture(t)
	a := f.account(service.AccountTypeOAuth, service.PlatformOpenAI, f.healthy, f.other)
	cache := &tiboFailingSnapshotCache{schedulerCacheRecorder: f.cache, fail: true}
	f.repo.schedulerCache = cache
	now := time.Now()
	updates, sample := tiboGroupObservation("degraded", now.Add(-time.Second), now)
	require.ErrorContains(t, f.repo.PersistTiboProbeResult(f.ctx, a.ID, updates, sample), "cache unavailable")
	after := f.memberships(a.ID)
	require.Contains(t, after, f.welfare, "DB commit survives immediate cache failure")
	cache.fail = false
	require.NoError(t, f.repo.PersistTiboProbeResult(f.ctx, a.ID, updates, sample))
	require.Equal(t, after, f.memberships(a.ID))
	require.ElementsMatch(t, []int64{f.welfare, f.other}, cache.accounts[a.ID].GroupIDs)
}

type tiboGatedOutbox struct {
	service.SchedulerOutboxRepository
	enabled     atomic.Bool
	groupEvents atomic.Int64
}

func (r *tiboGatedOutbox) ListAfterAndReleaseDedup(ctx context.Context, after int64, limit int) ([]service.SchedulerOutboxEvent, error) {
	if !r.enabled.Load() {
		return nil, nil
	}
	events, err := r.SchedulerOutboxRepository.ListAfterAndReleaseDedup(ctx, after, limit)
	for _, event := range events {
		if event.EventType == service.SchedulerOutboxEventAccountGroupsChanged {
			r.groupEvents.Add(1)
		}
	}
	return events, err
}

func TestTiboAutoGroupOutboxPublishesAllGroups(t *testing.T) {
	f := newTiboGroupFixture(t)
	fast, gpt := f.premiumGroups()
	a := f.account(service.AccountTypeOAuth, service.PlatformOpenAI, f.healthy, fast, gpt, f.other)
	f.setPlan(a.ID, "promax")
	// Empty snapshots intentionally count as cache misses. Keep independent
	// control accounts in the changed buckets so hit=true proves publication.
	for _, groupID := range []int64{f.healthy, f.welfare, fast, gpt} {
		f.account(service.AccountTypeAPIKey, service.PlatformOpenAI, groupID)
	}
	_, err := integrationDB.ExecContext(f.ctx, "TRUNCATE scheduler_outbox")
	require.NoError(t, err)
	cache := NewSchedulerCache(testRedis(t))
	outbox := &tiboGatedOutbox{SchedulerOutboxRepository: NewSchedulerOutboxRepository(integrationDB)}
	cfg := &config.Config{RunMode: config.RunModeStandard, Gateway: config.GatewayConfig{Scheduling: config.GatewaySchedulingConfig{
		OutboxPollIntervalSeconds: 1, FullRebuildIntervalSeconds: 0, DbFallbackEnabled: true,
	}}}
	groups := newGroupRepositoryWithSQL(f.client, integrationDB)
	worker := service.NewSchedulerSnapshotService(cache, outbox, f.repo, groups, cfg)
	worker.Start()
	t.Cleanup(worker.Stop)
	contains := func(group int64, mode string, want bool) bool {
		accounts, hit, err := cache.GetSnapshot(f.ctx, service.SchedulerBucket{GroupID: group, Platform: service.PlatformOpenAI, Mode: mode})
		if err != nil || !hit {
			return false
		}
		found := false
		for _, account := range accounts {
			found = found || account.ID == a.ID
		}
		return found == want
	}
	// Wait for every target/external bucket produced by the startup rebuild
	// before changing membership; startup cannot mask a missing old-group event.
	require.Eventually(t, func() bool {
		for _, mode := range []string{service.SchedulerModeSingle, service.SchedulerModeForced} {
			if !contains(f.healthy, mode, true) || !contains(f.welfare, mode, false) || !contains(f.other, mode, true) ||
				!contains(fast, mode, true) || !contains(gpt, mode, true) {
				return false
			}
		}
		return true
	}, 8*time.Second, 20*time.Millisecond)
	f.repo.schedulerCache = nil // prove durable events alone publish the change
	f.sample(a.ID, "degraded")
	require.True(t, contains(f.healthy, service.SchedulerModeSingle, true), "consumer is paused and old cache really exists")
	require.True(t, contains(f.welfare, service.SchedulerModeSingle, false))
	require.True(t, contains(fast, service.SchedulerModeSingle, true))
	require.True(t, contains(gpt, service.SchedulerModeSingle, true))
	require.Zero(t, outbox.groupEvents.Load())
	outbox.enabled.Store(true)
	require.Eventually(t, func() bool {
		return outbox.groupEvents.Load() > 0 && contains(f.healthy, service.SchedulerModeSingle, false) &&
			contains(f.welfare, service.SchedulerModeSingle, true) && contains(f.other, service.SchedulerModeSingle, true) &&
			contains(fast, service.SchedulerModeSingle, false) && contains(gpt, service.SchedulerModeSingle, false)
	}, 8*time.Second, 20*time.Millisecond, "actual PostgreSQL outbox worker must rebuild old, new and preserved groups in Redis")
}
