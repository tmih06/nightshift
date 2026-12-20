package sandbox

import (
	"context"

	v1 "github.com/tmih06/nightshift/api/v1"
)

func (r *Registry) WorkspaceTunnel(ctx context.Context, id string) (bool, error) {
	item, err := r.load(ctx, id)
	if err != nil {
		return false, err
	}
	lease := item.Instance.Lease
	if lease.Tunnel && (lease.State == stateStopped || lease.State == stateStopping) {
		return true, v1.ErrWorkspaceNotReady
	}
	return lease.Tunnel, nil
}

func (r *Registry) EnableWorkspaceTunnel(ctx context.Context, id string) error {
	_, err := r.update(ctx, id, func(_ context.Context, item *record) error {
		lease := &item.Instance.Lease
		if lease.State == stateStopping || lease.State == stateStopped {
			return v1.ErrWorkspaceNotReady
		}
		lease.Tunnel = true
		return nil
	})
	return err
}
