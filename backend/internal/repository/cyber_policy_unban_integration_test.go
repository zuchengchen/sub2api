//go:build integration

package repository

import (
	"database/sql"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/Wei-Shaw/sub2api/internal/service"
)

func (s *UserRepoSuite) TestCyberPolicyCooldownRestoresUserAndAPIKeys() {
	keyRepo := NewAPIKeyRepository(s.client, integrationDB)
	auth := service.NewAPIKeyService(keyRepo, s.repo, nil, nil, nil, NewAPIKeyCache(testRedis(s.T())), &config.Config{
		APIKeyAuth: config.APIKeyAuthCacheConfig{L2TTLSeconds: 300},
	})
	moderation := service.NewContentModerationService(nil, NewContentModerationRepository(integrationDB), nil, nil, s.repo, nil, auth, nil)
	s.T().Cleanup(moderation.Stop)
	usageRepo := NewUsagePolicyRepository(integrationDB)

	user := s.mustCreateUser(&service.User{})
	active := mustCreateApiKey(s.T(), s.client, &service.APIKey{UserID: user.ID, Name: "active"})
	inactive := mustCreateApiKey(s.T(), s.client, &service.APIKey{UserID: user.ID, Name: "manually inactive", Status: "inactive"})
	soonExpired := mustCreateApiKey(s.T(), s.client, &service.APIKey{UserID: user.ID, Name: "expiring"})
	soonExhausted := mustCreateApiKey(s.T(), s.client, &service.APIKey{UserID: user.ID, Name: "quota limited", Quota: 1})
	admin := s.mustCreateUser(&service.User{Role: service.RoleAdmin})
	adminTriggered := mustCreateApiKey(s.T(), s.client, &service.APIKey{UserID: admin.ID, Name: "triggering administrator key"})
	adminOther := mustCreateApiKey(s.T(), s.client, &service.APIKey{UserID: admin.ID, Name: "other administrator key"})
	adminManuallyStopped := mustCreateApiKey(s.T(), s.client, &service.APIKey{UserID: admin.ID, Name: "administrator key manually stopped during cooldown"})

	for _, key := range []*service.APIKey{active, adminTriggered, adminOther} {
		_, _, err := auth.ValidateKey(s.ctx, key.Key)
		s.Require().NoError(err, key.Name)
	}
	before := time.Now().Truncate(time.Millisecond)
	moderation.RecordCyberPolicyEvent(s.ctx, service.CyberPolicyRecordInput{UserID: user.ID, APIKeyID: active.ID})
	moderation.RecordCyberPolicyEvent(s.ctx, service.CyberPolicyRecordInput{UserID: admin.ID, APIKeyID: adminTriggered.ID})
	after := time.Now().Add(time.Millisecond)

	owner, err := s.repo.GetByID(s.ctx, user.ID)
	s.Require().NoError(err)
	s.Equal(service.StatusDisabled, owner.Status)
	owner, err = s.repo.GetByID(s.ctx, admin.ID)
	s.Require().NoError(err)
	s.Equal(service.StatusActive, owner.Status)
	var userDeadline, adminKeyDeadline time.Time
	s.Require().NoError(integrationDB.QueryRowContext(s.ctx, `SELECT usage_policy_unban_at FROM users WHERE id = $1`, user.ID).Scan(&userDeadline))
	s.Require().NoError(integrationDB.QueryRowContext(s.ctx, `SELECT cyber_policy_unban_at FROM api_keys WHERE id = $1`, adminTriggered.ID).Scan(&adminKeyDeadline))
	for _, deadline := range []time.Time{userDeadline, adminKeyDeadline} {
		s.True(!deadline.Before(before.Add(time.Hour)) && !deadline.After(after.Add(time.Hour)), "unexpected cooldown deadline %v", deadline)
	}
	ids, err := usageRepo.UnbanDueUsers(s.ctx, 100)
	s.Require().NoError(err)
	s.NotContains(ids, user.ID, "the user must remain disabled until the deadline")
	for _, key := range []*service.APIKey{active, soonExpired, soonExhausted, adminTriggered} {
		cached, err := auth.GetByKey(s.ctx, key.Key)
		s.Require().NoError(err, key.Name)
		s.Equal(service.StatusAPIKeyDisabled, cached.Status, key.Name)
		_, _, err = auth.ValidateKey(s.ctx, key.Key)
		s.Require().Error(err, key.Name)
	}
	_, _, err = auth.ValidateKey(s.ctx, adminOther.Key)
	s.Require().NoError(err)
	activeStatus := service.StatusAPIKeyActive
	_, err = auth.Update(s.ctx, adminTriggered.ID, admin.ID, service.UpdateAPIKeyRequest{Status: &activeStatus})
	s.Equal("API_KEY_CYBER_POLICY_COOLDOWN", infraerrors.Reason(err))
	moderation.RecordCyberPolicyEvent(s.ctx, service.CyberPolicyRecordInput{UserID: admin.ID, APIKeyID: adminManuallyStopped.ID})
	inactiveStatus := "inactive"
	_, err = auth.Update(s.ctx, adminManuallyStopped.ID, admin.ID, service.UpdateAPIKeyRequest{Status: &inactiveStatus})
	s.Require().NoError(err)

	changed, err := usageRepo.DisableUserForUsagePolicy(s.ctx, admin.ID, time.Now().Add(-time.Second))
	s.Require().NoError(err)
	s.Require().True(changed)
	ids, err = usageRepo.UnbanDueUsers(s.ctx, 100)
	s.Require().NoError(err)
	s.Contains(ids, admin.ID)
	adminKeyState, err := s.client.APIKey.Get(s.ctx, adminTriggered.ID)
	s.Require().NoError(err)
	s.Equal(service.StatusAPIKeyDisabled, adminKeyState.Status)

	_, err = integrationDB.ExecContext(s.ctx, `UPDATE api_keys SET expires_at = NOW() - INTERVAL '1 second' WHERE id = $1`, soonExpired.ID)
	s.Require().NoError(err)
	_, err = integrationDB.ExecContext(s.ctx, `UPDATE api_keys SET quota_used = quota WHERE id = $1`, soonExhausted.ID)
	s.Require().NoError(err)
	_, err = integrationDB.ExecContext(s.ctx, `UPDATE users SET usage_policy_unban_at = NOW() - INTERVAL '1 second' WHERE id = $1`, user.ID)
	s.Require().NoError(err)
	_, err = integrationDB.ExecContext(s.ctx, `UPDATE api_keys SET cyber_policy_unban_at = NOW() - INTERVAL '1 second' WHERE id IN ($1, $2) AND cyber_policy_unban_at IS NOT NULL`, adminTriggered.ID, adminManuallyStopped.ID)
	s.Require().NoError(err)

	// The startup sweep restores persisted bans and clears preexisting Redis auth snapshots.
	worker := service.NewUsagePolicyService(usageRepo, nil, auth)
	worker.Start()
	s.T().Cleanup(worker.Stop)
	s.Require().Eventually(func() bool {
		_, regularOwner, regularErr := auth.ValidateKey(s.ctx, active.Key)
		_, adminOwner, adminErr := auth.ValidateKey(s.ctx, adminTriggered.Key)
		return regularErr == nil && regularOwner.ID == user.ID && adminErr == nil && adminOwner.ID == admin.ID
	}, 10*time.Second, 25*time.Millisecond)

	owner, err = s.repo.GetByID(s.ctx, user.ID)
	s.Require().NoError(err)
	s.Equal(service.StatusActive, owner.Status)
	for _, tc := range []struct {
		key  *service.APIKey
		want string
	}{
		{inactive, "inactive"},
		{adminManuallyStopped, "inactive"},
		{soonExpired, service.StatusAPIKeyExpired},
		{soonExhausted, service.StatusAPIKeyQuotaExhausted},
	} {
		cached, err := auth.GetByKey(s.ctx, tc.key.Key)
		s.Require().NoError(err, tc.key.Name)
		s.Equal(tc.want, cached.Status, tc.key.Name)
		_, _, err = auth.ValidateKey(s.ctx, tc.key.Key)
		s.Require().Error(err, tc.key.Name)
	}
}

