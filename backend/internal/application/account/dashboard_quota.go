package account

import (
	"context"
	"errors"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	accountdomain "github.com/chenyme/grok2api/backend/internal/domain/account"
	"github.com/chenyme/grok2api/backend/internal/infra/provider"
	"github.com/chenyme/grok2api/backend/internal/infra/security"
	"github.com/chenyme/grok2api/backend/internal/pkg/batch"
)

type dashboardQuotaRepository interface {
	GetDashboardQuotas(context.Context, []uint64) (map[uint64]accountdomain.DashboardQuota, error)
	SaveDashboardQuota(context.Context, uint64, string, accountdomain.DashboardQuota) error
	ClearDashboardQuota(context.Context, uint64, string) error
}

// Web is the hub of the existing high-confidence provider links. A standalone
// Console SSO can use its own snapshot. Unlinked Build OAuth has no SSO source.
func dashboardQuotaSourceID(credential accountdomain.Credential) uint64 {
	if credential.Provider == accountdomain.ProviderWeb {
		return credential.ID
	}
	if credential.Provider == accountdomain.ProviderConsole || credential.Provider == accountdomain.ProviderBuild {
		for _, linked := range credential.LinkedAccounts {
			if linked.Provider == accountdomain.ProviderWeb && linked.ID != 0 {
				return linked.ID
			}
		}
		if credential.Provider == accountdomain.ProviderConsole {
			return credential.ID
		}
	}
	return 0
}

func (s *Service) loadDashboardQuotas(ctx context.Context, credentials []accountdomain.Credential) (map[uint64]accountdomain.DashboardQuota, error) {
	store, ok := s.accounts.(dashboardQuotaRepository)
	if !ok {
		return nil, nil
	}
	ids := make([]uint64, 0, len(credentials))
	seen := make(map[uint64]struct{}, len(credentials))
	for _, credential := range credentials {
		id := dashboardQuotaSourceID(credential)
		if _, exists := seen[id]; id == 0 || exists {
			continue
		}
		seen[id] = struct{}{}
		ids = append(ids, id)
	}
	return store.GetDashboardQuotas(ctx, ids)
}

func currentDashboardQuota(credential accountdomain.Credential, quotas map[uint64]accountdomain.DashboardQuota, now time.Time) *accountdomain.DashboardQuota {
	value, ok := quotas[dashboardQuotaSourceID(credential)]
	if !ok || !value.Available(now) {
		return nil
	}
	return &value
}

// RefreshDashboardQuota updates only the new management snapshot. It must not
// disable an inference account or clear its existing billing/quota state.
func (s *Service) RefreshDashboardQuota(ctx context.Context, id uint64) error {
	store, ok := s.accounts.(dashboardQuotaRepository)
	if !ok || s.providers == nil {
		return provider.ErrDashboardQuotaUnavailable
	}
	credential, err := s.accounts.Get(ctx, id)
	if err != nil {
		return mapRepositoryError(err)
	}
	sourceID := dashboardQuotaSourceID(credential)
	if sourceID == 0 {
		return provider.ErrDashboardQuotaUnavailable
	}
	adapter, _ := s.providers.Get(accountdomain.ProviderConsole)
	reader, ok := adapter.(provider.DashboardQuotaAdapter)
	if !ok {
		return provider.ErrDashboardQuotaUnavailable
	}
	_, err, _ = s.quotaSyncs.Do("dashboard:"+strconv.FormatUint(sourceID, 10), func() (any, error) {
		source, err := s.accounts.Get(ctx, sourceID)
		if err != nil {
			return nil, mapRepositoryError(err)
		}
		if source.AuthType != accountdomain.AuthTypeSSO || source.AuthStatus != accountdomain.AuthStatusActive || source.EncryptedAccessToken == "" {
			return nil, provider.ErrDashboardQuotaUnavailable
		}
		fingerprint := security.HashToken(source.EncryptedAccessToken)
		quota, err := reader.ReadDashboardQuota(ctx, source)
		if err == nil && !quota.Available(s.now()) {
			err = provider.ErrDashboardQuotaUnavailable
		}
		if err != nil {
			// Cancellation is not evidence that the upstream data is unavailable.
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, errors.Join(err, store.ClearDashboardQuota(ctx, sourceID, fingerprint))
		}
		return nil, store.SaveDashboardQuota(ctx, sourceID, fingerprint, quota)
	})
	return err
}

const dashboardQuotaFilterBatchSize = 200

func (s *Service) unsyncedDashboardQuotaIDs(ctx context.Context, credentials []accountdomain.Credential, now time.Time) ([]uint64, error) {
	if len(credentials) == 0 {
		return []uint64{}, nil
	}
	quotas, err := s.loadDashboardQuotas(ctx, credentials)
	if err != nil {
		return nil, mapRepositoryError(err)
	}
	ids := make([]uint64, 0, len(credentials))
	for _, credential := range credentials {
		sourceID := dashboardQuotaSourceID(credential)
		quota, ok := quotas[sourceID]
		if !ok || !quota.Available(now) {
			ids = append(ids, credential.ID)
		}
	}
	return ids, nil
}

