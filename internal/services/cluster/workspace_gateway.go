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
	box, err := readWorkspaceResource[workspacePod](ctx, r, workspaceSandboxAPI, sandboxResource, id)
	if err != nil || box.Metadata.UID == "" || box.Metadata.DeletionTimestamp != "" || box.Metadata.Labels[workspaceLabel] != id {
		return record, workspacePod{}, v1.ErrWorkspaceNotReady
	}
	pod, err := readWorkspaceResource[workspacePod](ctx, r, workspaceCoreAPI+"pods/", "pod", id)
	if err != nil || !ownsWorkspacePod(id, box.Metadata.UID, pod) || workspaceStatus(record, &pod) != "ready" {
		return record, workspacePod{}, v1.ErrWorkspaceNotReady
	}
	return record, pod, nil
}

func (r *WorkspaceRegistry) lookupWorkspace(ctx context.Context, id string) (workspaceRecord, error) {
	if !workspaceID.MatchString(id) {
		return workspaceRecord{}, v1.ErrWorkspaceNotFound
	}
	pvc, err := readWorkspaceResource[workspacePVC](ctx, r, workspaceCoreAPI+"persistentvolumeclaims/", "pvc", id)
	if IsNotFound(err) || (err == nil && pvc.Metadata.Annotations[workspaceAnnotation] == "") {
		return workspaceRecord{}, v1.ErrWorkspaceNotFound
	}
	if err != nil {
		return workspaceRecord{}, err
	}
	record, err := workspaceRecordOf(pvc)
	if err != nil {
		return record, err
	}
	if record.Stopped {
		return record, v1.ErrWorkspaceNotReady
	}
	return record, nil
}

func ownsWorkspacePod(id, ownerUID string, pod workspacePod) bool {
	if pod.Metadata.UID == "" || pod.Metadata.Labels[workspaceLabel] != id {
		return false
	}
	for _, owner := range pod.Metadata.OwnerReferences {
		if owner.Controller && owner.Kind == wsSandbox && owner.Name == id && owner.UID == ownerUID {
			return true
		}
	}
	return false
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
	raw, err := Kubectl(ctx, Namespace, "exec", id, "--", "node", t3CLI, "auth", "pairing", "create", "--ttl", "2m", "--json")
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
	record, _, err := r.readyWorkspace(ctx, id)
	if err != nil {
		return v1.WorkspaceThread{}, err
	}
	if _, err := Kubectl(ctx, Namespace, "exec", id, "--", "node", t3CLI, "project", "add", t3Project); err != nil &&
		!strings.Contains(err.Error(), "An active project already exists") {
		return v1.WorkspaceThread{}, fmt.Errorf("register T3 project: %w", err)
	}
	raw, err := KubectlInput(ctx, Namespace, []byte(prompt), "exec", "-i", id, "--", "node", t3CLI,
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
