package console

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/chenyme/grok2api/backend/internal/domain/account"
	egressdomain "github.com/chenyme/grok2api/backend/internal/domain/egress"
	infraegress "github.com/chenyme/grok2api/backend/internal/infra/egress"
	"github.com/chenyme/grok2api/backend/internal/infra/provider"
)

const (
	workosPlanInfoPath           = "/dashboard/api/dashboard/get-plan-info"
	workosStripePath             = "/dashboard/api/auth/stripe"
	workosCurrentPeriodUsagePath = "/dashboard/api/dashboard/get-current-period-usage"
	workosTeamSpendPath          = "/dashboard/api/dashboard/get-team-spend"
)

func (a *Adapter) ReadDashboardQuota(ctx context.Context, credential account.Credential) (account.DashboardQuota, error) {
	if credential.AuthType != account.AuthTypeSSO || (credential.Provider != account.ProviderWeb && credential.Provider != account.ProviderConsole) {
		return account.DashboardQuota{}, provider.ErrDashboardQuotaUnavailable
	}
	sso, err := a.cipher.Decrypt(credential.EncryptedAccessToken)
	if err != nil || strings.TrimSpace(sso) == "" {
		return account.DashboardQuota{}, provider.ErrDashboardQuotaUnavailable
	}
	ctx, cancel := context.WithTimeout(ctx, consoleQuotaTimeout)
	defer cancel()
	scope := egressdomain.ScopeWeb
	if credential.Provider == account.ProviderConsole {
		scope = egressdomain.ScopeConsole
	}
	lease, err := a.egress.AcquireCredential(ctx, scope, credential)
	if err != nil {
		return account.DashboardQuota{}, err
	}
	defer lease.Release()
	if remaining := a.breaker.blocked(lease.NodeID); remaining > 0 {
		return account.DashboardQuota{}, &egressBlockedError{retryAfter: remaining}
	}

	session, cached := a.decodeWorkOSSession(credential)
	if cached {
		quota, err := a.readDashboardQuotaWithSession(ctx, sso, session, lease)
		if !errors.Is(err, provider.ErrUnauthorized) {
			return quota, a.dashboardQuotaError(lease, err)
		}
	}
	session, err = a.loginWorkOS(ctx, sso, lease)
	if err != nil {
		return account.DashboardQuota{}, a.dashboardQuotaError(lease, err)
	}
	quota, err := a.readDashboardQuotaWithSession(ctx, sso, session, lease)
	if err == nil && credential.Provider == account.ProviderConsole {
		a.saveWorkOSSession(ctx, credential.ID, session)
	}
	return quota, a.dashboardQuotaError(lease, err)
}

func (a *Adapter) dashboardQuotaError(lease *infraegress.Lease, err error) error {
	if errors.Is(err, errCloudflareRejected) {
		delay, _ := a.breaker.trip(lease.NodeID)
		return &egressBlockedError{retryAfter: delay}
	}
	if err == nil {
		a.breaker.reset(lease.NodeID)
	}
	return err
}

func (a *Adapter) readDashboardQuotaWithSession(ctx context.Context, sso string, session workosSession, lease *infraegress.Lease) (account.DashboardQuota, error) {
	now := time.Now().UTC()
	planData, err := a.readDashboardQuotaJSON(ctx, http.MethodPost, workosPlanInfoPath, strings.NewReader("{}"), sso, session, lease)
	if err != nil {
		return account.DashboardQuota{}, err
	}
	plan, err := parseDashboardPlanInfo(planData)
	if err != nil {
		return account.DashboardQuota{}, err
	}
	if plan.IsMerged != nil && *plan.IsMerged && plan.Period == "INCLUDED_USAGE_PERIOD_WEEKLY" {
		usageData, err := a.readDashboardQuotaJSON(ctx, http.MethodGet, workosUsagePath, nil, sso, session, lease)
		if err != nil {
			return account.DashboardQuota{}, err
		}
		return parseDashboardQuota(usageData, plan.Name, now)
	}
	// An explicitly unmerged personal plan is the pre-unification state.
	if plan.IsMerged != nil && !*plan.IsMerged && plan.Period == "INCLUDED_USAGE_PERIOD_WEEKLY" {
		return account.DashboardQuota{}, provider.ErrDashboardQuotaUnavailable
	}
	// Console team accounts merged with Cursor expose the team pool instead of
	// the personal weeklyIncludedUsage payload.
	return a.readTeamDashboardQuota(ctx, plan, sso, session, lease, now)
}

