//go:build unit

package service

import (
	"context"
	"errors"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	"github.com/stretchr/testify/require"
)

type schedulingReaderStub struct {
	schedulerTestOpenAIAccountRepo
	result *Account
	err    error
	ids    []int64
}

func (r *schedulingReaderStub) GetOpenAIAccountForScheduling(ctx context.Context, id int64) (*Account, error) {
	r.ids = append(r.ids, id)
	return r.result, r.err
}

func TestOpenAIAccountSchedulerAuthoritativeRead(t *testing.T) {
	group := int64(45)
	snapshot := Account{ID: 784, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Status: StatusActive, Concurrency: 2, Schedulable: true, GroupIDs: []int64{group}}
	repo := &schedulingReaderStub{schedulerTestOpenAIAccountRepo: schedulerTestOpenAIAccountRepo{accounts: []Account{snapshot}}}
	svc := &OpenAIGatewayService{cfg: &config.Config{}, accountRepo: repo, schedulerSnapshot: &SchedulerSnapshotService{}}
	// The scheduler fails closed for an unresolved group. Mirror the
	// authenticated, hydrated group on a normal direct request.
	authGroup := &Group{ID: group, Status: StatusActive, Platform: PlatformOpenAI, Hydrated: true}
	ctx := context.WithValue(t.Context(), ctxkey.Group, authGroup)
	read := func() *Account {
		return svc.recheckSelectedOpenAIAccountFromDB(ctx, &snapshot, &group, PlatformOpenAI, "gpt-5.4", false, OpenAIEndpointCapabilityResponses)
	}
	latest := snapshot
	latest.Priority = 32
	repo.result = &latest
	require.Same(t, &latest, read())
	authGroup.RequirePrivacySet = true
	require.Nil(t, read(), "a fresh account still needs to meet the group privacy requirement")
	authGroup.RequirePrivacySet = false
	latest.GroupIDs = nil
	require.Nil(t, read(), "removing a group must invalidate the cached selection without changing updated_at")
	latest = snapshot
	latest.Schedulable = false
	require.Nil(t, read())
	latest = snapshot
	latest.ID++
	require.Nil(t, read())
	latest = snapshot
	repo.err = errors.New("read failed")
	require.Nil(t, read(), "a read error must not cause a fallback to stale eligibility")
	require.Equal(t, []int64{784, 784, 784, 784, 784, 784}, repo.ids)
	svc.accountRepo = repo.schedulerTestOpenAIAccountRepo
	require.Equal(t, &snapshot, read())
}
