package sandbox

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	v1 "github.com/tmih06/nightshift/api/v1"
)

const (
	costFree          = "free"
	costPaid          = "paid"
	localWarmCapacity = "Kubernetes warm pool"
	meterCount        = "count"
	startsExhausted   = "provider has no remaining start budget"
	quotaExhausted    = "provider capacity exhausted: "
	concurrencyFull   = "account concurrency budget is exhausted or unavailable"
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
	p, account, skipped, exhausted := r.freeRemote(ctx, spec)
	if p != nil {
		return p, account, autoDecision("verified free cold capacity", skipped), nil
	}
	if exhausted {
		return nil, "", "", fmt.Errorf("%w: no remote capacity (%s); select Local Kubernetes or an eligible account explicitly", v1.ErrSandboxCapacity, strings.Join(skipped, "; "))
	}
	return r.p, r.account, autoDecision(local, skipped), nil
}

func autoDecision(reason string, skipped []string) string {
	decision := "Auto: " + reason
	if len(skipped) > 0 {
		decision += "; skipped " + strings.Join(skipped, "; ")
	}
	return decision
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
	if !r.remoteConfigured() {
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

func (r *Registry) freeRemote(ctx context.Context, spec v1.WorkspaceRequest) (provider Provider, id string, skipped []string, exhausted bool) {
	if r.accounts == nil || !r.remoteConfigured() {
		return nil, "", nil, false
	}
	accounts, err := r.accounts(ctx)
	if err != nil {
		return nil, "", nil, false
	}
	for i, result := range r.probeRemotes(ctx, accounts, spec) {
		if result.reason == "" {
			if result.provider != nil {
				return result.provider, accounts[i].ID, skipped, exhausted
			}
			continue
		}
		name := accounts[i].Name
		if name == "" {
			name = accounts[i].ID
		}
		reason := result.reason
		skipped = append(skipped, name+" ("+reason+")")
		exhausted = exhausted || reason == startsExhausted || reason == concurrencyFull || strings.HasPrefix(reason, quotaExhausted)
	}
	return nil, "", skipped, exhausted
}

type remoteProbe struct {
	provider Provider
	reason   string
}

func (r *Registry) probeRemotes(ctx context.Context, accounts []v1.SandboxAccount, spec v1.WorkspaceRequest) []remoteProbe {
	results := make([]remoteProbe, len(accounts))
	var probes sync.WaitGroup
	for i := range accounts {
		account := &accounts[i]
		if account.ID == r.account {
			continue
		}
		probes.Go(func() {
			results[i] = r.probeRemote(ctx, account, spec)
		})
	}
	probes.Wait()
	return results
}

func (r *Registry) probeRemote(ctx context.Context, account *v1.SandboxAccount, spec v1.WorkspaceRequest) remoteProbe {
	probe, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	p, err := r.providerFor(probe, account.ID)
	if err != nil {
		return remoteProbe{reason: "provider account could not be loaded"}
	}
	return remoteProbe{provider: p, reason: r.remoteEligibility(probe, p, account, spec, "")}
}

func (r *Registry) remoteEligibility(ctx context.Context, p Provider, account *v1.SandboxAccount, spec v1.WorkspaceRequest, reuse string) string {
	if account.Provider != p.Kind() || !repositoryName.MatchString(spec.Repo) || spec.Size != "Small" {
		return "provider cannot guarantee the requested repository and size"
	}
	if start, ok := p.(interface{ CanStart(string) bool }); reuse != stateReady && ok && !start.CanStart(account.ID) {
		return startsExhausted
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
		return concurrencyFull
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
			return quotaExhausted + meter.Name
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