// readTeamDashboardQuota reads the merged-seat team pool. Team accounts keep
// their plan name in get-plan-info, while fetchTeamConsoleUsage reads the team
// id, included pool, and weekly reset from the team endpoints.
func (a *Adapter) readTeamDashboardQuota(ctx context.Context, plan dashboardPlanInfo, sso string, session workosSession, lease *infraegress.Lease, now time.Time) (account.DashboardQuota, error) {
	usage, err := a.fetchTeamConsoleUsage(ctx, sso, session, lease, now)
	if err != nil {
		return account.DashboardQuota{}, err
	}
	var reset time.Time
	if usage.ResetsAt != nil {
		reset = *usage.ResetsAt
	} else if value, ok := jsonTimestamp(plan.IncludedUsageResetsAt); ok {
		reset = value
	}
	if reset.IsZero() || !reset.After(now) {
		return account.DashboardQuota{}, provider.ErrDashboardQuotaUnavailable
	}
	return account.DashboardQuota{PlanName: plan.Name, BudgetCents: usage.BudgetCents, UsedCents: usage.UsedCents, ResetAt: reset, SyncedAt: now}, nil
}

// fetchTeamConsoleUsage reads the merged-seat team pool shared by Console
// inference quota sync and Dashboard quota snapshots. Team accounts store the
// numeric team id + merge state in auth/stripe, the included pool in
// get-current-period-usage, and the weekly included reset in
// get-team-spend.includedUsageResetsAt.
func (a *Adapter) fetchTeamConsoleUsage(ctx context.Context, sso string, session workosSession, lease *infraegress.Lease, now time.Time) (consoleUsageStatus, error) {
	stripeData, err := a.readDashboardQuotaJSON(ctx, http.MethodGet, workosStripePath, nil, sso, session, lease)
	if err != nil {
		return consoleUsageStatus{}, err
	}
	var stripe struct {
		IsTeamMember bool            `json:"isTeamMember"`
		TeamID       json.RawMessage `json:"teamId"`
		PlanAccess   *struct {
			Target   string `json:"target"`
			IsMerged bool   `json:"isMerged"`
		} `json:"planAccess"`
	}
	if json.Unmarshal(stripeData, &stripe) != nil || stripe.PlanAccess == nil || !stripe.PlanAccess.IsMerged {
		return consoleUsageStatus{}, provider.ErrDashboardQuotaUnavailable
	}
	teamID, ok := jsonInteger(stripe.TeamID)
	if !ok || teamID <= 0 || (!stripe.IsTeamMember && stripe.PlanAccess.Target != "team") {
		return consoleUsageStatus{}, provider.ErrDashboardQuotaUnavailable
	}

	periodBody, err := json.Marshal(struct {
		TeamID             int64 `json:"teamId"`
		IncludePooledUsage bool  `json:"includePooledUsage"`
	}{TeamID: teamID, IncludePooledUsage: true})
	if err != nil {
		return consoleUsageStatus{}, provider.ErrDashboardQuotaUnavailable
	}
	periodData, err := a.readDashboardQuotaJSON(ctx, http.MethodPost, workosCurrentPeriodUsagePath, bytes.NewReader(periodBody), sso, session, lease)
	if err != nil {
		return consoleUsageStatus{}, err
	}
	var period struct {
		BillingCycleEnd json.RawMessage            `json:"billingCycleEnd"`
		PlanUsage       map[string]json.RawMessage `json:"planUsage"`
	}
	if json.Unmarshal(periodData, &period) != nil || period.PlanUsage == nil {
		return consoleUsageStatus{}, provider.ErrDashboardQuotaUnavailable
	}
	budget, budgetOK, budgetOverflow := jsonCents(period.PlanUsage["limit"])
	if !budgetOK || budgetOverflow || budget < 0 {
		return consoleUsageStatus{}, provider.ErrDashboardQuotaUnavailable
	}
	used := 0
	if raw, exists := period.PlanUsage["includedSpend"]; exists && rawPresent(raw) {
		value, valueOK, overflow := jsonCents(raw)
		if !valueOK || overflow || value < 0 {
			return consoleUsageStatus{}, provider.ErrDashboardQuotaUnavailable
		}
		used = value
	} else if raw, exists := period.PlanUsage["remaining"]; exists && rawPresent(raw) {
		remaining, remainingOK, overflow := jsonCents(raw)
		if !remainingOK || overflow || remaining < 0 {
			return consoleUsageStatus{}, provider.ErrDashboardQuotaUnavailable
		}
		if remaining < budget {
			used = budget - remaining
		}
	}

	// The team spend response carries the actual weekly included-pool reset.
	// Fall back to the billing-cycle end only when that optional read is
	// unavailable for a non-auth reason.
	var resetsAt *time.Time
	spendBody, _ := json.Marshal(struct {
		TeamID        int64  `json:"teamId"`
		Page          int    `json:"page"`
		PageSize      int    `json:"pageSize"`
		SortBy        string `json:"sortBy"`
		SortDirection string `json:"sortDirection"`
	}{TeamID: teamID, Page: 1, PageSize: 20, SortBy: "email", SortDirection: "asc"})
	spendData, spendErr := a.readDashboardQuotaJSON(ctx, http.MethodPost, workosTeamSpendPath, bytes.NewReader(spendBody), sso, session, lease)
	if spendErr != nil {
		if errors.Is(spendErr, provider.ErrUnauthorized) || errors.Is(spendErr, errCloudflareRejected) {
			return consoleUsageStatus{}, spendErr
		}
	} else {
		var spend struct {
			IncludedUsageResetsAt json.RawMessage `json:"includedUsageResetsAt"`
		}
		if json.Unmarshal(spendData, &spend) == nil {
			if value, ok := jsonTimestamp(spend.IncludedUsageResetsAt); ok {
				resetsAt = &value
			}
		}
	}
	if resetsAt == nil {
		if value, ok := jsonTimestamp(period.BillingCycleEnd); ok {
			resetsAt = &value
		}
	}
	return consoleUsageStatus{BudgetCents: budget, UsedCents: used, ResetsAt: resetsAt}, nil
}

