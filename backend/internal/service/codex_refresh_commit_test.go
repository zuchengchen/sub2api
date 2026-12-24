//go:build unit

package service

import (
	"context"
	"crypto/sha256"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/DATA-DOG/go-sqlmock"
	dbent "github.com/Wei-Shaw/sub2api/ent"
	"github.com/Wei-Shaw/sub2api/internal/pkg/codextransport"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

type codexCommitClient struct {
	OpenAIOAuthClient
	calls atomic.Int32
	next  string
}

func (c *codexCommitClient) RefreshTokenWithClientID(context.Context, string, string, string) (*openai.TokenResponse, error) {
	c.calls.Add(1)
	return &openai.TokenResponse{AccessToken: "updated-access", RefreshToken: c.next, ExpiresIn: 3600}, nil
}

func TestCodexRefreshRotationCommit(t *testing.T) {
	for _, mode := range []string{"direct", "commit", "rollback", "commit_error", "write_error", "lost_cas", "unchanged", "omitted"} {
		t.Run(mode, func(t *testing.T) {
			// A separate service models an import without the account's SQL
			// or refresh lock. Only the shared grant claim can block it.
			path := filepath.Join(t.TempDir(), "rollout")
			require.NoError(t, os.WriteFile(path, []byte(`{"mode":"off"}`), 0600))
			t.Setenv(codextransport.RolloutEnv, path)
			server := miniredis.RunT(t)
			store := redis.NewClient(&redis.Options{Addr: server.Addr(), MaxRetries: -1})
			t.Cleanup(func() { _ = store.Close() })
			codextransport.UseSessionStore(store)

			a, repo, _, api, _ := newOpenAIRefreshCASFixture()
			old := a.GetOpenAIRefreshToken()
			client := &codexCommitClient{next: "rotated-refresh"}
			if mode == "omitted" {
				client.next = ""
			} else if mode == "unchanged" {
				client.next = old
			}
			svc := NewOpenAIOAuthService(nil, client)
			defer svc.Stop()
			svc.SetStoredAccountRefresh(api, NewOpenAITokenRefresher(svc, repo))
			other := NewOpenAIOAuthService(nil, client)
			defer other.Stop()
			importCtx := WithCodexRefreshImport(t.Context(), openai.ClientID)
			rejectOld := func() {
				t.Helper()
				for _, s := range []*OpenAIOAuthService{svc, other} {
					_, err := s.RefreshToken(importCtx, old, "")
					require.ErrorIs(t, err, ErrCodexOAuthDeliveryUnknown)
					require.ErrorIs(t, err, errCodexRefreshAlreadyClaimed)
				}
				require.EqualValues(t, 1, client.calls.Load())
			}
			rotated := client.next != "" && client.next != old
			repo.beforeCAS = func(row *Account) {
				if rotated {
					rejectOld()
				} else {
					require.Empty(t, server.Keys())
				}
				if mode == "lost_cas" {
					row.Credentials["operator_setting"] = "changed"
				}
			}
			if mode == "write_error" {
				repo.updateErr = errors.New("synthetic CAS write failed")
			}

			ctx := t.Context()
			var tx *dbent.Tx
			var mock sqlmock.Sqlmock
			if mode == "commit" || mode == "rollback" || mode == "commit_error" {
				db, m, err := sqlmock.New()
				require.NoError(t, err)
				defer db.Close()
				mock = m
				mock.ExpectBegin()
				tx, err = dbent.NewClient(dbent.Driver(entsql.OpenDB(dialect.Postgres, db))).Tx(ctx)
				require.NoError(t, err)
				ctx = dbent.NewTxContext(ctx, tx)
			}
			_, err := svc.RefreshStoredAccount(ctx, a)
			if mode == "write_error" {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, 1, repo.casCalls)
			if tx != nil {
				rejectOld()
				switch mode {
				case "commit":
					mock.ExpectCommit()
					require.NoError(t, tx.Commit())
				case "rollback":
					mock.ExpectRollback()
					require.NoError(t, tx.Rollback())
				case "commit_error":
					mock.ExpectCommit().WillReturnError(errors.New("synthetic commit failed"))
					require.Error(t, tx.Commit())
				}
				require.NoError(t, mock.ExpectationsWereMet())
			}
			if !rotated || mode == "direct" || mode == "commit" {
				require.Empty(t, server.Keys())
				require.Empty(t, svc.codexRefreshGrants)
			} else {
				rejectOld()
				require.Len(t, server.Keys(), 1)
				_, err := other.RefreshToken(importCtx, "independent-new-grant", "")
				require.NoError(t, err)
				require.EqualValues(t, 2, client.calls.Load())
				require.Len(t, server.Keys(), 1)
			}
		})
	}
}

func TestCodexRefreshRotationRequiresExactPersistedGrant(t *testing.T) {
	a, _, _, _, _ := newOpenAIRefreshCASFixture()
	ctx := WithCodexAuxiliaryAccount(withCodexRefreshCommit(t.Context(), a), a)
	var releases int
	old := sha256.Sum256([]byte(a.GetOpenAIRefreshToken()))
	require.True(t, holdCodexRefreshRotation(ctx, old, "expected", func() { releases++ }))
	confirmCodexRefreshOnCommit(ctx, a, map[string]any{"refresh_token": "other"})
	require.Zero(t, releases)
	changed := snapshotOAuthRefreshAccount(a)
	changed.ID++
	confirmCodexRefreshOnCommit(ctx, changed, map[string]any{"refresh_token": "expected"})
	require.Zero(t, releases)
	for range 2 {
		confirmCodexRefreshOnCommit(ctx, a, map[string]any{"refresh_token": "expected"})
	}
	require.Equal(t, 1, releases)
	a.Credentials["client_id"] = "different-client"
	require.Nil(t, withCodexRefreshCommit(t.Context(), a).Value(codexRefreshCommitKey{}))
}
