package cluster

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"time"

	v1 "github.com/tmih06/nightshift/api/v1"
	"github.com/tmih06/nightshift/internal/services/sandbox"
)

const sandboxResource = "sandboxes.agents.x-k8s.io"
const workspaceCoreAPI = "/api/v1/namespaces/" + Namespace + "/"
const workspaceSandboxAPI = "/apis/agents.x-k8s.io/v1beta1/namespaces/" + Namespace + "/sandboxes/"

func readWorkspaceResource[T any](ctx context.Context, r *WorkspaceRegistry, path, kind, id string) (T, error) {
	if r.kube == nil || r.kube.api == nil {
		return workspaceGet[T](ctx, kubectlGet, kind, id)
	}
	var out T
	status, raw, err := r.kube.api.request(ctx, http.MethodGet, path+id, "", nil)
	if err != nil {
		return out, err
	}
	if status != http.StatusOK {
		return out, newStatusError("read workspace "+kind, status, raw)
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return out, fmt.Errorf("decode workspace %s: %w", kind, err)
	}
	return out, nil
}

func (r *WorkspaceRegistry) readyWorkspace(ctx context.Context, id string) (workspacePod, error) {
	record, err := r.lookupWorkspace(ctx, id)
	if err != nil {
		return workspacePod{}, err
	}
	box, err := r.readWorkspaceSandbox(ctx, id, record)
	if err != nil || box.Spec.OperatingMode == workspaceSuspended {
		return workspacePod{}, v1.ErrWorkspaceNotReady
	}
	pod, err := r.readWorkspacePod(ctx, box.Metadata.Name)
	label := id
	if record.ClaimUID != "" {
		label = workspacePooledLabel
	}
	if err != nil || !ownsWorkspacePod(box.Metadata.Name, box.Metadata.UID, label, pod) || workspaceStatus(record, &pod) != workspaceReady {
		return workspacePod{}, v1.ErrWorkspaceNotReady
	}
	return pod, nil
}

func (r *WorkspaceRegistry) readWorkspaceSandbox(ctx context.Context, id string, record workspaceRecord) (workspacePod, error) {
	name := record.sandboxName(id)
	box, err := readWorkspaceResource[workspacePod](ctx, r, workspaceSandboxAPI, sandboxResource, name)
	if IsNotFound(err) {
		return box, v1.ErrWorkspaceNotReady
	}
	if err != nil {
		return box, err
	}
	if box.Metadata.UID == "" || box.Metadata.DeletionTimestamp != "" ||
		(record.ClaimUID == "" && box.Metadata.Labels[workspaceLabel] != id) ||
		(record.ClaimUID != "" && !workspaceControlledBy(box.Metadata.OwnerReferences, ownerKindClaim, id, record.ClaimUID)) {
		return box, v1.ErrWorkspaceNotReady
	}
	return box, nil
}

func (r *WorkspaceRegistry) readWorkspacePod(ctx context.Context, name string) (workspacePod, error) {
	return readWorkspaceResource[workspacePod](ctx, r, workspaceCoreAPI+"pods/", "pod", name)
}

func (r *WorkspaceRegistry) lookupWorkspace(ctx context.Context, id string) (workspaceRecord, error) {
	_, record, err := r.workspaceReadRecord(ctx, id)
	if err != nil {
		return record, err
	}
	if record.Stopped {
		return record, v1.ErrWorkspaceNotReady
	}
	return record, nil
}

func ownsWorkspacePod(name, ownerUID, label string, pod workspacePod) bool {
	return pod.Metadata.UID != "" && pod.Metadata.Labels[workspaceLabel] == label &&
		workspaceControlledBy(pod.Metadata.OwnerReferences, wsSandbox, name, ownerUID)
}

func (r *WorkspaceRegistry) WorkspaceTarget(ctx context.Context, id string) (address, podUID string, err error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	pod, err := r.readyWorkspace(ctx, id)
	if err != nil {
		return "", "", err
	}
	if net.ParseIP(pod.Status.PodIP) == nil {
		return "", "", v1.ErrWorkspaceNotReady
	}
	return net.JoinHostPort(pod.Status.PodIP, "3773"), pod.Metadata.UID, nil
}

func (r *WorkspaceRegistry) WorkspacePair(ctx context.Context, id, uid string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	provider := WorkspaceProvider{registry: r}
	pair, err := sandbox.Pair(ctx, provider.Exec, sandbox.Lease{ExternalID: id}, uid)
	if err != nil {
		return "", fmt.Errorf("pair workspace: %w", err)
	}
	return pair, nil
}

func (r *WorkspaceRegistry) WorkspaceThread(ctx context.Context, id, prompt string) (v1.WorkspaceThread, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	record, err := r.lookupWorkspace(ctx, id)
	if err != nil {
		return v1.WorkspaceThread{}, err
	}
	provider := WorkspaceProvider{registry: r}
	thread, err := sandbox.StartThread(ctx, provider.Exec, sandbox.Lease{ExternalID: id}, record.Spec, prompt)
	if err != nil {
		return v1.WorkspaceThread{}, fmt.Errorf("launch workspace thread: %w", err)
	}
	return thread, nil
}
