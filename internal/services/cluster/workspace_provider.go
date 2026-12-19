package cluster

import (
	"context"
	"errors"
	"fmt"
	"sync"

	v1 "github.com/tmih06/nightshift/api/v1"
	"github.com/tmih06/nightshift/internal/services/sandbox"
)

const kubernetesProvider = "kubernetes"
const LocalSandboxAccount = "local"
const workspaceExecVerb = "exec"

type WorkspaceProvider struct {
	registry *WorkspaceRegistry
	createMu sync.Mutex
}

func NewWorkspaceProvider() *WorkspaceProvider {
	return &WorkspaceProvider{registry: NewWorkspaceRegistry()}
}

func (*WorkspaceProvider) Sizes() []v1.WorkspaceSize { return workspaceSizes() }

func (*WorkspaceProvider) Kind() string { return kubernetesProvider }

func (*WorkspaceProvider) Capabilities() sandbox.Capabilities {
	return sandbox.Capabilities{Suspend: true, PrivateAttach: true, EnforcedEgress: true}
}

func (p *WorkspaceProvider) instance(account string, workspace v1.Workspace) sandbox.Instance {
	return sandbox.Instance{
		Lease: sandbox.Lease{
			Provider: p.Kind(), AccountID: account, ExternalID: workspace.ID,
			State: workspace.Status, Persistence: "filesystem", Capabilities: p.Capabilities(),
		},
		Resources: workspace.Resources,
	}
}

func (p *WorkspaceProvider) Create(ctx context.Context, req sandbox.Provision) (sandbox.Instance, error) {
	if req.AccountID != LocalSandboxAccount || !workspaceID.MatchString(req.IdempotencyKey) {
		return sandbox.Instance{}, v1.ErrInvalidWorkspace
	}
	if err := validateWorkspace(req.Spec); err != nil {
		return sandbox.Instance{}, err
	}
	p.createMu.Lock()
	defer p.createMu.Unlock()
	workspace, err := p.registry.Workspace(ctx, req.IdempotencyKey)
	if errors.Is(err, v1.ErrWorkspaceNotFound) {
		workspace, err = p.registry.createWorkspaceAllocation(ctx, req.IdempotencyKey, req.Spec)
	}
	return p.instance(req.AccountID, workspace), err
}

func (p *WorkspaceProvider) HasWarmCapacity(ctx context.Context, spec v1.WorkspaceRequest) (bool, error) {
	pool, err := p.registry.workspaceWarmPool(ctx, spec.Size)
	return pool != "", err
}

func (p *WorkspaceProvider) Inspect(ctx context.Context, lease sandbox.Lease) (sandbox.Instance, error) {
	workspace, err := p.registry.Workspace(ctx, lease.ExternalID)
	return p.instance(lease.AccountID, workspace), err
}

func (p *WorkspaceProvider) Start(ctx context.Context, lease sandbox.Lease) (sandbox.Instance, error) {
	workspace, err := p.registry.ReopenWorkspace(ctx, lease.ExternalID)
	return p.instance(lease.AccountID, workspace), err
}

func (p *WorkspaceProvider) Stop(ctx context.Context, lease sandbox.Lease) (sandbox.Instance, error) {
	workspace, err := p.registry.StopWorkspace(ctx, lease.ExternalID)
	return p.instance(lease.AccountID, workspace), err
}

func (p *WorkspaceProvider) Suspend(ctx context.Context, lease sandbox.Lease) (sandbox.Instance, error) {
	return p.Stop(ctx, lease)
}

func (p *WorkspaceProvider) Resume(ctx context.Context, lease sandbox.Lease) (sandbox.Instance, error) {
	return p.Start(ctx, lease)
}

func (p *WorkspaceProvider) Delete(ctx context.Context, lease sandbox.Lease) error {
	id := lease.ExternalID
	pvc, record, err := p.registry.workspaceReadRecord(ctx, id)
	if errors.Is(err, v1.ErrWorkspaceNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if record.ClaimUID != "" {
		_, err := Kubectl(ctx, Namespace, "delete", workspaceClaimResource, id, "--ignore-not-found")
		return err
	}
	if _, err := Kubectl(ctx, Namespace, "delete", sandboxResource, id, "--ignore-not-found"); err != nil {
		return err
	}
	_, err = Kubectl(ctx, Namespace, "delete", "pvc", pvc.Metadata.Name, "--ignore-not-found")
	return err
}

func (p *WorkspaceProvider) Discover(ctx context.Context, account string) ([]sandbox.Instance, error) {
	legacy, err := p.LegacyWorkspaces(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]sandbox.Instance, 0, len(legacy))
	for i := range legacy {
		instance := legacy[i].Instance
		instance.Lease.AccountID = account
		out = append(out, instance)
	}
	return out, nil
}

func (p *WorkspaceProvider) LegacyWorkspaces(ctx context.Context) ([]sandbox.LegacyWorkspace, error) {
	list, err := p.registry.Workspaces(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]sandbox.LegacyWorkspace, 0, len(list.Sessions))
	for i := range list.Sessions {
		ws := &list.Sessions[i]
		out = append(out, sandbox.LegacyWorkspace{
			ID: ws.ID, Spec: ws.Spec, CreatedAt: ws.CreatedAt, Instance: p.instance(LocalSandboxAccount, *ws),
		})
	}
	return out, nil
}

func (p *WorkspaceProvider) Exec(ctx context.Context, lease sandbox.Lease, generation string, in []byte, args ...string) ([]byte, error) {
	pod, err := p.registry.readyWorkspace(ctx, lease.ExternalID)
	if err != nil {
		return nil, err
	}
	if generation != "" && pod.Metadata.UID != generation {
		return nil, v1.ErrWorkspaceNotReady
	}
	command := []string{workspaceExecVerb}
	if in != nil {
		command = append(command, "-i")
	}
	command = append(command, pod.Metadata.Name, "--")
	raw, err := KubectlInput(ctx, Namespace, in, append(command, args...)...)
	if err != nil {
		return nil, fmt.Errorf("exec in workspace sandbox: %w", err)
	}
	return raw, nil
}

func (p *WorkspaceProvider) Attach(ctx context.Context, lease sandbox.Lease) (sandbox.Endpoint, error) {
	address, generation, err := p.registry.WorkspaceTarget(ctx, lease.ExternalID)
	return sandbox.Endpoint{Address: address, Generation: generation}, err
}

func (*WorkspaceProvider) Usage(context.Context, string) (v1.SandboxAccountUsage, error) {
	return v1.SandboxAccountUsage{Meters: []v1.SandboxMeter{}}, nil
}
