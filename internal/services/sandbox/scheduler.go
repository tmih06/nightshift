package sandbox

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	v1 "github.com/tmih06/nightshift/api/v1"
)

const (
	costFree          = "free"
	costPaid          = "paid"
	localWarmCapacity = "Kubernetes warm pool"
	meterCount        = "count"
)

func (r *Registry) schedule(ctx context.Context, spec v1.WorkspaceRequest) (provider Provider, account, decision string, err error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if spec.SandboxAccountID == r.account {
		return r.p, r.account, "Explicit account: " + r.localCapacity(ctx, spec), nil
	}
	if spec.SandboxAccountID != "" {
		p, reason, err := r.scheduleExplicit(ctx, spec)
		return p, spec.SandboxAccountID, reason, err
	}
	local := r.localCapacity(ctx, spec)
	if local == localWarmCapacity {
		return r.p, r.account, "Auto: ready " + local, nil
	}
	if p, account := r.freeRemote(ctx, spec); p != nil {
		return p, account, "Auto: verified free cold capacity", nil
	}
	return r.p, r.account, "Auto: " + local, nil
}

func (r *Registry) localCapacity(ctx context.Context, spec v1.WorkspaceRequest) string {
	if p, ok := r.p.(WarmCapacity); ok {
		probe, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		if warm, err := p.HasWarmCapacity(probe, spec); err == nil && warm {
			return localWarmCapacity
		}
	}
	return "Kubernetes cold capacity"
}

func (r *Registry) scheduleExplicit(ctx context.Context, spec v1.WorkspaceRequest) (Provider, string, error) {
	p, err := r.providerFor(ctx, spec.SandboxAccountID)
	if err != nil || r.accounts == nil {
		return p, "Explicit account", err
	}
	if !r.remoteEnabled {
		return nil, "", fmt.Errorf("%w: remote workspace runtime is not configured", v1.ErrSandboxCapacity)
	}
	accounts, err := r.accounts(ctx)
	if err != nil {
		return nil, "", fmt.Errorf("load scheduler accounts: %w", err)
	}
	for i := range accounts {
		account := &accounts[i]
		if account.ID != spec.SandboxAccountID {
			continue
		}
		reason := r.remoteEligibility(ctx, p, account, spec, "")
		if reason != "" {
			return nil, "", fmt.Errorf("%w: %s", v1.ErrSandboxCapacity, reason)
		}
		return p, "Explicit account: remote cold capacity", nil
	}
	return nil, "", v1.ErrSandboxAccountNotFound
}

func (r *Registry) freeRemote(ctx context.Context, spec v1.WorkspaceRequest) (provider Provider, id string) {
	if r.accounts == nil || !r.remoteEnabled {
		return nil, ""
	}
	accounts, err := r.accounts(ctx)
	if err != nil {
		return nil, ""
	}
	for i := range accounts {
		account := &accounts[i]
		if account.ID == r.account || ctx.Err() != nil {
			continue
		}
		probe, cancel := context.WithTimeout(ctx, 3*time.Second)
		p, err := r.providerFor(probe, account.ID)
		eligible := err == nil && r.remoteEligibility(probe, p, account, spec, "") == ""
		cancel()
		if eligible {
			return p, account.ID
		}
	}
	return nil, ""
}

func (r *Registry) remoteEligibility(ctx context.Context, p Provider, account *v1.SandboxAccount, spec v1.WorkspaceRequest, reuse string) string {
	if account.Provider != p.Kind() || !repositoryName.MatchString(spec.Repo) || spec.Size != "Small" {
		return "provider cannot guarantee the requested repository and size"
	}
	if start, ok := p.(interface{ CanStart(string) bool }); reuse != stateReady && ok && !start.CanStart(account.ID) {
		return "provider has no remaining start budget"
	}
	usage, err := p.Usage(ctx, account.ID)
	if err != nil || !usage.Available {
		return "provider capacity could not be verified"
	}
	usage.Meters = allocationMeters(p.Kind(), reuse, usage.Meters)
	if problem := budgetProblem(usage, account.Policy, spec.SandboxAccountID != ""); problem != "" {
		return problem
	}
	if account.Policy.MaxConcurrent > 0 && !r.belowConcurrency(ctx, account, usage, reuse == stateReady) {
		return "account concurrency budget is exhausted or unavailable"
	}
	return ""
}

func allocationMeters(kind, reuse string, meters []v1.SandboxMeter) []v1.SandboxMeter {
	if kind != InstaBoxKind {
		return meters
	}
	return slices.DeleteFunc(slices.Clone(meters), func(m v1.SandboxMeter) bool {
		return m.Name == "snapshots" || (reuse != "" && (m.Name == "sandboxes" || m.Name == "storage")) ||
			(reuse == stateReady && strings.HasPrefix(m.Name, "starts/"))
	})
}

func budgetProblem(usage v1.SandboxAccountUsage, policy v1.SandboxAccountPolicy, explicit bool) string {
	if usage.Cost != costFree && (!explicit || !policy.PaidFallback) {
		return "free capacity is not verified and paid fallback is not allowed for this selection"
	}
	if policy.MonthlyBudgetUSD != nil && usage.Cost != costFree &&
		(usage.MonthlyCostUSD == nil || *usage.MonthlyCostUSD >= *policy.MonthlyBudgetUSD) {
		return "account monthly budget is exhausted or unavailable"
	}
	for _, meter := range usage.Meters {
		if meter.Limit != nil && meter.Used >= *meter.Limit {
			return "provider capacity exhausted: " + meter.Name
		}
	}
	return ""
}

func (r *Registry) belowConcurrency(ctx context.Context, account *v1.SandboxAccount, usage v1.SandboxAccountUsage, alreadyActive bool) bool {
	if usage.Active == nil {
		return false
	}
	pending, err := r.list(ctx, true)
	if err != nil {
		return false
	}
	count := *usage.Active
	if !alreadyActive {
		count++
	}
	for i := range pending {
		if pending[i].Instance.Lease.AccountID == account.ID {
			count++
		}
	}
	return count <= account.Policy.MaxConcurrent
}
