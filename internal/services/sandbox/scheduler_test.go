package sandbox

import (
	"context"
	"errors"
	"strings"
	"testing"

	v1 "github.com/tmih06/nightshift/api/v1"
)

type schedulerProvider struct {
	*fakeProvider
	usage v1.SandboxAccountUsage
	warm  bool
	start bool
}

func (p *schedulerProvider) Usage(context.Context, string) (v1.SandboxAccountUsage, error) {
	return p.usage, nil
}

func (p *schedulerProvider) HasWarmCapacity(context.Context, v1.WorkspaceRequest) (bool, error) {
	return p.warm, nil
}

func (p *schedulerProvider) CanStart(string) bool { return p.start }

func TestSchedulerSelectsFreeCapacityAndPreservesDecision(t *testing.T) {
	ctx := t.Context()
	local := &schedulerProvider{fakeProvider: &fakeProvider{instances: make(map[string]Instance)}, warm: true}
	remote := &schedulerProvider{fakeProvider: &fakeProvider{instances: make(map[string]Instance)}, start: true,
		usage: v1.SandboxAccountUsage{Available: true, Cost: costFree}}
	r, err := Open(":memory:", local, "local", nil, nil)
	if err != nil {
		t.Errorf("open registry: %v", err)
		return
	}
	t.Cleanup(func() {
		if err := r.Close(); err != nil {
			t.Errorf("close registry: %v", err)
		}
	})
	r.SetProviderResolver(func(context.Context, string) (Provider, error) { return remote, nil })
	r.SetSchedulingAccounts(func(context.Context) ([]v1.SandboxAccount, error) {
		return []v1.SandboxAccount{{ID: "remote", Provider: remote.Kind()}}, nil
	}, true)
	spec := v1.WorkspaceRequest{Name: "scheduled", Repo: "owner/repo", Size: "Small"}
	created, err := r.CreateWorkspace(ctx, spec)
	if err != nil || created.SandboxAccountID != "local" || !strings.Contains(created.SandboxDecision, "warm pool") {
		t.Errorf("warm selection: %+v, %v", created, err)
	}
	local.warm = false
	created, err = r.CreateWorkspace(ctx, spec)
	if err != nil || created.SandboxAccountID != "remote" || !strings.Contains(created.SandboxDecision, "verified free") {
		t.Errorf("free selection: %+v, %v", created, err)
	}
	stopped, err := r.StopWorkspace(ctx, created.ID)
	if err != nil || stopped.SandboxDecision != created.SandboxDecision {
		t.Errorf("decision after stop: %+v, %v", stopped, err)
	}
	listed, err := r.Workspace(ctx, created.ID)
	if err != nil || listed.SandboxDecision != created.SandboxDecision {
		t.Errorf("decision after inspection: %+v, %v", listed, err)
	}
	spec.SandboxAccountID = "local"
	created, err = r.CreateWorkspace(ctx, spec)
	if err != nil || created.SandboxAccountID != "local" || !strings.Contains(created.SandboxDecision, "Explicit") {
		t.Errorf("explicit Kubernetes selection: %+v, %v", created, err)
	}
}

func TestSchedulerDoesNotSpendOnUnknownOrExhaustedAccounts(t *testing.T) {
	ctx := t.Context()
	local := &fakeProvider{instances: make(map[string]Instance)}
	remote := &schedulerProvider{fakeProvider: &fakeProvider{instances: make(map[string]Instance)}, start: true,
		usage: v1.SandboxAccountUsage{Available: true}}
	r := testRegistry(t, ":memory:", local, nil)
	t.Cleanup(func() {
		if err := r.Close(); err != nil {
			t.Errorf("close registry: %v", err)
		}
	})
	r.SetProviderResolver(func(context.Context, string) (Provider, error) { return remote, nil })
	policy := v1.SandboxAccountPolicy{}
	r.SetSchedulingAccounts(func(context.Context) ([]v1.SandboxAccount, error) {
		return []v1.SandboxAccount{{ID: "remote", Provider: remote.Kind(), Policy: policy}}, nil
	}, true)
	spec := v1.WorkspaceRequest{Name: "scheduled", Repo: "owner/repo", Size: "Small"}
	_, id, _, err := r.schedule(ctx, spec)
	if err != nil || id != r.account {
		t.Errorf("Auto used unknown-cost capacity: %q, %v", id, err)
	}
	spec.SandboxAccountID = "remote"
	for _, tc := range []struct {
		name      string
		optIn     bool
		start     bool
		exhausted bool
		wantError bool
	}{
		{name: "no opt-in", start: true, wantError: true},
		{name: "opted in", optIn: true, start: true},
		{name: "provider quota", optIn: true, start: true, exhausted: true, wantError: true},
		{name: "start cap", optIn: true, wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			policy.PaidFallback = tc.optIn
			remote.start = tc.start
			remote.usage.Meters = nil
			if tc.exhausted {
				limit := 1.0
				remote.usage.Meters = []v1.SandboxMeter{{Name: "machines", Used: 1, Limit: &limit}}
			}
			_, _, _, err := r.schedule(ctx, spec)
			if (err != nil) != tc.wantError || (err != nil && !errors.Is(err, v1.ErrSandboxCapacity)) {
				t.Errorf("selection error: %v, want error %t", err, tc.wantError)
			}
		})
	}
}

func TestSchedulerEnforcesRemoteAccountBudgets(t *testing.T) {
	ctx := t.Context()
	local := &fakeProvider{instances: make(map[string]Instance)}
	r := testRegistry(t, ":memory:", local, nil)
	t.Cleanup(func() {
		if err := r.Close(); err != nil {
			t.Errorf("close registry: %v", err)
		}
	})
	monthly := 5.0
	account := v1.SandboxAccount{ID: "remote", Policy: v1.SandboxAccountPolicy{
		PaidFallback: true, MaxConcurrent: 1, MonthlyBudgetUSD: &monthly,
	}}
	active := 0
	spend := 0.0
	remote := &schedulerProvider{fakeProvider: &fakeProvider{}, start: true,
		usage: v1.SandboxAccountUsage{Available: true, Cost: costPaid, Active: &active, MonthlyCostUSD: &spend}}
	account.Provider = remote.Kind()
	r.SetProviderResolver(func(context.Context, string) (Provider, error) { return remote, nil })
	r.SetSchedulingAccounts(func(context.Context) ([]v1.SandboxAccount, error) {
		return []v1.SandboxAccount{account}, nil
	}, true)
	spec := v1.WorkspaceRequest{Repo: "owner/repo", Size: "Small", SandboxAccountID: account.ID}
	if _, _, _, err := r.schedule(ctx, spec); err != nil {
		t.Errorf("unspent account at zero concurrency: %v", err)
	}
	spend = monthly
	if _, _, _, err := r.schedule(ctx, spec); !errors.Is(err, v1.ErrSandboxCapacity) {
		t.Errorf("spent monthly budget: %v", err)
	}
	spend = 0
	active = 1
	if _, _, _, err := r.schedule(ctx, spec); !errors.Is(err, v1.ErrSandboxCapacity) {
		t.Errorf("occupied concurrency: %v", err)
	}
}
