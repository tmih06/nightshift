package sandbox

import (
	"context"
	"errors"
	"fmt"
	"time"

	v1 "github.com/tmih06/nightshift/api/v1"
)

const unresolvedStatus = "create_unresolved"

func (r *Registry) provision(ctx context.Context, item record, create func(context.Context, Provision) (Instance, error)) (v1.Workspace, error) {
	instance, err := create(ctx, *item.Intent)
	if item.Instance.Lease.AccountID != r.account && err != nil && !errors.Is(err, v1.ErrInvalidWorkspace) {
		item.Instance.Lease.State = unresolvedStatus
		return item.view(), nil
	}
	if errors.Is(err, v1.ErrInvalidWorkspace) {
		if _, removeErr := r.db.ExecContext(ctx, "DELETE FROM workspace_registry WHERE id = ?", item.ID); removeErr != nil {
			return v1.Workspace{}, fmt.Errorf("discard rejected workspace intent: %w", removeErr)
		}
		return v1.Workspace{}, fmt.Errorf("provider rejected workspace: %w", err)
	}
	if err != nil {
		return v1.Workspace{}, fmt.Errorf("provision workspace sandbox: %w", err)
	}
	return r.finishCreate(ctx, item, instance)
}

func (r *Registry) finishCreate(ctx context.Context, item record, instance Instance) (v1.Workspace, error) {
	lease := instance.Lease
	if lease.Provider != item.Instance.Lease.Provider || lease.AccountID != item.Intent.AccountID || lease.ExternalID == "" {
		return v1.Workspace{}, errors.New("provider returned a lease that does not match the workspace intent")
	}
	item.observe(instance)
	item.Intent = nil
	return r.save(ctx, item)
}

// Reconcile adopts allocations from unfinished creates using their original
// keys. Call it before the registry starts accepting requests.
func (r *Registry) Reconcile(ctx context.Context) error {
	pending, err := r.list(ctx, true)
	if err != nil {
		return err
	}
	var result error
	for i := range pending {
		attempt, cancel := context.WithTimeout(ctx, time.Minute)
		err := r.reconcileOne(attempt, pending[i])
		cancel()
		if err != nil {
			result = errors.Join(result, fmt.Errorf("reconcile workspace %s: %w", pending[i].ID, err))
		}
	}
	return result
}

func (r *Registry) reconcileOne(ctx context.Context, item record) error {
	p, err := r.providerForLease(ctx, item.Instance.Lease)
	if err != nil {
		return err
	}
	if item.Intent.Reuse {
		_, err := r.startStandby(ctx, p, item)
		return err
	}
	create := p.Create
	if recovery, ok := p.(CreateRecovery); ok {
		create = recovery.RecoverCreate
		if p.Kind() == InstaBoxKind && time.Since(item.CreatedAt) < 7*24*time.Hour {
			create = p.Create
		}
	}
	_, err = r.provision(ctx, item, create)
	return err
}

func (r *Registry) ResolveWorkspace(ctx context.Context, id string, resolution v1.WorkspaceResolution) (v1.Workspace, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	r.mu.Lock()
	defer r.mu.Unlock()
	item, err := r.getRecord(ctx, id)
	if err != nil {
		return v1.Workspace{}, err
	}
	if item.Intent == nil || item.Intent.Reuse || item.Intent.AccountID == r.account {
		return v1.Workspace{}, v1.ErrInvalidWorkspace
	}
	switch resolution.Action {
	case "abandon":
		if resolution.ExternalID != "" {
			return v1.Workspace{}, v1.ErrInvalidWorkspace
		}
		if _, err := r.db.ExecContext(ctx, "DELETE FROM workspace_registry WHERE id = ?", id); err != nil {
			return v1.Workspace{}, fmt.Errorf("abandon unresolved workspace: %w", err)
		}
		item.Instance.Lease.State = "abandoned"
		return item.view(), nil
	case "adopt":
		return r.adoptWorkspace(ctx, item, resolution.ExternalID)
	default:
		return v1.Workspace{}, v1.ErrInvalidWorkspace
	}
}

func (r *Registry) adoptWorkspace(ctx context.Context, item record, externalID string) (v1.Workspace, error) {
	p, err := r.providerForLease(ctx, item.Instance.Lease)
	if err != nil {
		return v1.Workspace{}, err
	}
	recovery, ok := p.(CreateRecovery)
	if !ok || externalID == "" {
		return v1.Workspace{}, v1.ErrInvalidWorkspace
	}
	items, err := r.list(ctx, false)
	if err != nil {
		return v1.Workspace{}, err
	}
	for i := range items {
		lease := items[i].Instance.Lease
		if lease.ExternalID == externalID && lease.AccountID == item.Intent.AccountID {
			return v1.Workspace{}, v1.ErrInvalidWorkspace
		}
	}
	instance, err := recovery.AdoptCreate(ctx, *item.Intent, externalID)
	if err != nil {
		return v1.Workspace{}, fmt.Errorf("adopt provider allocation: %w", err)
	}
	return r.finishCreate(ctx, item, instance)
}
