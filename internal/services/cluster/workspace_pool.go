package cluster

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	v1 "github.com/tmih06/nightshift/api/v1"
)

const (
	workspaceExtensionsAPI = "/apis/extensions.agents.x-k8s.io/v1beta1/namespaces/" + Namespace + "/"
	workspacePoolResource  = "sandboxwarmpools.extensions.agents.x-k8s.io"
	workspaceClaimResource = "sandboxclaims.extensions.agents.x-k8s.io"
	workspacePooledLabel   = "t3-pool"
	workspaceSuspended     = "Suspended"
	workspaceVersionKey    = "resourceVersion"
)

type workspaceClaim struct {
	Metadata struct {
		UID               string `json:"uid"`
		DeletionTimestamp string `json:"deletionTimestamp"`
	} `json:"metadata"`
	Status struct {
		Sandbox struct {
			Name string `json:"name"`
		} `json:"sandbox"`
	} `json:"status"`
}

func (r *WorkspaceRegistry) workspaceWarmPool(ctx context.Context, size string) (string, error) {
	name := "t3-small-pool"
	if size == "Medium" {
		name = "t3-medium-pool"
	}
	type poolStatus struct {
		Status struct {
			ReadyReplicas int `json:"readyReplicas"`
		} `json:"status"`
	}
	pool, err := readWorkspaceResource[poolStatus](ctx, r, workspaceExtensionsAPI+"sandboxwarmpools/", workspacePoolResource, name)
	if IsNotFound(err) || (err == nil && pool.Status.ReadyReplicas == 0) {
		return "", nil
	}
	return name, err
}

func workspaceClaimManifest(id, pool string) map[string]any {
	return map[string]any{
		wsAPIVersion: "extensions.agents.x-k8s.io/v1beta1", wsKind: ownerKindClaim,
		metadataField: map[string]any{wsName: id, labelsKey: map[string]string{workspaceLabel: id}},
		wsSpec:        map[string]any{"warmPoolRef": map[string]string{wsName: pool}},
	}
}

func (r *WorkspaceRegistry) readWorkspaceClaim(ctx context.Context, id string) (workspaceClaim, error) {
	return readWorkspaceResource[workspaceClaim](ctx, r, workspaceExtensionsAPI+"sandboxclaims/", workspaceClaimResource, id)
}

func (r *WorkspaceRegistry) createPooledWorkspace(ctx context.Context, id, pool string, spec v1.WorkspaceRequest, now time.Time) (_ v1.Workspace, err error) {
	if err := workspaceCreate(ctx, workspaceClaimManifest(id, pool)); err != nil {
		return v1.Workspace{}, err
	}
	defer func() {
		if err != nil {
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			defer cancel()
			_, cleanupErr := Kubectl(cleanup, Namespace, "delete", workspaceClaimResource, id, "--ignore-not-found", "--wait=false")
			err = errors.Join(err, cleanupErr)
		}
	}()
	allocation, err := r.waitForPooledPod(ctx, id)
	if err != nil {
		return v1.Workspace{}, fmt.Errorf("wait for workspace claim %s: %w", id, err)
	}
	record := workspaceRecord{Spec: spec, Sandbox: allocation.box.Metadata.Name, ClaimUID: allocation.claimUID, CreatedAt: &now}
	pvc, err := r.readPooledPVC(ctx, record.Sandbox)
	if err != nil {
		return v1.Workspace{}, err
	}
	if !workspaceControlledBy(pvc.Metadata.OwnerReferences, wsSandbox, record.Sandbox, allocation.box.Metadata.UID) ||
		pvc.Metadata.Labels[workspaceLabel] != "" {
		return v1.Workspace{}, fmt.Errorf("workspace claim %s has no unused sandbox volume", id)
	}
	checkout := `WORKSPACE_REPO="$1"; WORKSPACE_REF="$2";` + workspaceCheckout
	if _, err := Kubectl(ctx, Namespace, "exec", allocation.pod.Metadata.Name, "--", "sh", "-ec", checkout, "checkout", spec.Repo, spec.Ref); err != nil {
		return v1.Workspace{}, fmt.Errorf("initialize workspace checkout: %w", err)
	}
	raw, err := encodeWorkspaceRecord(record)
	if err != nil {
		return v1.Workspace{}, err
	}
	patch := map[string]any{metadataField: map[string]any{
		labelsKey: map[string]string{workspaceLabel: id}, wsAnnotations: map[string]string{workspaceAnnotation: raw},
	}}
	if err := patchWorkspaceResource(ctx, "pvc", pvc.Metadata.Name, patch); err != nil {
		return v1.Workspace{}, err
	}
	pvc.Metadata.Labels = map[string]string{workspaceLabel: id}
	return workspaceView(pvc, record, &allocation.pod), nil
}

type workspaceAllocation struct {
	box, pod workspacePod
	claimUID string
}

