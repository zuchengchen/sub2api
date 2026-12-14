//go:build unit

package service

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
)

type openAITokenFillRepo struct {
	*codexOAuthOwnerRepo
	readIDs []int64
}

func (r *openAITokenFillRepo) GetOpenAICachedInferenceAccount(_ context.Context, id int64) (*Account, error) {
	r.readIDs = append(r.readIDs, id)
	a := r.stub.account
	if a == nil || r.stub.getErr != nil {
		return nil, r.stub.getErr
	}
	return &Account{
		ID: a.ID, Platform: a.Platform, Type: a.Type, Status: a.Status,
		Schedulable: a.Schedulable, Credentials: a.Credentials, ProxyID: a.ProxyID,
	}, nil
}

func TestOpenAITokenCacheFillInferenceProjection(t *testing.T) {
	for _, tc := range []struct {
		name                       string
		selectedVersion, dbVersion int
		change                     func(*Account)
		wantLatest, disabled       bool
		wantErr                    string
	}{
		{name: "unversioned"},
		{name: "first rotation", dbVersion: 1, wantLatest: true},
		{name: "advanced", selectedVersion: 1, dbVersion: 2, wantLatest: true},
		{name: "rollback", selectedVersion: 2, dbVersion: 1},
		{name: "owner changed without version", change: func(a *Account) { a.Credentials["chatgpt_account_id"] = "different" }, wantErr: "OpenAI OAuth credential owner changed"},
		{name: "missing rotated token", dbVersion: 2, change: func(a *Account) { delete(a.Credentials, "access_token") }, wantErr: "access_token not found after version check"},
		{name: "inactive", change: func(a *Account) { a.Status = AccountStatusInactive }, disabled: true},
		{name: "plan downgraded during rotation", dbVersion: 2, change: func(a *Account) { a.Credentials["plan_type"] = "free" }, disabled: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			selected := codexOAuthOwnerAccount(t, "user-a")
			selected.Credentials["_token_version"] = tc.selectedVersion
			current := snapshotOAuthRefreshAccount(selected)
			proxyID := int64(83)
			current.ProxyID = &proxyID
			current.Credentials["_token_version"] = tc.dbVersion
			current.Credentials["access_token"] = codexOAuthOwnerJWT(t, map[string]any{
				"chatgpt_account_id": "workspace-a", "chatgpt_user_id": "user-a",
			}, "database")
			if tc.change != nil {
				tc.change(current)
			}

			repo := &openAITokenFillRepo{codexOAuthOwnerRepo: &codexOAuthOwnerRepo{stub: &openAIAccountRepoStub{account: current}}}
			cache := newOpenAITokenCacheStub()
			provider := NewOpenAITokenProvider(repo, cache, nil)
			token, err := provider.getAccessToken(t.Context(), selected, true)
			require.Equal(t, []int64{selected.ID}, repo.readIDs)
			require.Zero(t, repo.stub.getCalled)
			switch {
			case tc.disabled:
				require.ErrorIs(t, err, errOpenAIInferenceAccountDisabled)
				var failure *openAICredentialFailureAccountError
				require.ErrorAs(t, err, &failure)
				require.Equal(t, current.ID, failure.account.ID)
				require.Equal(t, current.Status, failure.account.Status)
				require.Equal(t, current.ProxyID, failure.account.ProxyID)
				require.Equal(t, current.Credentials, failure.account.Credentials)
				require.Empty(t, token)
			case tc.wantErr != "":
				require.EqualError(t, err, tc.wantErr)
				require.Empty(t, token)
			case tc.wantLatest:
				require.NoError(t, err)
				require.Equal(t, current.GetOpenAIAccessToken(), token)
			default:
				require.NoError(t, err)
				require.Equal(t, selected.GetOpenAIAccessToken(), token)
				require.Equal(t, token, cache.tokens[OpenAITokenCacheKey(selected)])
				require.EqualValues(t, 1, cache.setCalled)
				return
			}
			require.Zero(t, cache.setCalled)
		})
	}
}

func TestOpenAITokenCacheFillReaderCompatibility(t *testing.T) {
	for _, tc := range []struct {
		name                           string
		inference, projection, missing bool
		readErr                        error
	}{
		{name: "non-inference", projection: true},
		{name: "legacy repository", inference: true},
		{name: "missing row", inference: true, projection: true, missing: true},
		{name: "database error", inference: true, projection: true, readErr: errors.New("read failed")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			selected := codexOAuthOwnerAccount(t, "user-a")
			stub := &openAIAccountRepoStub{account: selected, getErr: tc.readErr}
			if tc.missing {
				stub.account = nil
			}
			reader := &openAITokenFillRepo{codexOAuthOwnerRepo: &codexOAuthOwnerRepo{stub: stub}}
			var repo AccountRepository = reader
			if !tc.projection {
				repo = reader.codexOAuthOwnerRepo
			}
			cache := newOpenAITokenCacheStub()
			provider := NewOpenAITokenProvider(repo, cache, nil)
			token, err := provider.getAccessToken(t.Context(), selected, tc.inference)
			require.NoError(t, err)
			require.Equal(t, selected.GetOpenAIAccessToken(), token)
			require.Equal(t, token, cache.tokens[OpenAITokenCacheKey(selected)])
			require.EqualValues(t, 1, cache.setCalled)
			if tc.inference && tc.projection {
				require.Equal(t, []int64{selected.ID}, reader.readIDs)
				require.Zero(t, stub.getCalled)
			} else {
				require.Empty(t, reader.readIDs)
				require.EqualValues(t, 1, stub.getCalled)
			}
		})
	}
}
