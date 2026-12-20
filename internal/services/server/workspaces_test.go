package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/tmih06/nightshift/api/client"
	v1 "github.com/tmih06/nightshift/api/v1"
)

type remoteWorkspacesFixture struct {
	testWorkspaces
	deleted atomic.Bool
}

func (f *remoteWorkspacesFixture) ResolveWorkspace(ctx context.Context, id string, in v1.WorkspaceResolution) (v1.Workspace, error) {
	if in.Action != "adopt" || in.ExternalID != "codespace-1" {
		return v1.Workspace{}, v1.ErrInvalidWorkspace
	}
	f.session.Status = "ready"
	return f.Workspace(ctx, id)
}

func (f *remoteWorkspacesFixture) ExecRemoteWorkspace(ctx context.Context, id string, argv []string) (v1.WorkspaceExecResult, error) {
	if _, err := f.Workspace(ctx, id); err != nil {
		return v1.WorkspaceExecResult{}, err
	}
	if !slices.Equal(argv, []string{"printf", "hello"}) {
		return v1.WorkspaceExecResult{}, v1.ErrInvalidWorkspace
	}
	return v1.WorkspaceExecResult{Stdout: "hello"}, nil
}

func (f *remoteWorkspacesFixture) DeleteRemoteWorkspace(ctx context.Context, id string) error {
	if _, err := f.Workspace(ctx, id); err != nil {
		return err
	}
	f.deleted.Store(true)
	return nil
}

func TestRemoteWorkspaceClientActions(t *testing.T) {
	ws := &remoteWorkspacesFixture{testWorkspaces: testWorkspaces{session: v1.Workspace{ID: "remote", Status: "create_unresolved"}}}
	s, err := New(Config{Token: token, Workspaces: ws})
	if err != nil {
		t.Errorf("server: %v", err)
		return
	}
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)
	c, err := client.New(ts.URL, token)
	if err != nil {
		t.Errorf("client: %v", err)
		return
	}
	ctx := t.Context()
	out, err := c.ResolveWorkspace(ctx, "remote", v1.WorkspaceResolution{Action: "adopt", ExternalID: "codespace-1"})
	if err != nil || out.Status != "ready" {
		t.Errorf("resolve: %+v, %v", out, err)
	}
	if result, err := c.ExecRemoteWorkspace(ctx, "remote", []string{"printf", "hello"}); err != nil || result.Stdout != "hello" {
		t.Errorf("exec: %+v, %v", result, err)
	}
	if err := c.DeleteRemoteWorkspace(ctx, "remote"); err != nil || !ws.deleted.Load() {
		t.Errorf("delete: %v, recorded: %t", err, ws.deleted.Load())
	}
}

type testWorkspaces struct {
	session v1.Workspace
}

func (f *testWorkspaces) Workspaces(context.Context) (v1.Workspaces, error) {
	return v1.Workspaces{Sessions: []v1.Workspace{f.session}}, nil
}

func (f *testWorkspaces) CreateWorkspace(_ context.Context, spec v1.WorkspaceRequest) (v1.Workspace, error) {
	f.session = v1.Workspace{ID: "session-id", Status: "starting", Spec: spec}
	return f.session, nil
}

func (f *testWorkspaces) Workspace(_ context.Context, id string) (v1.Workspace, error) {
	if id != f.session.ID {
		return v1.Workspace{}, v1.ErrWorkspaceNotFound
	}
	return f.session, nil
}

func (f *testWorkspaces) RenameWorkspace(ctx context.Context, id, name string) (v1.Workspace, error) {
	f.session.Spec.Name = name
	return f.Workspace(ctx, id)
}

func (f *testWorkspaces) StopWorkspace(ctx context.Context, id string) (v1.Workspace, error) {
	f.session.Status = "stopped"
	return f.Workspace(ctx, id)
}

func (f *testWorkspaces) ReopenWorkspace(ctx context.Context, id string) (v1.Workspace, error) {
	f.session.Status = "starting"
	return f.Workspace(ctx, id)
}

func TestWorkspaceSessionClientLifecycle(t *testing.T) {
	s, err := New(Config{Token: token, Workspaces: &testWorkspaces{}})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL+workspacePath, http.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	resp, raw := do(t, req)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("anonymous list got %d: %s", resp.StatusCode, raw)
	}
	c, err := client.New(ts.URL, token)
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	spec := v1.WorkspaceRequest{Name: "New", Repo: "org/repo", Ref: "main", Size: "Medium", Agent: "opencode", Model: "opencode/muse-ember-1.1-free"}
	created, err := c.CreateWorkspace(ctx, spec)
	if err != nil || created.Spec != spec || created.ID == "" {
		t.Fatalf("create: %+v, %v", created, err)
	}
	list, err := c.Workspaces(ctx)
	if err != nil || len(list.Sessions) != 1 || list.Sessions[0].ID != created.ID {
		t.Fatalf("list: %+v, %v", list, err)
	}
	if item, err := c.Workspace(ctx, created.ID); err != nil || item.ID != created.ID {
		t.Fatalf("get: %+v, %v", item, err)
	}
	if item, err := c.RenameWorkspace(ctx, created.ID, "Renamed"); err != nil || item.Spec.Name != "Renamed" {
		t.Fatalf("rename: %+v, %v", item, err)
	}
	if item, err := c.StopWorkspace(ctx, created.ID); err != nil || item.Status != "stopped" {
		t.Fatalf("stop: %+v, %v", item, err)
	}
	if item, err := c.ReopenWorkspace(ctx, created.ID); err != nil || item.Status != "starting" {
		t.Fatalf("reopen: %+v, %v", item, err)
	}
}