func (r *WorkspaceRegistry) waitForPooledPod(ctx context.Context, id string) (workspaceAllocation, error) {
	tick := time.NewTicker(200 * time.Millisecond)
	defer tick.Stop()
	for {
		allocation, err := r.pooledPod(ctx, id)
		if !errors.Is(err, v1.ErrWorkspaceNotReady) {
			return allocation, err
		}
		select {
		case <-ctx.Done():
			return workspaceAllocation{}, fmt.Errorf("wait for sandbox allocation: %w", ctx.Err())
		case <-tick.C:
		}
	}
}

func (r *WorkspaceRegistry) pooledPod(ctx context.Context, id string) (workspaceAllocation, error) {
	claim, err := r.readWorkspaceClaim(ctx, id)
	if err != nil {
		return workspaceAllocation{}, err
	}
	name := claim.Status.Sandbox.Name
	if name == "" || claim.Metadata.UID == "" || claim.Metadata.DeletionTimestamp != "" {
		return workspaceAllocation{}, v1.ErrWorkspaceNotReady
	}
	record := workspaceRecord{Sandbox: name, ClaimUID: claim.Metadata.UID}
	box, err := r.readWorkspaceSandbox(ctx, id, record)
	if err != nil {
		return workspaceAllocation{}, err
	}
	pod, err := r.readWorkspacePod(ctx, name)
	if err != nil && !IsNotFound(err) {
		return workspaceAllocation{}, err
	}
	if !ownsWorkspacePod(name, box.Metadata.UID, workspacePooledLabel, pod) {
		return workspaceAllocation{}, v1.ErrWorkspaceNotReady
	}
	switch workspaceStatus(record, &pod) {
	case workspaceReady:
		return workspaceAllocation{box: box, pod: pod, claimUID: record.ClaimUID}, nil
	case workspaceFailed:
		return workspaceAllocation{}, fmt.Errorf("sandbox %s failed to start", name)
	default:
		return workspaceAllocation{}, v1.ErrWorkspaceNotReady
	}
}

func (r *WorkspaceRegistry) readPooledPVC(ctx context.Context, sandbox string) (workspacePVC, error) {
	return readWorkspaceResource[workspacePVC](ctx, r, workspaceCoreAPI+"persistentvolumeclaims/", "pvc", "workspace-"+sandbox)
}

func (r *WorkspaceRegistry) readPooledWorkspace(ctx context.Context, id string) (workspacePVC, workspaceRecord, error) {
	claim, err := r.readWorkspaceClaim(ctx, id)
	if IsNotFound(err) {
		return workspacePVC{}, workspaceRecord{}, v1.ErrWorkspaceNotFound
	}
	if err != nil {
		return workspacePVC{}, workspaceRecord{}, err
	}
	if claim.Metadata.DeletionTimestamp != "" || claim.Status.Sandbox.Name == "" {
		return workspacePVC{}, workspaceRecord{}, v1.ErrWorkspaceNotFound
	}
	pvc, err := r.readPooledPVC(ctx, claim.Status.Sandbox.Name)
	if IsNotFound(err) {
		return workspacePVC{}, workspaceRecord{}, v1.ErrWorkspaceNotFound
	}
	if err != nil {
		return workspacePVC{}, workspaceRecord{}, err
	}
	if pvc.Metadata.Labels[workspaceLabel] != id || pvc.Metadata.Annotations[workspaceAnnotation] == "" {
		return workspacePVC{}, workspaceRecord{}, v1.ErrWorkspaceNotFound
	}
	record, err := workspaceRecordOf(pvc)
	if err == nil && !claim.matches(record) {
		err = v1.ErrWorkspaceNotFound
	}
	return pvc, record, err
}

func (c workspaceClaim) matches(record workspaceRecord) bool {
	return record.Sandbox == c.Status.Sandbox.Name && record.ClaimUID != "" && record.ClaimUID == c.Metadata.UID
}

func (r *WorkspaceRegistry) setWorkspaceMode(ctx context.Context, id string, record workspaceRecord, mode string) error {
	box, err := r.readWorkspaceSandbox(ctx, id, record)
	if err != nil {
		return err
	}
	if mode == PodPhaseRunning && record.Stopped {
		_, err := r.readWorkspacePod(ctx, box.Metadata.Name)
		if err == nil {
			return v1.ErrWorkspaceStopping
		}
		if !IsNotFound(err) {
			return err
		}
	}
	return patchWorkspaceResource(ctx, sandboxResource, box.Metadata.Name, map[string]any{
		metadataField: map[string]string{workspaceVersionKey: box.Metadata.ResourceVersion},
		wsSpec:        map[string]string{"operatingMode": mode},
	})
}

func patchWorkspaceResource(ctx context.Context, kind, name string, patch map[string]any) error {
	raw, err := json.Marshal(patch)
	if err != nil {
		return fmt.Errorf("encode workspace patch: %w", err)
	}
	_, err = Kubectl(ctx, Namespace, "patch", kind, name, "--type=merge", "-p", string(raw))
	return err
}