func (s *UserRepoSuite) TestCyberPolicyCooldownPreservesPermanentUserDisables() {
	moderation := service.NewContentModerationService(nil, NewContentModerationRepository(integrationDB), nil, nil, s.repo, nil, nil, nil)
	s.T().Cleanup(moderation.Stop)
	previouslyDisabled := s.mustCreateUser(&service.User{Status: service.StatusDisabled})
	manuallyDisabled := s.mustCreateUser(&service.User{})
	for _, user := range []*service.User{previouslyDisabled, manuallyDisabled} {
		moderation.RecordCyberPolicyEvent(s.ctx, service.CyberPolicyRecordInput{UserID: user.ID})
	}
	var deadline sql.NullTime
	s.Require().NoError(integrationDB.QueryRowContext(s.ctx, `SELECT usage_policy_unban_at FROM users WHERE id = $1`, manuallyDisabled.ID).Scan(&deadline))
	s.Require().True(deadline.Valid)
	_, err := integrationDB.ExecContext(s.ctx, `UPDATE users SET usage_policy_unban_at = NOW() - INTERVAL '1 second' WHERE id = $1`, manuallyDisabled.ID)
	s.Require().NoError(err)
	manuallyDisabled.Status = service.StatusDisabled
	s.Require().NoError(s.repo.Update(s.ctx, manuallyDisabled, service.UserUpdateFields{Status: true}))
	ids, err := NewUsagePolicyRepository(integrationDB).UnbanDueUsers(s.ctx, 100)
	s.Require().NoError(err)
	for _, user := range []*service.User{previouslyDisabled, manuallyDisabled} {
		s.NotContains(ids, user.ID)
		var status string
		s.Require().NoError(integrationDB.QueryRowContext(s.ctx, `SELECT status, usage_policy_unban_at FROM users WHERE id = $1`, user.ID).Scan(&status, &deadline))
		s.Equal(service.StatusDisabled, status)
		s.False(deadline.Valid, "permanent disables must have no scheduled release")
	}
}

