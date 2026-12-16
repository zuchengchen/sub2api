package repository

import (
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/ent/apikey"
	"github.com/Wei-Shaw/sub2api/ent/userallowedgroup"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func TestAPIKeyRepositorySQLiteRejectsMissingAndDeletedGroups(t *testing.T) {
	ctx := t.Context()
	repo, client := newAPIKeyRepoSQLite(t)
	user := mustCreateAPIKeyRepoUser(t, ctx, client, "group-binding@example.test")
	target, err := client.Group.Create().SetName("retired").SetIsExclusive(true).Save(ctx)
	require.NoError(t, err)
	require.NoError(t, client.Group.UpdateOneID(target.ID).SetDeletedAt(time.Now()).Exec(ctx))

	for _, groupID := range []int64{target.ID, target.ID + 1} {
		key := &service.APIKey{UserID: user.ID, Key: "isolated-group-binding", Name: "isolated", GroupID: &groupID, Status: service.StatusActive}
		require.ErrorIs(t, repo.Create(ctx, key), service.ErrGroupNotFound)
		require.Zero(t, key.ID)
	}

	// The failed live-group check must roll back the outer signup grant too.
	key := &service.APIKey{UserID: user.ID, Key: "isolated-signup-binding", Name: "isolated", GroupID: &target.ID, Status: service.StatusActive}
	require.ErrorIs(t, repo.CreateSignupAPIKey(ctx, key, true), service.ErrGroupNotFound)
	require.Zero(t, key.ID)
	count, err := client.APIKey.Query().Where(apikey.UserIDEQ(user.ID)).Count(ctx)
	require.NoError(t, err)
	require.Zero(t, count)
	granted, err := client.UserAllowedGroup.Query().Where(userallowedgroup.UserIDEQ(user.ID)).Exist(ctx)
	require.NoError(t, err)
	require.False(t, granted)
}
