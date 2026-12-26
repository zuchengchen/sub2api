//go:build unit

package service

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestCyberPolicyRequiresATimedDispositionRepository(t *testing.T) {
	users := &contentModerationTestUserRepo{user: &User{ID: 7, Role: RoleUser, Status: StatusActive}}
	svc := NewContentModerationService(nil, &contentModerationTestRepo{}, nil, nil, users, nil, nil, nil)

	changed, err := svc.applyCyberPolicyDisposition(context.Background(), CyberPolicyRecordInput{UserID: 7}, &ContentModerationLog{})
	require.ErrorContains(t, err, "timed cyber policy disposition repository unavailable")
	require.False(t, changed)
	require.Empty(t, users.updated)
}

func TestCyberPolicyDispositionRetryUsesOriginalDeadline(t *testing.T) {
	repo := &cyberDispositionTestRepo{userActive: true}
	svc := NewContentModerationService(nil, repo, nil, nil, nil, nil, nil, nil)
	now := time.Now()
	entry := contentModerationDispositionRetryFile{UserID: 7, CreatedAt: now.Add(-2 * time.Hour)}

	require.NoError(t, svc.retryCyberPolicyDisposition(context.Background(), &entry))
	require.Zero(t, repo.disableUserCalls)
	require.Equal(t, "not_required", entry.DispositionStatus)

	entry = contentModerationDispositionRetryFile{UserID: 7, CreatedAt: now.Add(-45 * time.Minute)}
	require.NoError(t, svc.retryCyberPolicyDisposition(context.Background(), &entry))
	require.Equal(t, 1, repo.disableUserCalls)
	require.Equal(t, now.Add(15*time.Minute), repo.lastBanUntil)
	require.Equal(t, "disabled", entry.DispositionStatus)
}