func (s *UserRepoSuite) TestCyberPolicyCooldownRollsBackWhenKeyCannotBeDisabled() {
	user := s.mustCreateUser(&service.User{})
	key := mustCreateApiKey(s.T(), s.client, &service.APIKey{UserID: user.ID, Name: "cyber ban rollback"})
	_, err := integrationDB.ExecContext(s.ctx, `ALTER TABLE api_keys ADD CONSTRAINT test_cyber_ban_transition
		CHECK (name <> 'cyber ban rollback' OR status = 'active') NOT VALID`)
	s.Require().NoError(err)
	t := s.T()
	t.Cleanup(func() {
		if _, err := integrationDB.Exec(`ALTER TABLE api_keys DROP CONSTRAINT test_cyber_ban_transition`); err != nil {
			t.Errorf("remove test constraint: %v", err)
		}
	})

	repo := NewContentModerationRepository(integrationDB).(service.ContentModerationCyberDispositionRepository)
	changed, credentials, err := repo.DisableUserAndActiveAPIKeysForCyberPolicy(s.ctx, user.ID, time.Now().Add(time.Hour))
	s.Require().ErrorContains(err, "test_cyber_ban_transition")
	s.False(changed)
	s.Empty(credentials)
	var status string
	var deadline sql.NullTime
	s.Require().NoError(integrationDB.QueryRowContext(s.ctx, `SELECT status, usage_policy_unban_at FROM users WHERE id = $1`, user.ID).Scan(&status, &deadline))
	s.Equal(service.StatusActive, status)
	s.False(deadline.Valid)
	stored, err := s.client.APIKey.Get(s.ctx, key.ID)
	s.Require().NoError(err)
	s.Equal(service.StatusAPIKeyActive, stored.Status)
}
