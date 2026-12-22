package account

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	accountdomain "github.com/chenyme/grok2api/backend/internal/domain/account"
	"github.com/chenyme/grok2api/backend/internal/infra/persistence/relational"
	"github.com/chenyme/grok2api/backend/internal/infra/provider"
	"github.com/chenyme/grok2api/backend/internal/infra/runtime/memory"
	"github.com/chenyme/grok2api/backend/internal/infra/security"
)

func TestDashboardQuotaShowsOneSnapshotForLinkedProviders(t *testing.T) {
	now := time.Now().UTC()
	quota := accountdomain.DashboardQuota{PlanName: "Free", BudgetCents: 100, UsedCents: 18, ResetAt: now.Add(time.Hour), SyncedAt: now}
	values := map[uint64]accountdomain.DashboardQuota{7: quota}
	webLink := []accountdomain.LinkedAccount{{ID: 7, Provider: accountdomain.ProviderWeb}}
	for _, credential := range []accountdomain.Credential{
		{ID: 7, Provider: accountdomain.ProviderWeb},
		{ID: 8, Provider: accountdomain.ProviderConsole, LinkedAccounts: webLink},
		{ID: 9, Provider: accountdomain.ProviderBuild, LinkedAccounts: webLink},
	} {
		if got := currentDashboardQuota(credential, values, now); got == nil || *got != quota {
			t.Fatalf("provider %s returned %v, want the shared snapshot", credential.Provider, got)
		}
		if got := currentDashboardQuota(credential, values, quota.ResetAt); got != nil {
			t.Fatalf("provider %s showed a previous week's quota", credential.Provider)
		}
	}
	if got := currentDashboardQuota(accountdomain.Credential{ID: 9, Provider: accountdomain.ProviderBuild}, values, now); got != nil {
		t.Fatal("unlinked Build account unexpectedly used another account's Dashboard quota")
	}
}

