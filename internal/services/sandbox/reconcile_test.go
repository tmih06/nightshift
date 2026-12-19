package sandbox

import (
	"errors"
	"path/filepath"
	"testing"

	v1 "github.com/tmih06/nightshift/api/v1"
)

func TestReconcileAdoptsAllocationAfterRegistryWriteFails(t *testing.T) {
	ctx := t.Context()
	p := &fakeProvider{instances: make(map[string]Instance)}
	path := filepath.Join(t.TempDir(), "registry.sqlite")
	first := testRegistry(t, path, p, nil)
	execRegistrySQL(t, first, `CREATE TRIGGER reject_adoption BEFORE UPDATE ON workspace_registry
		BEGIN SELECT RAISE(ABORT, 'simulated registry write failure'); END`)
	spec := v1.WorkspaceRequest{Name: "recover me"}
	if _, err := first.CreateWorkspace(ctx, spec); err == nil || len(p.instances) != 1 {
		t.Errorf("create should fail only after allocating: %v; allocations %d", err, len(p.instances))
	}
	pending, err := first.list(ctx, true)
	if err != nil || len(pending) != 1 {
		t.Errorf("expected one durable intent: %+v, %v", pending, err)
		return
	}
	id, key := pending[0].ID, p.last.IdempotencyKey
	checkPendingIsHidden(t, first, id)
	if err := first.Close(); err != nil {
		t.Errorf("close initial registry: %v", err)
	}
	second := testRegistry(t, path, p, nil)
	execRegistrySQL(t, second, "DROP TRIGGER reject_adoption")
	if err := second.Reconcile(ctx); err != nil {
		t.Errorf("reconcile after restart: %v", err)
	}
	if got, err := second.Workspace(ctx, id); err != nil || got.Spec != spec || got.Status != "ready" {
		t.Errorf("adopted workspace: %+v, %v", got, err)
	}
	if pending, err := second.list(ctx, true); err != nil || len(pending) != 0 || len(p.instances) != 1 || p.last.IdempotencyKey != key {
		t.Errorf("reconcile must clear intent without duplicating allocation: intents %d, allocations %d, same key %t, err %v",
			len(pending), len(p.instances), p.last.IdempotencyKey == key, err)
	}
	if err := second.Close(); err != nil {
		t.Errorf("close recovered registry: %v", err)
	}
}

func execRegistrySQL(t *testing.T, r *Registry, sql string) {
	t.Helper()
	if _, err := r.db.ExecContext(t.Context(), sql); err != nil {
		t.Fatalf("configure database fixture: %v", err)
	}
}

func checkPendingIsHidden(t *testing.T, r *Registry, id string) {
	t.Helper()
	if got, err := r.Workspaces(t.Context()); err != nil || len(got.Sessions) != 0 {
		t.Errorf("unfinished workspace should not be listed: %+v, %v", got, err)
	}
	if _, err := r.Workspace(t.Context(), id); !errors.Is(err, v1.ErrWorkspaceNotFound) {
		t.Errorf("unfinished workspace should not be addressable: %v", err)
	}
}
