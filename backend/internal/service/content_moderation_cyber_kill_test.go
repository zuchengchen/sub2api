package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type cyberKillDispositionRepo struct {
	cyberDispositionTestRepo
	disabledUserID int64
	disabledKeys   []string
}

func (r *cyberKillDispositionRepo) DisableUserAndActiveAPIKeysForCyberPolicy(_ context.Context, userID int64, _ time.Time) (bool, []string, error) {
	r.disabledUserID = userID
	return true, r.disabledKeys, nil
}

func TestRecordCyberPolicyEvent_KillsConversationsAndRevokesAllKeys(t *testing.T) {
	repo := &cyberKillDispositionRepo{disabledKeys: []string{"sk-key-12", "sk-key-13"}}
	invalidator := &contentModerationTestAuthCacheInvalidator{}

	svc := NewContentModerationService(
		&contentModerationTestSettingRepo{values: map[string]string{
			SettingKeyRiskControlEnabled: "true",
		}},
		repo, nil, nil, nil, nil, invalidator, nil,
	)
	registry := NewGatewayKillSwitchRegistry()
	ctxA, cancelA := context.WithCancel(context.Background())
	defer cancelA()
	ctxB, cancelB := context.WithCancel(context.Background())
	defer cancelB()
	registry.Register(7, "req-a", cancelA)
	registry.Register(7, "req-b", cancelB)
	registry.Register(8, "req-other", cancelB) // 用户 8 的登记复用 cancelB 仅作占位
	svc.conversationTerminator = registry

	svc.RecordCyberPolicyEvent(context.Background(), CyberPolicyRecordInput{
		RequestID:       "req-kill",
		UserID:          7,
		UserEmail:       "u@example.com",
		Model:           "gpt-5",
		UpstreamMessage: "blocked",
		Scope:           cyberPolicyScope(),
		UserRole:        RoleUser,
	})

	require.Equal(t, context.Canceled, ctxA.Err(), "在途请求必须被立即取消")
	require.Equal(t, context.Canceled, ctxB.Err(), "同用户第二个在途请求必须被取消")
	require.Equal(t, 0, registry.CountForUser(7))
	require.Equal(t, 1, registry.CountForUser(8), "其他用户的登记不得被清除")

	require.Equal(t, int64(7), repo.disabledUserID, "必须禁用用户")
	require.Zero(t, repo.disableKeyCalls, "普通用户使用带用户状态检查的批量吊销")
	require.Equal(t, []string{"sk-key-12", "sk-key-13"}, invalidator.keys, "逐 Key 失效认证缓存")
	require.Equal(t, []int64{7}, invalidator.userIDs)

	logs := repo.snapshotLogs()
	require.Len(t, logs, 1)
	require.Equal(t, "disabled", logs[0].DispositionStatus)
	require.True(t, logs[0].AutoBanned)
}

func TestCyberPolicyBanFailureReturnsErrorWithoutInvalidatingAuth(t *testing.T) {
	databaseErr := errors.New("write failed")
	repo := &cyberDispositionTestRepo{disableUserErr: databaseErr}
	invalidator := &contentModerationTestAuthCacheInvalidator{}
	svc := NewContentModerationService(nil, repo, nil, nil, nil, nil, invalidator, nil)
	log := &ContentModerationLog{}

	transitioned, err := svc.applyCyberPolicyDisposition(context.Background(), CyberPolicyRecordInput{UserID: 7}, log)
	require.ErrorIs(t, err, databaseErr)
	require.False(t, transitioned)
	require.Empty(t, invalidator.userIDs)
	require.Empty(t, invalidator.keys)
}