func TestDashboardQuotaRefreshDoesNotChangeRoutingState(t *testing.T) {
	ctx := t.Context()
	db, err := relational.OpenSQLite(ctx, filepath.Join(t.TempDir(), "dashboard-quota.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.InitializeSchema(ctx); err != nil {
		t.Fatal(err)
	}
	repo := relational.NewAccountRepository(db)
	makeAccount := func(value accountdomain.Provider, auth accountdomain.AuthType) accountdomain.Credential {
		t.Helper()
		credential, _, err := repo.UpsertByIdentity(ctx, accountdomain.Credential{
			Provider: value, AuthType: auth, Name: string(value), SourceKey: string(value), UserID: "linked-test-user",
			EncryptedAccessToken: "synthetic-credential-" + string(value), AuthStatus: accountdomain.AuthStatusActive, Enabled: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		return credential
	}
	web := makeAccount(accountdomain.ProviderWeb, accountdomain.AuthTypeSSO)
	build := makeAccount(accountdomain.ProviderBuild, accountdomain.AuthTypeOAuth)
	console := makeAccount(accountdomain.ProviderConsole, accountdomain.AuthTypeSSO)
	for _, id := range []uint64{web.ID, build.ID, console.ID} {
		if err := repo.ReconcileProviderLinks(ctx, id); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now().UTC().Truncate(time.Second)
	if err := repo.ReplaceQuotaWindows(ctx, web.ID, accountdomain.WebTierBasic, now, []accountdomain.QuotaWindow{{
		Mode: "fast", Remaining: 7, Total: 10, SyncedAt: &now, UpdatedAt: now,
	}}); err != nil {
		t.Fatal(err)
	}
	adapter := &dashboardQuotaReaderStub{quota: accountdomain.DashboardQuota{PlanName: "Free", UsedCents: 18, BudgetCents: 100, ResetAt: now.Add(time.Hour), SyncedAt: now}}
	service := NewService(repo, nil, nil, nil, provider.NewRegistry(adapter), nil, memory.NewLockStore())
	if err := service.RefreshDashboardQuota(ctx, build.ID); err != nil || adapter.source != web.ID {
		t.Fatalf("refresh via Build: source=%d err=%v", adapter.source, err)
	}
	linked, err := repo.Get(ctx, console.ID)
	if err != nil {
		t.Fatal(err)
	}
	values, err := service.loadDashboardQuotas(ctx, []accountdomain.Credential{linked})
	if value := currentDashboardQuota(linked, values, now); err != nil || value == nil || *value != adapter.quota {
		t.Fatalf("Console dashboard quota=%v err=%v", value, err)
	}
	adapter.err = provider.ErrUnauthorized
	if err := service.RefreshDashboardQuota(ctx, console.ID); !errors.Is(err, provider.ErrUnauthorized) {
		t.Fatalf("refresh failure=%v", err)
	}
	values, err = repo.GetDashboardQuotas(ctx, []uint64{web.ID})
	if err != nil || len(values) != 0 {
		t.Fatalf("unavailable Dashboard snapshot still present: %v err=%v", values, err)
	}
	windows, err := repo.GetQuotaWindows(ctx, []uint64{web.ID})
	if err != nil || len(windows[web.ID]) != 1 || windows[web.ID][0].Remaining != 7 {
		t.Fatalf("legacy routing windows=%v err=%v", windows, err)
	}
	web, err = repo.Get(ctx, web.ID)
	if err != nil || !web.Enabled || web.AuthStatus != accountdomain.AuthStatusActive {
		t.Fatalf("Dashboard failure changed the inference account: enabled=%t auth=%s err=%v", web.Enabled, web.AuthStatus, err)
	}
}

type dashboardQuotaReaderStub struct {
	mu      sync.Mutex
	quota   accountdomain.DashboardQuota
	source  uint64
	sources []uint64
	err     error
}

func (*dashboardQuotaReaderStub) Provider() accountdomain.Provider {
	return accountdomain.ProviderConsole
}

func (s *dashboardQuotaReaderStub) ReadDashboardQuota(_ context.Context, credential accountdomain.Credential) (accountdomain.DashboardQuota, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.source = credential.ID
	s.sources = append(s.sources, credential.ID)
	return s.quota, s.err
}

func (s *dashboardQuotaReaderStub) calls() []uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]uint64(nil), s.sources...)
}

func TestRefreshDashboardQuotasOnlyUnsyncedSkipsAvailableSnapshots(t *testing.T) {
	ctx := t.Context()
	db, err := relational.OpenSQLite(ctx, filepath.Join(t.TempDir(), "dashboard-quota-missing.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.InitializeSchema(ctx); err != nil {
		t.Fatal(err)
	}
	repo := relational.NewAccountRepository(db)
	makeAccount := func(value accountdomain.Provider, userID, sourceKey string) accountdomain.Credential {
		t.Helper()
		credential, _, err := repo.UpsertByIdentity(ctx, accountdomain.Credential{
			Provider: value, AuthType: accountdomain.AuthTypeSSO, Name: string(value) + "-" + userID,
			SourceKey: sourceKey, UserID: userID, Email: userID + "@example.test",
			EncryptedAccessToken: "synthetic-credential-" + sourceKey, AuthStatus: accountdomain.AuthStatusActive, Enabled: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		return credential
	}
	now := time.Now().UTC().Truncate(time.Second)
	quota := accountdomain.DashboardQuota{PlanName: "Free", BudgetCents: 100, UsedCents: 18, ResetAt: now.Add(time.Hour), SyncedAt: now}
	expired := accountdomain.DashboardQuota{PlanName: "Free", BudgetCents: 100, UsedCents: 18, ResetAt: now.Add(-time.Hour), SyncedAt: now.Add(-2 * time.Hour)}
	webSynced := makeAccount(accountdomain.ProviderWeb, "user-synced", "web-synced")
	webMissing := makeAccount(accountdomain.ProviderWeb, "user-missing", "web-missing")
	webExpired := makeAccount(accountdomain.ProviderWeb, "user-expired", "web-expired")
	consoleSynced := makeAccount(accountdomain.ProviderConsole, "user-synced", "console-synced")
	for _, id := range []uint64{webSynced.ID, webMissing.ID, webExpired.ID, consoleSynced.ID} {
		if err := repo.ReconcileProviderLinks(ctx, id); err != nil {
			t.Fatal(err)
		}
	}
	if err := repo.SaveDashboardQuota(ctx, webSynced.ID, security.HashToken(webSynced.EncryptedAccessToken), quota); err != nil {
		t.Fatal(err)
	}
	if err := repo.SaveDashboardQuota(ctx, webExpired.ID, security.HashToken(webExpired.EncryptedAccessToken), expired); err != nil {
		t.Fatal(err)
	}
	adapter := &dashboardQuotaReaderStub{quota: accountdomain.DashboardQuota{PlanName: "Free", BudgetCents: 100, UsedCents: 0, ResetAt: now.Add(time.Hour), SyncedAt: now}}
	service := NewService(repo, nil, nil, nil, provider.NewRegistry(adapter), nil, memory.NewLockStore())

	succeeded, failed, skipped, err := service.RefreshDashboardQuotas(ctx, accountdomain.ProviderWeb, nil, true, true, nil)
	if err != nil || succeeded != 2 || failed != 0 || skipped != 0 {
		t.Fatalf("web unsynced-only refresh: succeeded=%d failed=%d err=%v", succeeded, failed, err)
	}
	sources := adapter.calls()
	if len(sources) != 2 || (sources[0] != webMissing.ID && sources[1] != webMissing.ID) || (sources[0] != webExpired.ID && sources[1] != webExpired.ID) {
		t.Fatalf("web unsynced-only sources = %v, want only missing/expired web accounts (%d,%d)", sources, webMissing.ID, webExpired.ID)
	}
	beforeRepeat := len(adapter.calls())
	succeeded, failed, skipped, err = service.RefreshDashboardQuotas(ctx, accountdomain.ProviderWeb, nil, true, true, nil)
	if err != nil || succeeded != 0 || failed != 0 || skipped != 0 || len(adapter.calls()) != beforeRepeat {
		t.Fatalf("repeat web unsynced-only refresh: succeeded=%d failed=%d calls=%d err=%v", succeeded, failed, len(adapter.calls()), err)
	}

	consoleMissing := makeAccount(accountdomain.ProviderConsole, "user-console-missing", "console-missing")
	webConsoleMissing := makeAccount(accountdomain.ProviderWeb, "user-console-missing", "web-console-missing")
	for _, id := range []uint64{consoleMissing.ID, webConsoleMissing.ID} {
		if err := repo.ReconcileProviderLinks(ctx, id); err != nil {
			t.Fatal(err)
		}
	}
	succeeded, failed, skipped, err = service.RefreshDashboardQuotas(ctx, accountdomain.ProviderConsole, []uint64{consoleSynced.ID}, false, true, nil)
	if err != nil || succeeded != 0 || failed != 0 || skipped != 0 || len(adapter.calls()) != beforeRepeat {
		t.Fatalf("console synced skip: succeeded=%d failed=%d calls=%d err=%v", succeeded, failed, len(adapter.calls()), err)
	}
	succeeded, failed, skipped, err = service.RefreshDashboardQuotas(ctx, accountdomain.ProviderConsole, []uint64{consoleMissing.ID}, false, true, nil)
	if err != nil || succeeded != 1 || failed != 0 || skipped != 0 {
		t.Fatalf("console unsynced selected refresh: succeeded=%d failed=%d err=%v", succeeded, failed, err)
	}
	consoleSources := adapter.calls()
	if len(consoleSources) != beforeRepeat+1 || consoleSources[len(consoleSources)-1] != webConsoleMissing.ID {
		t.Fatalf("console unsynced source = %v, want linked web %d", consoleSources, webConsoleMissing.ID)
	}
	succeeded, failed, skipped, err = service.RefreshDashboardQuotas(ctx, accountdomain.ProviderConsole, []uint64{consoleMissing.ID}, false, true, nil)
	if err != nil || succeeded != 0 || failed != 0 || skipped != 0 || len(adapter.calls()) != beforeRepeat+1 {
		t.Fatalf("console synced repeat skip: succeeded=%d failed=%d calls=%d err=%v", succeeded, failed, len(adapter.calls()), err)
	}
}

func TestRefreshDashboardQuotasSkipsRemainingAfterEgressBlocked(t *testing.T) {
	ctx := t.Context()
	db, err := relational.OpenSQLite(ctx, filepath.Join(t.TempDir(), "dashboard-quota-egress-blocked.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.InitializeSchema(ctx); err != nil {
		t.Fatal(err)
	}
	repo := relational.NewAccountRepository(db)
	ids := make([]uint64, 0, 80)
	for i := range 80 {
		credential, _, err := repo.UpsertByIdentity(ctx, accountdomain.Credential{
			Provider: accountdomain.ProviderWeb, AuthType: accountdomain.AuthTypeSSO,
			Name: fmt.Sprintf("web-blocked-%d", i), SourceKey: fmt.Sprintf("blocked-%d", i),
			UserID: fmt.Sprintf("blocked-user-%d", i), Email: fmt.Sprintf("blocked-%d@example.test", i),
			EncryptedAccessToken: fmt.Sprintf("synthetic-blocked-%d", i), AuthStatus: accountdomain.AuthStatusActive, Enabled: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, credential.ID)
	}
	adapter := &dashboardQuotaReaderStub{err: provider.ErrEgressBlocked}
	service := NewService(repo, nil, nil, nil, provider.NewRegistry(adapter), nil, memory.NewLockStore())
	succeeded, failed, skipped, err := service.RefreshDashboardQuotas(ctx, accountdomain.ProviderWeb, ids, false, false, nil)
	if err != nil || succeeded != 0 || failed != 0 || skipped != len(ids) {
		t.Fatalf("egress-blocked refresh: succeeded=%d failed=%d skipped=%d err=%v", succeeded, failed, skipped, err)
	}
	calls := adapter.calls()
	if len(calls) == 0 || len(calls) > 25 {
		t.Fatalf("upstream calls after egress block = %d, want 1..25", len(calls))
	}

	adapter.mu.Lock()
	adapter.err = provider.ErrUnauthorized
	adapter.mu.Unlock()
	succeeded, failed, skipped, err = service.RefreshDashboardQuotas(ctx, accountdomain.ProviderWeb, ids[:1], false, false, nil)
	if err != nil || succeeded != 0 || failed != 1 || skipped != 0 {
		t.Fatalf("authorization failure refresh: succeeded=%d failed=%d skipped=%d err=%v", succeeded, failed, skipped, err)
	}
}
