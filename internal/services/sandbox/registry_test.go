package sandbox

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	v1 "github.com/tmih06/nightshift/api/v1"
)

type fakeProvider struct {
	Provider
	instances map[string]Instance
	last      Provision
}

func (*fakeProvider) Kind() string { return "fake" }

func (f *fakeProvider) Create(_ context.Context, req Provision) (Instance, error) {
	f.last = req
	if item, ok := f.instances["fake-"+req.IdempotencyKey]; ok {
		return item, nil
	}
	item := Instance{Lease: Lease{Provider: f.Kind(), AccountID: req.AccountID,
		ExternalID: "fake-" + req.IdempotencyKey, State: "ready", Persistence: "filesystem",
		Capabilities: Capabilities{PrivateAttach: true}}}
	f.instances[item.Lease.ExternalID] = item
	return item, nil
}

func (f *fakeProvider) Discover(_ context.Context, account string) ([]Instance, error) {
	var items []Instance
	for id := range f.instances {
		item := f.instances[id]
		if item.Lease.AccountID == account {
			items = append(items, item)
		}
	}
	return items, nil
}

func (f *fakeProvider) Inspect(_ context.Context, lease Lease) (Instance, error) {
	if item, found := f.instances[lease.ExternalID]; found {
		return item, nil
	}
	return Instance{}, v1.ErrWorkspaceNotFound
}

func (f *fakeProvider) Stop(ctx context.Context, lease Lease) (Instance, error) {
	return f.transition(ctx, lease, "stopped")
}

func (f *fakeProvider) Start(ctx context.Context, lease Lease) (Instance, error) {
	return f.transition(ctx, lease, "ready")
}

func (f *fakeProvider) transition(ctx context.Context, lease Lease, state string) (Instance, error) {
	item, err := f.Inspect(ctx, lease)
	if err != nil {
		return item, err
	}
	item.Lease.State = state
	f.instances[lease.ExternalID] = item
	return item, nil
}

func (f *fakeProvider) Attach(ctx context.Context, lease Lease) (Endpoint, error) {
	item, err := f.Inspect(ctx, lease)
	if err != nil || item.Lease.State != "ready" {
		return Endpoint{}, v1.ErrWorkspaceNotReady
	}
	return Endpoint{Address: "localhost:3773", Generation: lease.ExternalID}, nil
}

func TestRegistryMigratesOnceAndKeepsLogicalIDs(t *testing.T) {
	ctx := t.Context()
	f := &fakeProvider{instances: make(map[string]Instance)}
	legacy, err := f.Create(ctx, Provision{AccountID: "test", IdempotencyKey: "old"})
	if err != nil {
		t.Errorf("create legacy fixture: %v", err)
		return
	}
	migrations := 0
	migrate := func(context.Context) ([]LegacyWorkspace, error) {
		migrations++
		return []LegacyWorkspace{{ID: "old", Spec: v1.WorkspaceRequest{Name: "old name"}, CreatedAt: time.Unix(1, 0), Instance: legacy}}, nil
	}
	path := filepath.Join(t.TempDir(), "registry.sqlite")
	first := testRegistry(t, path, f, migrate)
	created, err := first.CreateWorkspace(ctx, v1.WorkspaceRequest{Name: "new name"})
	if err != nil || created.ID == f.last.IdempotencyKey || created.ID == "" {
		t.Errorf("create: %+v, %v; provider key %q", created, err, f.last.IdempotencyKey)
	}
	checkRegistryLifecycle(t, first, created.ID, "fake-"+f.last.IdempotencyKey)
	if err := first.Close(); err != nil {
		t.Errorf("close first registry: %v", err)
	}
	second := testRegistry(t, path, f, migrate)
	if item, err := second.Workspace(ctx, "old"); err != nil || item.Spec.Name != "old name" || item.CreatedAt.Unix() != 1 {
		t.Errorf("migrated workspace: %+v, %v", item, err)
	}
	if item, err := second.Workspace(ctx, created.ID); err != nil || item.Spec.Name != "renamed" {
		t.Errorf("persisted renamed workspace: %+v, %v", item, err)
	}
	if list, err := second.Workspaces(ctx); err != nil || len(list.Sessions) != 2 || migrations != 1 {
		t.Errorf("list after restart: %+v, %v; migrations %d", list, err, migrations)
	}
	if err := second.Close(); err != nil {
		t.Errorf("close second registry: %v", err)
	}
}

func testRegistry(t *testing.T, path string, f Provider, migrate func(context.Context) ([]LegacyWorkspace, error)) *Registry {
	t.Helper()
	r, err := Open(path, f, "test", nil, migrate)
	if err != nil {
		t.Fatalf("open test database: %v", err)
	}
	return r
}

func checkRegistryLifecycle(t *testing.T, r *Registry, id, generation string) {
	t.Helper()
	ctx := t.Context()
	if _, uid, err := r.WorkspaceTarget(ctx, id); err != nil || uid != generation {
		t.Errorf("resolve target by logical ID: %q, %v", uid, err)
	}
	if _, _, err := r.WorkspaceTarget(ctx, generation); !errors.Is(err, v1.ErrWorkspaceNotFound) {
		t.Errorf("external ID exposed as logical ID: %v", err)
	}
	if item, err := r.RenameWorkspace(ctx, id, " renamed "); err != nil || item.Spec.Name != "renamed" {
		t.Errorf("rename: %+v, %v", item, err)
	}
	if item, err := r.StopWorkspace(ctx, id); err != nil || item.Status != "stopped" {
		t.Errorf("stop: %+v, %v", item, err)
	}
	if _, _, err := r.WorkspaceTarget(ctx, id); !errors.Is(err, v1.ErrWorkspaceNotReady) {
		t.Errorf("stopped target still attachable: %v", err)
	}
	if item, err := r.ReopenWorkspace(ctx, id); err != nil || item.Status != "ready" || item.ID != id {
		t.Errorf("reopen: %+v, %v", item, err)
	}
}
