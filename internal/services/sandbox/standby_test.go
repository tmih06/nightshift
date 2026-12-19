package sandbox

import (
	"errors"
	"strings"
	"testing"

	v1 "github.com/tmih06/nightshift/api/v1"
)

func TestWorkspaceStandbysAreAssignedOnceInCapacityOrder(t *testing.T) {
	ctx := t.Context()
	p := &schedulerProvider{fakeProvider: &fakeProvider{instances: make(map[string]Instance)}, warm: true}
	r := testRegistry(t, ":memory:", p, nil)
	t.Cleanup(func() {
		if err := r.Close(); err != nil {
			t.Errorf("close registry: %v", err)
		}
	})
	spec := v1.WorkspaceRequest{Name: "reserved", Repo: "owner/repo", Size: "Small", Standby: true}
	if _, err := r.CreateWorkspace(ctx, spec); !errors.Is(err, v1.ErrInvalidWorkspace) {
		t.Errorf("standby accepted without an account: %v", err)
	}
	spec.SandboxAccountID = r.account
	paused, err := r.CreateWorkspace(ctx, spec)
	if err != nil {
		t.Errorf("reserve paused fixture: %v", err)
		return
	}
	if _, err := r.StopWorkspace(ctx, paused.ID); err != nil {
		t.Errorf("pause fixture: %v", err)
	}
	running, err := r.CreateWorkspace(ctx, spec)
	if err != nil {
		t.Errorf("reserve running fixture: %v", err)
		return
	}
	if _, _, err := r.WorkspaceTarget(ctx, running.ID); !errors.Is(err, v1.ErrWorkspaceNotReady) {
		t.Errorf("standby is attachable: %v", err)
	}
	spec.Standby, spec.SandboxAccountID, spec.Name = false, "", "session"
	for _, want := range []struct{ id, decision string }{
		{running.ID, "reused running"},
		{paused.ID, "reused paused"},
		{"", "warm pool"},
	} {
		created, err := r.CreateWorkspace(ctx, spec)
		if err != nil || (want.id != "" && created.ID != want.id) ||
			!strings.Contains(created.SandboxDecision, want.decision) || created.Spec != spec || created.Status != stateReady {
			t.Errorf("create (%s): %+v, %v", want.decision, created, err)
		}
	}
}
