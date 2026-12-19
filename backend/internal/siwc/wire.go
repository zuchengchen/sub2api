package siwc

import (
	"database/sql"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/redis/go-redis/v9"
)

func NewHandler(cfg *config.Config, db *sql.DB, sessions *redis.Client, encryptor service.SecretEncryptor,
	accounts service.AccountRepository, proxies service.ProxyRepository, upstream service.HTTPUpstream,
	concurrency *service.ConcurrencyService,
) *Handler {
	if cfg.SIWC.OwnerUserID <= 0 {
		return nil
	}
	return &Handler{
		ownerID: cfg.SIWC.OwnerUserID, store: &store{db: db, sessions: sessions, encryptor: encryptor},
		accounts: accounts, proxies: proxies, auth: Auth{}, upstream: upstream, concurrency: concurrency,
	}
}