func (s *Service) filterUnsyncedDashboardQuotaIDs(ctx context.Context, value accountdomain.Provider, ids []uint64, all bool, now time.Time) ([]uint64, error) {
	if _, ok := s.accounts.(dashboardQuotaRepository); !ok {
		return nil, provider.ErrDashboardQuotaUnavailable
	}
	if all {
		result := make([]uint64, 0, len(ids))
		var afterID uint64
		for {
			credentials, _, err := s.accounts.ListProviderAccountBatch(ctx, value, afterID, dashboardQuotaFilterBatchSize)
			if err != nil {
				return nil, mapRepositoryError(err)
			}
			if len(credentials) == 0 {
				break
			}
			afterID = credentials[len(credentials)-1].ID
			eligible := make([]accountdomain.Credential, 0, len(credentials))
			for _, credential := range credentials {
				if credential.Enabled && credential.AuthStatus == accountdomain.AuthStatusActive {
					eligible = append(eligible, credential)
				}
			}
			missing, err := s.unsyncedDashboardQuotaIDs(ctx, eligible, now)
			if err != nil {
				return nil, err
			}
			result = append(result, missing...)
			if len(credentials) < dashboardQuotaFilterBatchSize {
				break
			}
		}
		return result, nil
	}
	credentials := make([]accountdomain.Credential, 0, len(ids))
	for _, id := range ids {
		credential, err := s.accounts.Get(ctx, id)
		if err != nil {
			return nil, mapRepositoryError(err)
		}
		credentials = append(credentials, credential)
	}
	result := make([]uint64, 0, len(credentials))
	for start := 0; start < len(credentials); start += dashboardQuotaFilterBatchSize {
		end := min(start+dashboardQuotaFilterBatchSize, len(credentials))
		missing, err := s.unsyncedDashboardQuotaIDs(ctx, credentials[start:end], now)
		if err != nil {
			return nil, err
		}
		result = append(result, missing...)
	}
	return result, nil
}

var errDashboardQuotaSkipped = errors.New("dashboard quota sync skipped after egress block")

func (s *Service) runDashboardQuotaBatch(ctx context.Context, operation string, value accountdomain.Provider, ids []uint64, progress BatchProgressObserver) (int, int, int, error) {
	if progress != nil {
		if err := progress(0, len(ids)); err != nil {
			return 0, 0, 0, err
		}
	}
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	var blocked atomic.Bool
	var blockedLogged atomic.Bool
	var succeededCount, failedCount, skippedCount atomic.Int64
	var progressMu sync.Mutex
	var progressErr error
	completed := 0
	summary, batchErr := batch.ForEachObserved(runCtx, ids, batch.Options{Workers: s.syncPool.Limit(), Pool: s.syncPool}, func(workCtx context.Context, id uint64) (struct{}, error) {
		if blocked.Load() {
			return struct{}{}, errDashboardQuotaSkipped
		}
		err := s.RefreshDashboardQuota(workCtx, id)
		if err != nil && errors.Is(err, provider.ErrEgressBlocked) {
			blocked.Store(true)
			if blockedLogged.CompareAndSwap(false, true) {
				s.logger.Warn("dashboard_quota_batch_egress_blocked", "operation", operation, "provider", string(value), "retry_after", provider.ErrorRetryAfter(err), "error", err)
			}
		}
		return struct{}{}, err
	}, func(_ int, result batch.Result[struct{}]) {
		switch {
		case result.Err == nil:
			succeededCount.Add(1)
		case errors.Is(result.Err, provider.ErrEgressBlocked), errors.Is(result.Err, errDashboardQuotaSkipped):
			skippedCount.Add(1)
		default:
			failedCount.Add(1)
		}
		progressMu.Lock()
		completed++
		if progress != nil && progressErr == nil {
			if notifyErr := progress(completed, len(ids)); notifyErr != nil {
				progressErr = notifyErr
				cancel()
			}
		}
		progressMu.Unlock()
	})
	succeeded, failed, skipped := int(succeededCount.Load()), int(failedCount.Load()), int(skippedCount.Load())
	if batchErr != nil && progressErr == nil && ctx.Err() != nil {
		batchErr = ctx.Err()
	} else if progressErr != nil {
		batchErr = errors.Join(batchErr, progressErr)
	}
	snapshot := s.syncPool.Snapshot()
	s.logger.Info("account_bulk_completed", "operation", operation, "total", summary.Total, "submitted", summary.Submitted, "succeeded", succeeded, "failed", failed, "skipped", skipped, "panicked", summary.Panicked, "duration_ms", summary.Duration.Milliseconds(), "canceled", summary.Canceled, "pool_limit", snapshot.Limit, "pool_active", snapshot.Active, "pool_queued", snapshot.Queued, "pool_peak", snapshot.Peak, "error", batchErr)
	if batchErr != nil {
		return 0, 0, 0, batchErr
	}
	return succeeded, failed, skipped, nil
}

func (s *Service) RefreshDashboardQuotas(ctx context.Context, value accountdomain.Provider, ids []uint64, all bool, onlyUnsynced bool, progress BatchProgressObserver) (int, int, int, error) {
	var err error
	if all {
		ids, err = s.accounts.ListEnabledAccountIDs(ctx, value, false)
	} else {
		ids, err = normalizeBatchIDs(ids)
	}
	if err != nil {
		return 0, 0, 0, err
	}
	if onlyUnsynced {
		ids, err = s.filterUnsyncedDashboardQuotaIDs(ctx, value, ids, all, s.now())
		if err != nil {
			return 0, 0, 0, err
		}
	}
	return s.runDashboardQuotaBatch(ctx, "dashboard_quota_sync", value, ids, progress)
}
