package sandbox

import (
	"context"
	"errors"
	"fmt"
	"time"

	v1 "github.com/tmih06/nightshift/api/v1"
)

func (r *Registry) provision(ctx context.Context, item record) (v1.Workspace, error) {
	if item.Instance.Lease.Provider != r.p.Kind() || item.Intent.AccountID != r.account {
		return v1.Workspace{}, errors.New("workspace intent provider account unavailable")
	}
	instance, err := r.p.Create(ctx, *item.Intent)
	if errors.Is(err, v1.ErrInvalidWorkspace) {
		if _, removeErr := r.db.ExecContext(ctx, "DELETE FROM workspace_registry WHERE id = ?", item.ID); removeErr != nil {
			return v1.Workspace{}, fmt.Errorf("discard rejected workspace intent: %w", removeErr)
		}
		return v1.Workspace{}, fmt.Errorf("provider rejected workspace: %w", err)
	}
	if err != nil {
		return v1.Workspace{}, fmt.Errorf("provision workspace sandbox: %w", err)
	}
	lease := &instance.Lease
	if lease.Provider != r.p.Kind() || lease.AccountID != r.account || lease.ExternalID == "" {
		return v1.Workspace{}, errors.New("provider returned a lease that does not match the workspace intent")
	}
	item.Instance = instance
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
		_, err := r.provision(attempt, pending[i])
		cancel()
		if err != nil {
			result = errors.Join(result, fmt.Errorf("reconcile workspace %s: %w", pending[i].ID, err))
		}
	}
	return result
}
