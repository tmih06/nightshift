package sandbox

import (
	"context"
	"encoding/base64"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	v1 "github.com/tmih06/nightshift/api/v1"
)

type remoteRuntimeFixture struct {
	*fakeProvider
	cmd  []string
	in   []byte
	fail error
}

func (p *remoteRuntimeFixture) Exec(_ context.Context, _ Lease, _ string, in []byte, argv ...string) ([]byte, error) {
	p.cmd, p.in = argv, in
	if slices.Contains(argv, "start") {
		return []byte(`{"threadId":"thread"}`), p.fail
	}
	return []byte("remote-output"), p.fail
}

func (p *remoteRuntimeFixture) Delete(_ context.Context, lease Lease) error {
	delete(p.instances, lease.ExternalID)
	return nil
}

func (p *remoteRuntimeFixture) Usage(context.Context, string) (v1.SandboxAccountUsage, error) {
	return v1.SandboxAccountUsage{Available: true}, nil
}

func TestRemoteWorkspaceRuntimeAndOperations(t *testing.T) {
	p := &remoteRuntimeFixture{fakeProvider: &fakeProvider{instances: make(map[string]Instance)}}
	r := testRegistry(t, filepath.Join(t.TempDir(), "registry.sqlite"), p.fakeProvider, nil)
	t.Cleanup(func() {
		if err := r.Close(); err != nil {
			t.Errorf("close registry: %v", err)
		}
	})
	r.SetProviderResolver(func(_ context.Context, account string) (Provider, error) {
		if account != "remote" {
			return nil, v1.ErrSandboxAccountNotFound
		}
		return p, nil
	})
	spec := v1.WorkspaceRequest{Repo: "org/repo", SandboxAccountID: "remote", Agent: "opencode"}
	item, err := r.CreateWorkspace(t.Context(), spec)
	if err != nil || item.Status != stateReady {
		t.Errorf("remote create: %+v, %v", item, err)
		return
	}
	checkRemoteRuntime(t, r, p, item)
	checkRemoteRegistryActions(t, r, item)
}

func checkRemoteRuntime(t *testing.T, r *Registry, p *remoteRuntimeFixture, item v1.Workspace) {
	t.Helper()
	var token string
	var revoked bool
	boot := Bootstrap{
		TunnelOrigin: "https://api.example.com", BundleURL: "https://cdn.example.com/runtime.tar.gz",
		BundleSHA256: strings.Repeat("a", 64),
		Rotate: func(id, value string) error {
			if id != item.ID {
				t.Errorf("unexpected tunnel ID: %s", id)
			}
			token = value
			return nil
		},
		Connected: func(string) bool { return p.fail == nil && len(p.in) > 0 },
		Revoke:    func(id string) { revoked = id == item.ID },
	}
	invalid := boot
	invalid.TunnelOrigin = "http://api.example.com"
	if _, err := r.BootstrapWorkspace(t.Context(), item.ID, invalid); err == nil {
		t.Errorf("bootstrap accepted a plaintext tunnel origin")
	}
	invalid = boot
	invalid.BundleSHA256 = ""
	if _, err := r.BootstrapWorkspace(t.Context(), item.ID, invalid); err == nil {
		t.Errorf("bootstrap accepted an unverified runtime bundle")
	}
	p.fail = errors.New("runtime installation failed")
	if _, err := r.BootstrapWorkspace(t.Context(), item.ID, boot); !errors.Is(err, p.fail) || !revoked {
		t.Errorf("failed bootstrap did not revoke token: %v, %t", err, revoked)
	}
	p.fail, p.in = nil, nil
	if remote, err := r.BootstrapWorkspace(t.Context(), item.ID, boot); !remote || err != nil {
		t.Errorf("bootstrap failed: %t, %v", remote, err)
	}
	decoded, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil || len(decoded) != 32 || string(p.in) != token+"\n" ||
		!slices.Contains(p.cmd, boot.BundleURL) || !slices.Contains(p.cmd, "wss://api.example.com/v1/workspace-sessions/"+item.ID+"/tunnel") ||
		!slices.Contains(p.cmd, "/data/.nightshift/"+item.ID) || p.cmd[len(p.cmd)-1] != "100" {
		t.Errorf("bootstrap did not use the expected token channel and runtime settings")
	}
	if thread, err := r.WorkspaceThread(t.Context(), item.ID, "make it work"); err != nil || thread.ID != "thread" ||
		!slices.Contains(p.cmd, "/data/.nightshift/"+item.ID+"/project") {
		t.Errorf("thread did not use remote project: %+v, %v", thread, err)
	}
}

func checkRemoteRegistryActions(t *testing.T, r *Registry, item v1.Workspace) {
	t.Helper()
	ctx := t.Context()
	if got, err := r.ExecRemoteWorkspace(ctx, item.ID, []string{"pwd"}); err != nil || got.Stdout != "remote-output" {
		t.Errorf("remote exec: %+v, %v", got, err)
	}
	if usage, err := r.ProviderUsage(ctx, item.Spec.SandboxAccountID); err != nil || !usage.Available {
		t.Errorf("remote usage: %+v, %v", usage, err)
	}
	if got, err := r.StopWorkspace(ctx, item.ID); err != nil || got.Status != stateStopped {
		t.Errorf("remote stop: %+v, %v", got, err)
	}
	if got, err := r.Workspaces(ctx); err != nil || len(got.Sessions) != 1 || got.Sessions[0].Status != stateStopped {
		t.Errorf("remote list: %+v, %v", got, err)
	}
	if _, err := r.ExecRemoteWorkspace(ctx, item.ID, []string{"pwd"}); !errors.Is(err, v1.ErrWorkspaceNotReady) {
		t.Errorf("exec in stopped workspace: %v", err)
	}
	if err := r.DeleteRemoteWorkspace(ctx, item.ID); err != nil {
		t.Errorf("remote delete: %v", err)
	}
	if _, err := r.Workspace(ctx, item.ID); !errors.Is(err, v1.ErrWorkspaceNotFound) {
		t.Errorf("deleted workspace still exists: %v", err)
	}
}