func rawPresent(raw json.RawMessage) bool {
	trimmed := strings.TrimSpace(string(raw))
	return trimmed != "" && trimmed != "null"
}

func (a *Adapter) readDashboardQuotaJSON(ctx context.Context, method, path string, payload io.Reader, sso string, session workosSession, lease *infraegress.Lease) ([]byte, error) {
	status, data, err := a.requestDashboardJSON(ctx, method, path, payload, sso, session, lease)
	if err != nil {
		return nil, err
	}
	switch {
	case status >= 200 && status < 300:
		return data, nil
	case status == http.StatusUnauthorized:
		return nil, provider.ErrUnauthorized
	case status == http.StatusForbidden && cloudflareRejection(data) != "":
		return nil, errCloudflareRejected
	default:
		return nil, fmt.Errorf("Dashboard %s 接口返回 %d", method, status)
	}
}

type dashboardPlanInfo struct {
	Name                  string
	Period                string
	IsMerged              *bool
	IncludedUsageResetsAt json.RawMessage
}

func parseDashboardPlanInfo(data []byte) (dashboardPlanInfo, error) {
	var payload struct {
		IsMerged *bool `json:"isMerged"`
		PlanInfo *struct {
			Name                  string          `json:"planName"`
			Period                string          `json:"includedUsagePeriod"`
			IncludedUsageResetsAt json.RawMessage `json:"includedUsageResetsAt"`
		} `json:"planInfo"`
	}
	if json.Unmarshal(data, &payload) != nil || payload.PlanInfo == nil {
		return dashboardPlanInfo{}, provider.ErrDashboardQuotaUnavailable
	}
	name := strings.TrimSpace(payload.PlanInfo.Name)
	if name == "" || len(name) > 96 {
		return dashboardPlanInfo{}, provider.ErrDashboardQuotaUnavailable
	}
	return dashboardPlanInfo{
		Name:                  name,
		Period:                strings.TrimSpace(payload.PlanInfo.Period),
		IsMerged:              payload.IsMerged,
		IncludedUsageResetsAt: payload.PlanInfo.IncludedUsageResetsAt,
	}, nil
}

func parseDashboardQuota(data []byte, planName string, now time.Time) (account.DashboardQuota, error) {
	var payload struct {
		Availability string                     `json:"availability"`
		Weekly       map[string]json.RawMessage `json:"weeklyIncludedUsage"`
	}
	if json.Unmarshal(data, &payload) != nil || (payload.Availability != "" && payload.Availability != "available") {
		return account.DashboardQuota{}, provider.ErrDashboardQuotaUnavailable
	}
	budget, budgetOK, budgetOverflow := jsonCents(payload.Weekly["budgetCents"])
	used, usedOK, usedOverflow := jsonCents(payload.Weekly["usedCents"])
	reset, resetOK := jsonTimestamp(payload.Weekly["resetsAt"])
	if !budgetOK || budgetOverflow || budget < 0 || !usedOK || usedOverflow || used < 0 || !resetOK || !reset.After(now) {
		return account.DashboardQuota{}, provider.ErrDashboardQuotaUnavailable
	}
	return account.DashboardQuota{PlanName: planName, BudgetCents: budget, UsedCents: used, ResetAt: reset, SyncedAt: now}, nil
}

var _ provider.DashboardQuotaAdapter = (*Adapter)(nil)
