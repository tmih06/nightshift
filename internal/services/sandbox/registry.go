package sandbox

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	v1 "github.com/tmih06/nightshift/api/v1"
)

type Registry struct {
	store
	migration sync.Mutex
	mu        sync.Mutex
	p         Provider
	account   string
	sizes     []v1.WorkspaceSize
	legacy    func(context.Context) ([]LegacyWorkspace, error)
}

func Open(path string, p Provider, account string, sizes []v1.WorkspaceSize, legacy func(context.Context) ([]LegacyWorkspace, error)) (*Registry, error) {
	s, err := openStore(path)
	if err != nil {
		return nil, err
	}
	return &Registry{store: s, p: p, account: account, sizes: sizes, legacy: legacy}, nil
}

func (r *Registry) Close() error {
	if err := r.db.Close(); err != nil {
		return fmt.Errorf("close workspace registry: %w", err)
	}
	return nil
}

func (r *Registry) migrate(ctx context.Context) error {
	r.migration.Lock()
	defer r.migration.Unlock()
	done, err := r.migrated(ctx)
	if err != nil || done || r.legacy == nil {
		return err
	}
	items, err := r.legacy(ctx)
	if err != nil {
		return fmt.Errorf("discover legacy workspaces: %w", err)
	}
	return r.importLegacy(ctx, items)
}

func (r *Registry) load(ctx context.Context, id string) (record, error) {
	if err := r.migrate(ctx); err != nil {
		return record{}, err
	}
	item, err := r.get(ctx, id)
	if err == nil && (item.Instance.Lease.Provider != r.p.Kind() || item.Instance.Lease.AccountID != r.account) {
		return record{}, v1.ErrWorkspaceNotReady
	}
	return item, err
}

func workspaceKey() string {
	var raw [12]byte
	rand.Read(raw[:])
	return "workspace-" + hex.EncodeToString(raw[:])
}

func (r *Registry) CreateWorkspace(ctx context.Context, spec v1.WorkspaceRequest) (v1.Workspace, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	if err := r.migrate(ctx); err != nil {
		return v1.Workspace{}, err
	}
	spec.Name = strings.TrimSpace(spec.Name)
	item := record{
		ID: workspaceKey(), Spec: spec, CreatedAt: time.Now().UTC(),
		Intent:   &Provision{AccountID: r.account, IdempotencyKey: workspaceKey(), Spec: spec},
		Instance: Instance{Lease: Lease{Provider: r.p.Kind(), AccountID: r.account}},
	}
	if err := saveRecord(ctx, r.db, item); err != nil {
		return v1.Workspace{}, err
	}
	return r.provision(ctx, item)
}

func (r *Registry) save(ctx context.Context, item record) (v1.Workspace, error) {
	if err := saveRecord(ctx, r.db, item); err != nil {
		return v1.Workspace{}, err
	}
	return item.view(), nil
}

func (item record) view() v1.Workspace {
	return v1.Workspace{ID: item.ID, Spec: item.Spec, CreatedAt: item.CreatedAt,
		Status: item.Instance.Lease.State, Resources: item.Instance.Resources}
}

func (r *Registry) Workspaces(ctx context.Context) (v1.Workspaces, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if err := r.migrate(ctx); err != nil {
		return v1.Workspaces{}, err
	}
	items, err := r.list(ctx, false)
	if err != nil {
		return v1.Workspaces{}, err
	}
	observed, err := r.p.Discover(ctx, r.account)
	if err != nil {
		return v1.Workspaces{}, fmt.Errorf("discover workspace sandboxes: %w", err)
	}
	current := make(map[string]Instance, len(observed))
	for i := range observed {
		current[observed[i].Lease.ExternalID] = observed[i]
	}
	out := v1.Workspaces{Sessions: make([]v1.Workspace, 0, len(items)), Sizes: r.sizes}
	for i := range items {
		item := &items[i]
		lease := item.Instance.Lease
		if instance, ok := current[lease.ExternalID]; ok && lease.Provider == r.p.Kind() && lease.AccountID == r.account {
			item.Instance = instance
		} else {
			item.Instance.Lease.State = "failed"
		}
		out.Sessions = append(out.Sessions, item.view())
	}
	slices.SortFunc(out.Sessions, func(a, b v1.Workspace) int { return b.CreatedAt.Compare(a.CreatedAt) })
	return out, nil
}

func (r *Registry) Workspace(ctx context.Context, id string) (v1.Workspace, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	item, err := r.load(ctx, id)
	if err != nil {
		return v1.Workspace{}, err
	}
	instance, err := r.p.Inspect(ctx, item.Instance.Lease)
	if errors.Is(err, v1.ErrWorkspaceNotFound) {
		item.Instance.Lease.State = "failed"
		return item.view(), nil
	}
	if err != nil {
		return v1.Workspace{}, fmt.Errorf("inspect workspace sandbox: %w", err)
	}
	item.Instance = instance
	return item.view(), nil
}

func (r *Registry) RenameWorkspace(ctx context.Context, id, name string) (v1.Workspace, error) {
	name = strings.TrimSpace(name)
	if name == "" || len(name) > 120 {
		return v1.Workspace{}, fmt.Errorf("%w: name must contain 1 to 120 bytes", v1.ErrInvalidWorkspace)
	}
	result, err := r.update(ctx, id, func(_ context.Context, item *record) error {
		item.Spec.Name = name
		return nil
	})
	if err != nil {
		return result, err
	}
	return r.Workspace(ctx, id)
}

func (r *Registry) StopWorkspace(ctx context.Context, id string) (v1.Workspace, error) {
	return r.changeState(ctx, id, r.p.Stop)
}

func (r *Registry) ReopenWorkspace(ctx context.Context, id string) (v1.Workspace, error) {
	return r.changeState(ctx, id, r.p.Start)
}

func (r *Registry) changeState(ctx context.Context, id string, operation func(context.Context, Lease) (Instance, error)) (v1.Workspace, error) {
	return r.update(ctx, id, func(ctx context.Context, item *record) error {
		instance, err := operation(ctx, item.Instance.Lease)
		if err == nil {
			instance.Lease.Tunnel = item.Instance.Lease.Tunnel
			item.Instance = instance
		}
		return err
	})
}

func (r *Registry) update(ctx context.Context, id string, change func(context.Context, *record) error) (v1.Workspace, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := r.migrate(ctx); err != nil {
		return v1.Workspace{}, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	item, err := r.get(ctx, id)
	if err != nil {
		return v1.Workspace{}, err
	}
	if item.Instance.Lease.Provider != r.p.Kind() || item.Instance.Lease.AccountID != r.account {
		return v1.Workspace{}, v1.ErrWorkspaceNotReady
	}
	if err := change(ctx, &item); err != nil {
		return v1.Workspace{}, err
	}
	return r.save(ctx, item)
}
