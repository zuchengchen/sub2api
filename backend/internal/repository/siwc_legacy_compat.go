package repository

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/Wei-Shaw/sub2api/ent"
	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/Wei-Shaw/sub2api/internal/siwc/legacycompat"
)

func legacySIWCStore(cfg *config.Config, db *sql.DB) (*legacycompat.Store, error) {
	legacy, err := NewAESEncryptor(cfg)
	if err != nil {
		return nil, err
	}
	return legacycompat.New(legacy, NewOpenAICredentialEncryptor(cfg, legacy, db)), nil
}

// reconcileLegacySIWCAtStartup runs after the migrations and bootstrap
// validation and before the application starts workers or accepts traffic.
func reconcileLegacySIWCAtStartup(ctx context.Context, db *sql.DB, client *ent.Client, cfg *config.Config) error {
	if !cfg.Totp.EncryptionKeyConfigured {
		var encryptedLegacyGrants bool
		err := db.QueryRowContext(ctx, `
			SELECT EXISTS (SELECT 1 FROM openai_siwc_grants WHERE grant_encrypted <> '')`).
			Scan(&encryptedLegacyGrants)
		if err != nil {
			return err
		}
		if encryptedLegacyGrants {
			return errors.New("existing SIWC grants require the original server TOTP encryption key")
		}
	}
	store, err := legacySIWCStore(cfg, db)
	if err != nil {
		return err
	}
	ids, err := store.Reconcile(ctx, db)
	if err != nil || len(ids) == 0 {
		return err
	}

	redisClient := InitRedis(cfg)
	defer redisClient.Close()
	schedulerCache := ProvideSchedulerCache(redisClient, cfg)
	accounts := NewAccountRepository(client, db, schedulerCache)
	for _, id := range ids {
		account, err := accounts.GetByID(ctx, id)
		switch {
		case errors.Is(err, service.ErrAccountNotFound):
			err = schedulerCache.DeleteAccount(ctx, id)
		case err == nil:
			err = schedulerCache.SetAccount(ctx, account)
		}
		if err != nil {
			return fmt.Errorf("refresh migrated SIWC account %d scheduler cache: %w", id, err)
		}
	}
	return nil
}

// PrepareLegacySIWCRollback projects final native account settings after the
// upgraded server and all workers have stopped. It does not run migrations.
func PrepareLegacySIWCRollback(ctx context.Context, cfg *config.Config) error {
	db, err := sql.Open("postgres", cfg.Database.DSNWithTimezone(cfg.Timezone))
	if err != nil {
		return err
	}
	defer db.Close()
	store, err := legacySIWCStore(cfg, db)
	if err != nil {
		return err
	}
	return store.PrepareRollback(ctx, db)
}
