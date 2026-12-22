package cluster

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	v1 "github.com/tmih06/nightshift/api/v1"
)

const workspaceLabel = "nightshift.dev/workspace-session"
const workspaceAnnotation = "nightshift.dev/workspace-record"
const workspacePrefix = "workspace-"
const workspaceReady = "ready"
const workspaceFailed = "failed"

var workspaceID = regexp.MustCompile(`^workspace-[a-f0-9]{24}$`)
var workspaceRepo = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)
var workspaceRef = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_./-]{0,254}$`)

type WorkspaceRegistry struct {
	mu   sync.Mutex
	kube *KubeClient
}

func NewWorkspaceRegistry() *WorkspaceRegistry {
	return &WorkspaceRegistry{kube: NewKubeClient()}
}

type workspaceRecord struct {
	Spec      v1.WorkspaceRequest `json:"spec"`
	Stopped   bool                `json:"stopped"`
	ClaimUID  string              `json:"claimUid,omitempty"`
	Sandbox   string              `json:"sandbox,omitempty"`
	CreatedAt *time.Time          `json:"createdAt,omitempty"`
}

func (r workspaceRecord) sandboxName(id string) string {
	if r.Sandbox != "" {
		return r.Sandbox
	}
	return id
}

type workspacePVC struct {
	Metadata struct {
		Name              string            `json:"name"`
		CreationTimestamp time.Time         `json:"creationTimestamp"`
		Labels            map[string]string `json:"labels"`
		Annotations       map[string]string `json:"annotations"`
		OwnerReferences   []workspaceOwner  `json:"ownerReferences"`
	} `json:"metadata"`
}

func workspaceSizes() []v1.WorkspaceSize {
	return []v1.WorkspaceSize{{Name: "Small", CPU: "1", Memory: "8Gi"}, {Name: "Medium", CPU: "2", Memory: "12Gi"}}
}

func workspaceSize(name string) v1.WorkspaceSize {
	for _, size := range workspaceSizes() {
		if size.Name == name {
			return size
		}
	}
	return v1.WorkspaceSize{}
}

func workspaceInvalid(message string) error {
	return fmt.Errorf("%w: %s", v1.ErrInvalidWorkspace, message)
}

func validateWorkspace(spec v1.WorkspaceRequest) error {
	if err := validateWorkspaceName(spec.Name); err != nil {
		return err
	}
	if !workspaceRepo.MatchString(spec.Repo) {
		return workspaceInvalid("repo must be a GitHub owner/repository")
	}
	for part := range strings.SplitSeq(spec.Repo, "/") {
		if part == "." || part == ".." || strings.HasPrefix(part, "-") {
			return workspaceInvalid("invalid GitHub repository")
		}
	}
	if spec.Ref != "" && !workspaceRef.MatchString(spec.Ref) {
		return workspaceInvalid("invalid Git ref")
	}
	if workspaceSize(spec.Size).Name == "" {
		return workspaceInvalid("size must be Small or Medium")
	}
	if !validWorkspaceAgent(spec) {
		return workspaceInvalid("agent and model are too long")
	}
	return nil
}

// validWorkspaceAgent bounds the agent/model presets. Empty is the
// usual case: the workspace's T3 server resolves providers and models
// itself from what the sandbox offers, so creation prescribes none.
func validWorkspaceAgent(spec v1.WorkspaceRequest) bool {
	return len(spec.Agent) <= 120 && len(spec.Model) <= 200
}

func validateWorkspaceName(name string) error {
	if strings.TrimSpace(name) == "" || len(name) > 120 {
		return workspaceInvalid("name must contain 1 to 120 bytes")
	}
	return nil
}

func workspaceRecordOf(pvc workspacePVC) (workspaceRecord, error) {
	var record workspaceRecord
	if err := json.Unmarshal([]byte(pvc.Metadata.Annotations[workspaceAnnotation]), &record); err != nil {
		return record, fmt.Errorf("read workspace %s: %w", pvc.Metadata.Name, err)
	}
	return record, nil
}

func workspaceGet[T any](ctx context.Context, args ...string) (T, error) {
	var dst T
	out, err := Kubectl(ctx, Namespace, append(args, "-o", kubectlJSON)...)
	if err != nil {
		return dst, err
	}
	if err := json.Unmarshal(out, &dst); err != nil {
		return dst, fmt.Errorf("decode workspace resource: %w", err)
	}
	return dst, nil
}

func workspaceCreate(ctx context.Context, manifest map[string]any) error {
	raw, err := json.Marshal(manifest)
	if err != nil {
		return fmt.Errorf("encode workspace resource: %w", err)
	}
	_, err = KubectlInput(ctx, Namespace, raw, "create", "-f", "-")
	return err
}

func workspacePVCManifest(id, record string) map[string]any {
	return map[string]any{
		wsAPIVersion: "v1", wsKind: "PersistentVolumeClaim",
		metadataField: map[string]any{
			wsName: id, labelsKey: map[string]string{workspaceLabel: id},
			wsAnnotations: map[string]string{workspaceAnnotation: record},
		},
		wsSpec: map[string]any{
			"accessModes": []string{"ReadWriteOnce"},
			wsResources:   map[string]any{wsRequests: map[string]string{"storage": "5Gi"}},
		},
	}
}

func (r *WorkspaceRegistry) CreateWorkspace(ctx context.Context, spec v1.WorkspaceRequest) (v1.Workspace, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	spec.Name = strings.TrimSpace(spec.Name)
	if err := validateWorkspace(spec); err != nil {
		return v1.Workspace{}, err
	}
	var suffix [12]byte
	rand.Read(suffix[:])
	id := workspacePrefix + hex.EncodeToString(suffix[:])
	return r.createWorkspaceAllocation(ctx, id, spec)
}

func (r *WorkspaceRegistry) createWorkspaceAllocation(ctx context.Context, id string, spec v1.WorkspaceRequest) (v1.Workspace, error) {
	now := time.Now().UTC()
	pool, err := r.workspaceWarmPool(ctx, spec.Size)
	if err != nil {
		return v1.Workspace{}, err
	}
	if pool != "" {
		return r.createPooledWorkspace(ctx, id, pool, spec, now)
	}
	record, err := encodeWorkspaceRecord(workspaceRecord{Spec: spec})
	if err != nil {
		return v1.Workspace{}, err
	}
	if err := workspaceCreate(ctx, workspacePVCManifest(id, record)); err != nil {
		return v1.Workspace{}, err
	}
	if err := workspaceCreate(ctx, workspaceSandboxManifest(id, spec)); err != nil {
		return v1.Workspace{}, fmt.Errorf("create workspace sandbox %s (retry with reopen): %w", id, err)
	}
	return r.Workspace(ctx, id)
}

type workspaceOwner struct {
	Kind       string `json:"kind"`
	Name       string `json:"name"`
	UID        string `json:"uid"`
	Controller bool   `json:"controller"`
}

func workspaceControlledBy(owners []workspaceOwner, kind, name, uid string) bool {
	return uid != "" && slices.ContainsFunc(owners, func(owner workspaceOwner) bool {
		return owner.Controller && owner.Kind == kind && owner.Name == name && owner.UID == uid
	})
}

type workspacePod struct {
	Metadata struct {
		Name              string            `json:"name"`
		UID               string            `json:"uid"`
		DeletionTimestamp string            `json:"deletionTimestamp"`
		ResourceVersion   string            `json:"resourceVersion"`
		Labels            map[string]string `json:"labels"`
		OwnerReferences   []workspaceOwner  `json:"ownerReferences"`
	} `json:"metadata"`
	Spec struct {
		OperatingMode string `json:"operatingMode"`
	} `json:"spec"`
	Status struct {
		PodIP             string `json:"podIP"`
		Phase             string `json:"phase"`
		ContainerStatuses []struct {
			State struct {
				Waiting struct{ Reason string } `json:"waiting"`
			} `json:"state"`
		} `json:"containerStatuses"`
		Conditions []struct {
			Type   string `json:"type"`
			Status string `json:"status"`
		} `json:"conditions"`
	} `json:"status"`
}

func workspaceView(pvc workspacePVC, record workspaceRecord, pod *workspacePod) v1.Workspace {
	created := pvc.Metadata.CreationTimestamp
	if record.CreatedAt != nil {
		created = *record.CreatedAt
	}
	return v1.Workspace{ID: pvc.Metadata.Labels[workspaceLabel], Spec: record.Spec,
		Resources: workspaceSize(record.Spec.Size), Status: workspaceStatus(record, pod), CreatedAt: created}
}

func workspaceStatus(record workspaceRecord, pod *workspacePod) string {
	switch {
	case record.Stopped && pod != nil:
		return "stopping"
	case record.Stopped:
		return "stopped"
	case pod == nil:
		return "starting"
	case pod.Status.Phase == workspaceFailedPhase:
		return workspaceFailed
	}
	for _, container := range pod.Status.ContainerStatuses {
		switch container.State.Waiting.Reason {
		case "CrashLoopBackOff", "ErrImageNeverPull", "ImagePullBackOff":
			return workspaceFailed
		}
	}
	for _, condition := range pod.Status.Conditions {
		if condition.Type == "Ready" && condition.Status == "True" && pod.Metadata.DeletionTimestamp == "" {
			return workspaceReady
		}
	}
	return "starting"
}

func (r *WorkspaceRegistry) Workspaces(ctx context.Context) (v1.Workspaces, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	type pvcList struct{ Items []workspacePVC }
	pvcs, err := workspaceGet[pvcList](ctx, "get", "pvc", "-l", workspaceLabel)
	if err != nil {
		return v1.Workspaces{}, err
	}
	type podList struct{ Items []workspacePod }
	pods, err := workspaceGet[podList](ctx, "get", "pods", "-l", workspaceLabel)
	if err != nil {
		return v1.Workspaces{}, err
	}
	byName := make(map[string]*workspacePod, len(pods.Items))
	for i := range pods.Items {
		byName[pods.Items[i].Metadata.Name] = &pods.Items[i]
	}
	out := v1.Workspaces{Sessions: []v1.Workspace{}, Sizes: workspaceSizes()}
	for _, pvc := range pvcs.Items {
		record, err := workspaceRecordOf(pvc)
		if err != nil {
			return v1.Workspaces{}, err
		}
		id := pvc.Metadata.Labels[workspaceLabel]
		out.Sessions = append(out.Sessions, workspaceView(pvc, record, byName[record.sandboxName(id)]))
	}
	slices.SortFunc(out.Sessions, func(a, b v1.Workspace) int { return b.CreatedAt.Compare(a.CreatedAt) })
	return out, nil
}

func (r *WorkspaceRegistry) Workspace(ctx context.Context, id string) (v1.Workspace, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	pvc, record, err := r.workspaceReadRecord(ctx, id)
	if err != nil {
		return v1.Workspace{}, err
	}
	pod, err := workspaceGet[workspacePod](ctx, "get", "pod", record.sandboxName(id))
	if IsNotFound(err) {
		return workspaceView(pvc, record, nil), nil
	}
	if err != nil {
		return v1.Workspace{}, err
	}
	return workspaceView(pvc, record, &pod), nil
}

func (r *WorkspaceRegistry) workspaceReadRecord(ctx context.Context, id string) (workspacePVC, workspaceRecord, error) {
	if !workspaceID.MatchString(id) {
		return workspacePVC{}, workspaceRecord{}, v1.ErrWorkspaceNotFound
	}
	pvc, err := readWorkspaceResource[workspacePVC](ctx, r, workspaceCoreAPI+"persistentvolumeclaims/", "pvc", id)
	if IsNotFound(err) {
		return r.readPooledWorkspace(ctx, id)
	}
	if err != nil {
		return workspacePVC{}, workspaceRecord{}, err
	}
	if pvc.Metadata.Labels[workspaceLabel] != id || pvc.Metadata.Annotations[workspaceAnnotation] == "" {
		return workspacePVC{}, workspaceRecord{}, v1.ErrWorkspaceNotFound
	}
	record, err := workspaceRecordOf(pvc)
	return pvc, record, err
}

func (r *WorkspaceRegistry) RenameWorkspace(ctx context.Context, id, name string) (v1.Workspace, error) {
	name = strings.TrimSpace(name)
	if err := validateWorkspaceName(name); err != nil {
		return v1.Workspace{}, err
	}
	return r.update(ctx, id, func(_ context.Context, record *workspaceRecord) error {
		record.Spec.Name = name
		return nil
	})
}

func (r *WorkspaceRegistry) StopWorkspace(ctx context.Context, id string) (v1.Workspace, error) {
	return r.update(ctx, id, func(ctx context.Context, record *workspaceRecord) error {
		record.Stopped = true
		if record.ClaimUID != "" {
			return r.setWorkspaceMode(ctx, id, *record, workspaceSuspended)
		}
		_, err := Kubectl(ctx, Namespace, "delete", "sandboxes.agents.x-k8s.io", id, "--ignore-not-found", "--wait=false")
		return err
	})
}

func (r *WorkspaceRegistry) ReopenWorkspace(ctx context.Context, id string) (v1.Workspace, error) {
	return r.update(ctx, id, func(ctx context.Context, record *workspaceRecord) error {
		if record.ClaimUID != "" {
			if err := r.setWorkspaceMode(ctx, id, *record, PodPhaseRunning); err != nil {
				return err
			}
			record.Stopped = false
			return nil
		}
		box, err := workspaceGet[workspacePod](ctx, "get", "sandboxes.agents.x-k8s.io", id)
		switch {
		case IsNotFound(err):
			err = workspaceCreate(ctx, workspaceSandboxManifest(id, record.Spec))
		case err == nil && box.Metadata.DeletionTimestamp != "":
			return v1.ErrWorkspaceStopping
		}
		record.Stopped = false
		return err
	})
}

func (r *WorkspaceRegistry) update(ctx context.Context, id string, fn func(context.Context, *workspaceRecord) error) (v1.Workspace, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	pvc, record, err := r.workspaceReadRecord(ctx, id)
	if err != nil {
		return v1.Workspace{}, err
	}
	if err := fn(ctx, &record); err != nil {
		return v1.Workspace{}, err
	}
	raw, err := encodeWorkspaceRecord(record)
	if err != nil {
		return v1.Workspace{}, err
	}
	if _, err := Kubectl(ctx, Namespace, "annotate", "pvc", pvc.Metadata.Name, "--overwrite", workspaceAnnotation+"="+raw); err != nil {
		return v1.Workspace{}, err
	}
	return r.Workspace(ctx, id)
}

func encodeWorkspaceRecord(record workspaceRecord) (string, error) {
	raw, err := json.Marshal(record)
	if err != nil {
		return "", fmt.Errorf("encode workspace record: %w", err)
	}
	return string(raw), nil
}
