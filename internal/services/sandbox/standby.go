package sandbox

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	v1 "github.com/tmih06/nightshift/api/v1"
)

func (r *Registry) findStandby(ctx context.Context, spec v1.WorkspaceRequest) (Provider, record) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	items, err := r.list(ctx, false)
	if err != nil {
		return nil, record{}
	}
	slices.SortFunc(items, func(a, b record) int { return a.CreatedAt.Compare(b.CreatedAt) })
	var paused record
	var pausedProvider Provider
	for i := range items {
		item := &items[i]
		if !matchesStandby(item, spec) {
			continue
		}
		p, lease, ok := r.observeStandby(ctx, item, spec)
		if !ok {
			continue
		}
		item.observe(lease)
		if lease.Lease.State == stateReady {
			return p, *item
		}
		if pausedProvider == nil {
			pausedProvider, paused = p, *item
		}
	}
	return pausedProvider, paused
}

func matchesStandby(item *record, spec v1.WorkspaceRequest) bool {
	standby := item.Spec
	return standby.Standby && standby.Size == spec.Size && standby.Repo == spec.Repo &&
		standby.Ref == spec.Ref && standby.Agent == spec.Agent && standby.Model == spec.Model &&
		standby.AIAccountID == spec.AIAccountID &&
		(spec.SandboxAccountID == "" || spec.SandboxAccountID == item.Instance.Lease.AccountID)
}

func (r *Registry) observeStandby(ctx context.Context, item *record, spec v1.WorkspaceRequest) (Provider, Instance, bool) {
	probe, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	lease := item.Instance.Lease
	p, err := r.providerForLease(probe, lease)
	if err != nil {
		return nil, Instance{}, false
	}
	observed, err := p.Inspect(probe, lease)
	if err != nil || !eligibleStandby(lease, observed.Lease) {
		return nil, Instance{}, false
	}
	return p, observed, lease.AccountID == r.account || r.remoteStandbyEligible(probe, p, observed.Lease, spec)
}

func eligibleStandby(expected, observed Lease) bool {
	return expected.ExternalID != "" && expected.ExternalID == observed.ExternalID &&
		expected.AccountID == observed.AccountID && expected.Provider == observed.Provider &&
		(observed.State == stateReady || observed.State == stateStopped) &&
		(observed.ExpiresAt == nil || observed.ExpiresAt.After(time.Now()))
}

func (r *Registry) remoteStandbyEligible(ctx context.Context, p Provider, lease Lease, spec v1.WorkspaceRequest) bool {
	if !r.remoteConfigured() || r.accounts == nil {
		return false
	}
	accounts, err := r.accounts(ctx)
	if err != nil {
		return false
	}
	for i := range accounts {
		if accounts[i].ID == lease.AccountID {
			return r.remoteEligibility(ctx, p, &accounts[i], spec, lease.State) == ""
		}
	}
	return false
}

func (r *Registry) assignStandby(ctx context.Context, p Provider, item record, spec v1.WorkspaceRequest) (v1.Workspace, error) {
	item.Spec, item.CreatedAt = spec, time.Now().UTC()
	lease := &item.Instance.Lease
	prefix := "Auto"
	if spec.SandboxAccountID != "" {
		prefix = "Explicit account"
	}
	if lease.State == stateReady {
		lease.Decision = prefix + ": reused running Nightshift standby"
		return r.save(ctx, item)
	}
	lease.Decision = prefix + ": reused paused Nightshift standby"
	item.Intent = &Provision{AccountID: lease.AccountID, IdempotencyKey: lease.ExternalID, Spec: spec, Reuse: true}
	if err := saveRecord(ctx, r.db, item); err != nil {
		return v1.Workspace{}, err
	}
	return r.startStandby(ctx, p, item)
}

func (r *Registry) startStandby(ctx context.Context, p Provider, item record) (v1.Workspace, error) {
	instance, err := p.Start(ctx, item.Instance.Lease)
	if err != nil {
		return v1.Workspace{}, fmt.Errorf("start reserved standby sandbox: %w", err)
	}
	if instance.Lease.ExternalID != item.Instance.Lease.ExternalID {
		return v1.Workspace{}, errors.New("provider changed the reserved standby sandbox ID")
	}
	return r.finishCreate(ctx, item, instance)
}
