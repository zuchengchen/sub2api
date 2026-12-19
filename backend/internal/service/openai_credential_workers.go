package service

import (
	"context"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/mihomo"
	"github.com/Wei-Shaw/sub2api/internal/workerruntime"
)

func NewOpenAICredentialOperationsWorker(guard *AccountTokenGuardV2Service, relogin *OpenAIReloginService, mihomoDir string) workerruntime.Component {
	var manager *mihomo.Manager
	return newStartStopPoolWorker(
		workerruntime.Descriptor{
			Name: "openai-credential-operations", Kind: workerruntime.KindPool, Group: "auth",
			CoordinationMode: workerruntime.CoordinationPerInstance,
		},
		func() error {
			manager = mihomo.New(mihomoDir)
			guard.Start()
			return nil
		},
		func() {
			guard.Stop()
			relogin.Stop()
			if manager != nil {
				manager.Close()
			}
		},
		func() workerruntime.PoolStatus { return workerruntime.PoolStatus{} },
	)
}

// OpenAISIWCProxyWarmAccountRepository avoids hydrating unrelated accounts,
// credentials, and relation data on every periodic port-membership refresh.
type OpenAISIWCProxyWarmAccountRepository interface {
	ListOpenAISIWCProxyWarmAccounts(context.Context) ([]Account, error)
}

// NewOpenAISIWCProxyWarmWorker refreshes the same static proxy membership and
// concurrency targets used by Ranxi, restricted to SIWC accounts.
func NewOpenAISIWCProxyWarmWorker(accounts AccountRepository, proxies ProxyRepository) (*workerruntime.PeriodicJob, error) {
	var lastProxyRefresh time.Time
	return workerruntime.NewPeriodicJob(workerruntime.PeriodicJobSpec{
		Descriptor: workerruntime.Descriptor{
			Name: "openai-siwc-proxies", Kind: workerruntime.KindPeriodic, Group: "auth",
			CoordinationMode: workerruntime.CoordinationPerInstance,
		},
		Interval:       5 * time.Second,
		Timeout:        10 * time.Second,
		RunImmediately: true,
		Run: func(ctx context.Context) error {
			var rows []Account
			var err error
			if repo, ok := accounts.(OpenAISIWCProxyWarmAccountRepository); ok {
				rows, err = repo.ListOpenAISIWCProxyWarmAccounts(ctx)
			} else {
				rows, err = accounts.ListByPlatform(ctx, PlatformOpenAI)
			}
			if err != nil {
				return err
			}
			groups := make(map[int64][]int64)
			target := 0
			for i := range rows {
				a := &rows[i]
				if !a.IsSIWCEnabled() || !a.IsActive() || !a.OpenAIRequestProxyEnabled() {
					continue
				}
				groups[a.ID] = a.OpenAIRequestProxyIDs()
				if a.Schedulable {
					target = min(4096, target+max(1, min(a.Concurrency, 4096)))
				}
			}
			mihomo.SetBPSStaticRequestGroups(groups)
			if len(groups) == 0 {
				return nil
			}
			now := time.Now()
			if !now.Before(lastProxyRefresh.Add(15 * time.Second)) {
				lastProxyRefresh = now
				proxyRows, err := proxies.ListActive(ctx)
				if err != nil {
					return err
				}
				records := make([]mihomo.BPSStaticProxy, 0, len(proxyRows))
				for i := range proxyRows {
					p := &proxyRows[i]
					if !p.IsExpired(now) {
						records = append(records, mihomo.BPSStaticProxy{ID: p.ID, Name: p.Name, URL: p.URL(), ExpiresAt: p.ExpiresAt})
					}
				}
				mihomo.SetBPSStaticProxyRecords(records)
			}
			mihomo.WarmBPSPools(ctx, 0, target)
			return nil
		},
	})
}
