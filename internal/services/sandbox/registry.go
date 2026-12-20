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
	migration     sync.Mutex
	mu            sync.Mutex
	remoteMu      sync.Mutex
	p             Provider
	account       string
	sizes         []v1.WorkspaceSize
	legacy        func(context.Context) ([]LegacyWorkspace, error)
	resolve       func(context.Context, string) (Provider, error)
	accounts      func(context.Context) ([]v1.SandboxAccount, error)
	remoteEnabled func() bool
	codexLogin    CodexLogin
}

func (r *Registry) SetProviderResolver(resolve func(context.Context, string) (Provider, error)) {
	r.resolve = resolve
}

func (r *Registry) SetSchedulingAccounts(list func(context.Context) ([]v1.SandboxAccount, error), remoteEnabled bool) {
	r.SetDynamicSchedulingAccounts(list, func() bool { return remoteEnabled })
}

func (r *Registry) SetDynamicSchedulingAccounts(list func(context.Context) ([]v1.SandboxAccount, error), remoteEnabled func() bool) {
	r.accounts = list
	r.remoteEnabled = remoteEnabled
}

func (r *Registry) remoteConfigured() bool { return r.remoteEnabled != nil && r.remoteEnabled() }

func (r *Registry) providerFor(ctx context.Context, account string) (Provider, error) {
	if account == r.account {
		return r.p, nil
	}
	if r.resolve == nil {
		return nil, v1.ErrSandboxAccountNotFound
	}
	return r.resolve(ctx, account)
}

func (r *Registry) providerForLease(ctx context.Context, lease Lease) (Provider, error) {
	p, err := r.providerFor(ctx, lease.AccountID)
	if err == nil && p.Kind() != lease.Provider {
		return nil, v1.ErrWorkspaceNotReady
	}
	return p, err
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
	if err == nil && item.Spec.Standby {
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
	r.mu.Lock()
	defer r.mu.Unlock()
	id := workspaceKey()
	if err := r.resolveCodexAccount(ctx, id, &spec); err != nil {
		return v1.Workspace{}, err
	}
	return r.createWorkspace(ctx, id, spec)
}

func (r *Registry) createWorkspace(ctx context.Context, id string, spec v1.WorkspaceRequest) (v1.Workspace, error) {
	if spec.Standby && spec.SandboxAccountID == "" {
		return v1.Workspace{}, fmt.Errorf("%w: choose an explicit standby account", v1.ErrInvalidWorkspace)
	}
	if !spec.Standby {
		p, item := r.findStandby(ctx, spec)
		if p != nil {
			return r.assignStandby(ctx, p, item, spec)
		}
	}
	p, account, decision, err := r.schedule(ctx, spec)
	if err != nil {
		return v1.Workspace{}, err
	}
	provisionSpec := spec
	provisionSpec.Standby = false
	item := record{
		ID: id, Spec: spec, CreatedAt: time.Now().UTC(),
		Intent:   &Provision{AccountID: account, IdempotencyKey: workspaceKey(), Spec: provisionSpec},
		Instance: Instance{Lease: Lease{Provider: p.Kind(), AccountID: account, Decision: decision}},
	}
	if remote, ok := p.(*InstaBox); ok {
		item.Intent.SnapshotID = remote.runtimeSnapshot(ctx)
	}
	if err := saveRecord(ctx, r.db, item); err != nil {
		return v1.Workspace{}, err
	}
	return r.provision(ctx, item, p.Create)
}

func (r *Registry) save(ctx context.Context, item record) (v1.Workspace, error) {
	if err := saveRecord(ctx, r.db, item); err != nil {
		return v1.Workspace{}, err
	}
	return item.view(), nil
}

func (item record) view() v1.Workspace {
	lease := item.Instance.Lease
	return v1.Workspace{ID: item.ID, Spec: item.Spec, CreatedAt: item.CreatedAt,
		Status: lease.State, Resources: item.Instance.Resources,
		SandboxProvider: lease.Provider, SandboxAccountID: lease.AccountID, SandboxDecision: lease.Decision}
}

func (item *record) observe(instance Instance) {
	instance.Lease.Decision = item.Instance.Lease.Decision
	item.Instance = instance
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
		if lease.AccountID != r.account {
			item.Instance.Lease.State = r.remoteWorkspaceState(ctx, lease)
		} else if instance, ok := current[lease.ExternalID]; ok && lease.Provider == r.p.Kind() {
			item.observe(instance)
		} else {
			item.Instance.Lease.State = stateFailed
		}
		out.Sessions = append(out.Sessions, item.view())
	}
	pending, err := r.list(ctx, true)
	if err != nil {
		return v1.Workspaces{}, err
	}
	for i := range pending {
		item := &pending[i]
		if state := pendingState(*item, r.account); state != "" {
			item.Instance.Lease.State = state
			out.Sessions = append(out.Sessions, item.view())
		}
	}
	slices.SortFunc(out.Sessions, func(a, b v1.Workspace) int { return b.CreatedAt.Compare(a.CreatedAt) })
	return out, nil
}

func (r *Registry) Workspace(ctx context.Context, id string) (v1.Workspace, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if err := r.migrate(ctx); err != nil {
		return v1.Workspace{}, err
	}
	item, err := r.getRecord(ctx, id)
	if err != nil {
		return v1.Workspace{}, err
	}
	if item.Intent != nil {
		state := pendingState(item, r.account)
		if state == "" {
			return v1.Workspace{}, v1.ErrWorkspaceNotFound
		}
		item.Instance.Lease.State = state
		return item.view(), nil
	}
	p, err := r.providerForLease(ctx, item.Instance.Lease)
	if err != nil {
		return v1.Workspace{}, err
	}
	instance, err := p.Inspect(ctx, item.Instance.Lease)
	if errors.Is(err, v1.ErrWorkspaceNotFound) {
		item.Instance.Lease.State = stateFailed
		return item.view(), nil
	}
	if err != nil {
		return v1.Workspace{}, fmt.Errorf("inspect workspace sandbox: %w", err)
	}
	item.observe(instance)
	return item.view(), nil
}

func pendingState(item record, local string) string {
	if item.Intent.Reuse {
		return "starting"
	}
	if item.Intent.AccountID != local {
		return unresolvedStatus
	}
	return ""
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
	return r.changeState(ctx, id, Provider.Stop)
}

func (r *Registry) ReopenWorkspace(ctx context.Context, id string) (v1.Workspace, error) {
	return r.changeState(ctx, id, Provider.Start)
}

func (r *Registry) changeState(ctx context.Context, id string, operation func(Provider, context.Context, Lease) (Instance, error)) (v1.Workspace, error) {
	return r.update(ctx, id, func(ctx context.Context, item *record) error {
		p, err := r.providerForLease(ctx, item.Instance.Lease)
		if err != nil {
			return err
		}
		instance, err := operation(p, ctx, item.Instance.Lease)
		if err == nil {
			instance.Lease.Tunnel = item.Instance.Lease.Tunnel
			item.observe(instance)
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
	if err := change(ctx, &item); err != nil {
		return v1.Workspace{}, err
	}
	return r.save(ctx, item)
}

func (r *Registry) remoteWorkspaceState(ctx context.Context, lease Lease) string {
	p, err := r.providerForLease(ctx, lease)
	if err != nil {
		return "unavailable"
	}
	item, err := p.Inspect(ctx, lease)
	if errors.Is(err, v1.ErrWorkspaceNotFound) {
		return stateFailed
	}
	if err != nil {
		return "unavailable"
	}
	return item.Lease.State
}
