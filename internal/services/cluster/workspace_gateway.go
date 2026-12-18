package cluster

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"time"

	v1 "github.com/tmih06/nightshift/api/v1"
)

const t3CLI = "/opt/t3code/apps/server/dist/bin.mjs"
const t3Project = "/home/node/workspace/project"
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

func (r *WorkspaceRegistry) readyWorkspace(ctx context.Context, id string) (workspaceRecord, workspacePod, error) {
	record, err := r.lookupWorkspace(ctx, id)
	if err != nil {
		return record, workspacePod{}, err
	}
	box, err := r.readWorkspaceSandbox(ctx, id, record)
	if err != nil || box.Spec.OperatingMode == workspaceSuspended {
		return record, workspacePod{}, v1.ErrWorkspaceNotReady
	}
	pod, err := r.readWorkspacePod(ctx, box.Metadata.Name)
	label := id
	if record.ClaimUID != "" {
		label = workspacePooledLabel
	}
	if err != nil || !ownsWorkspacePod(box.Metadata.Name, box.Metadata.UID, label, pod) || workspaceStatus(record, &pod) != workspaceReady {
		return record, workspacePod{}, v1.ErrWorkspaceNotReady
	}
	return record, pod, nil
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
	_, pod, err := r.readyWorkspace(ctx, id)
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
	_, pod, err := r.readyWorkspace(ctx, id)
	if err != nil {
		return "", err
	}
	if pod.Metadata.UID != uid {
		return "", v1.ErrWorkspaceNotReady
	}
	raw, err := Kubectl(ctx, Namespace, "exec", pod.Metadata.Name, "--", "node", t3CLI, "auth", "pairing", "create", "--ttl", "2m", "--json")
	if err != nil {
		return "", fmt.Errorf("issue T3 pairing: %w", err)
	}
	var result struct{ Credential string }
	if json.Unmarshal(raw, &result) != nil || result.Credential == "" {
		return "", errors.New("T3 did not return a pairing credential")
	}
	return result.Credential, nil
}

func (r *WorkspaceRegistry) WorkspaceThread(ctx context.Context, id, prompt string) (v1.WorkspaceThread, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	record, pod, err := r.readyWorkspace(ctx, id)
	if err != nil {
		return v1.WorkspaceThread{}, err
	}
	if _, err := Kubectl(ctx, Namespace, "exec", pod.Metadata.Name, "--", "node", t3CLI, "project", "add", t3Project); err != nil &&
		!strings.Contains(err.Error(), "An active project already exists") {
		return v1.WorkspaceThread{}, fmt.Errorf("register T3 project: %w", err)
	}
	raw, err := KubectlInput(ctx, Namespace, []byte(prompt), "exec", "-i", pod.Metadata.Name, "--", "node", t3CLI,
		"thread", "start", "--json", "--provider", record.Spec.Agent, "--model", record.Spec.Model, t3Project, "-")
	if err != nil {
		return v1.WorkspaceThread{}, fmt.Errorf("start T3 thread: %w", err)
	}
	var result struct {
		ThreadID string `json:"threadId"`
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		return v1.WorkspaceThread{}, fmt.Errorf("decode T3 thread: %w", err)
	}
	return v1.WorkspaceThread{ID: result.ThreadID}, nil
}
