package cluster

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	v1 "github.com/tmih06/nightshift/api/v1"
)

const (
	WorkerAPIVersion = "nightshift.dev/v1alpha1"
	WorkerKind       = "Worker"

	workerResource = "workers.nightshift.dev"
	workerAPIPath  = "/apis/nightshift.dev/v1alpha1/namespaces/" + Namespace + "/workers"
)

// WorkerMetadata is the Kubernetes metadata of a Worker resource.
type WorkerMetadata struct {
	Name              string            `json:"name"`
	Namespace         string            `json:"namespace,omitempty"`
	ResourceVersion   string            `json:"resourceVersion,omitempty"`
	UID               string            `json:"uid,omitempty"`
	DeletionTimestamp string            `json:"deletionTimestamp,omitempty"`
	Labels            map[string]string `json:"labels,omitempty"`
}

// WorkerSpec is the immutable assignment of a Worker resource.
type WorkerSpec struct {
	Parent         string       `json:"parent,omitempty"`
	Name           string       `json:"name,omitempty"`
	Source         v1.RunSource `json:"source"`
	Prompt         string       `json:"prompt"`
	Pool           string       `json:"pool"`
	Model          string       `json:"model,omitempty"`
	ExternalRef    string       `json:"externalRef,omitempty"`
	IdempotencyKey string       `json:"idempotencyKey,omitempty"`
	TimeoutSeconds int          `json:"timeoutSeconds"`
	Resident       bool         `json:"resident,omitempty"`
	Digest         string       `json:"digest,omitempty"`
}

// WorkerInboxMessage is one sequenced message queued for a resident worker.
type WorkerInboxMessage struct {
	Seq       int64     `json:"seq"`
	ID        string    `json:"id,omitempty"`
	Text      string    `json:"text"`
	CreatedAt time.Time `json:"createdAt"`
}

// WorkerStatus is the controller-owned status subresource of a Worker.
type WorkerStatus struct {
	State        string          `json:"state,omitempty"`
	Sandbox      string          `json:"sandbox,omitempty"`
	Turn         int             `json:"turn,omitempty"`
	Question     string          `json:"question,omitempty"`
	Report       string          `json:"report,omitempty"`
	Progress     *v1.RunProgress `json:"progress,omitempty"`
	Branch       string          `json:"branch,omitempty"`
	DiffStat     string          `json:"diffStat,omitempty"`
	Node         string          `json:"node,omitempty"`
	Error        string          `json:"error,omitempty"`
	ExitCode     *int            `json:"exitCode,omitempty"`
	Output       string          `json:"output,omitempty"`
	CreatedAt    time.Time       `json:"createdAt,omitempty"`
	UpdatedAt    time.Time       `json:"updatedAt,omitempty"`
	StartedAt    *time.Time      `json:"startedAt,omitempty"`
	DeliveredSeq int64           `json:"deliveredSeq,omitempty"`
	EventsOffset int64           `json:"eventsOffset,omitempty"`
}

// Worker is a workers.nightshift.dev custom resource.
type Worker struct {
	APIVersion string               `json:"apiVersion,omitempty"`
	Kind       string               `json:"kind,omitempty"`
	Metadata   WorkerMetadata       `json:"metadata"`
	Spec       WorkerSpec           `json:"spec"`
	Inbox      []WorkerInboxMessage `json:"inbox,omitempty"`
	Status     WorkerStatus         `json:"status,omitempty"`
}

type workerList struct {
	Items []Worker `json:"items"`
}

// ListWorkers returns all active Worker resources in Nightshift's namespace.
func (c *KubeClient) ListWorkers(ctx context.Context) ([]Worker, error) {
	ctx, cancel := boundedCtx(ctx)
	defer cancel()
	raw, err := c.fetchWorkersRaw(ctx)
	if err != nil {
		return nil, err
	}
	var list workerList
	if err := json.Unmarshal(raw, &list); err != nil {
		return nil, fmt.Errorf("parse workers: %w", err)
	}
	out := make([]Worker, 0, len(list.Items))
	for i := range list.Items {
		if list.Items[i].Metadata.DeletionTimestamp == "" {
			out = append(out, list.Items[i])
		}
	}
	return out, nil
}

func (c *KubeClient) fetchWorkersRaw(ctx context.Context) ([]byte, error) {
	if c.api == nil {
		return kubectlIn(ctx, Namespace, nil, []string{kubectlGet, workerResource, "-o", kubectlJSON})
	}
	status, raw, err := c.api.request(ctx, http.MethodGet, workerAPIPath, "", nil)
	if err != nil {
		return nil, err
	}
	if status >= 300 {
		return nil, newStatusError("list workers", status, raw)
	}
	return raw, nil
}

// GetWorker fetches one Worker by name.
func (c *KubeClient) GetWorker(ctx context.Context, name string) (Worker, error) {
	ctx, cancel := boundedCtx(ctx)
	defer cancel()
	raw, err := c.fetchWorkerRaw(ctx, name)
	if err != nil {
		return Worker{}, err
	}
	return decodeWorker(name, raw)
}

func (c *KubeClient) fetchWorkerRaw(ctx context.Context, name string) ([]byte, error) {
	if c.api == nil {
		return kubectlIn(ctx, Namespace, nil, []string{kubectlGet, workerResource, name, "-o", kubectlJSON})
	}
	status, raw, err := c.api.request(ctx, http.MethodGet, workerItemPath(name), "", nil)
	if err != nil {
		return nil, err
	}
	if status >= 300 {
		return nil, newStatusError("get worker "+name, status, raw)
	}
	return raw, nil
}

// CreateWorker creates a Worker resource. When one already exists with the same
// name, it returns (Worker{}, false, nil). If w.Status.State is set, it also
// initializes the /status subresource.
func (c *KubeClient) CreateWorker(ctx context.Context, w Worker) (Worker, bool, error) {
	ctx, cancel := boundedCtx(ctx)
	defer cancel()
	initStatus := w.Status
	w.APIVersion = WorkerAPIVersion
	w.Kind = WorkerKind
	w.Metadata.Namespace = Namespace

	created, ok, err := c.postWorker(ctx, w)
	if err != nil || !ok {
		return Worker{}, ok, err
	}
	if initStatus.State == "" || created.Status.State != "" {
		return created, true, nil
	}
	updated, err := c.initWorkerStatus(ctx, created, initStatus)
	if err == nil {
		return updated, true, nil
	}
	if IsConflict(err) {
		if fresh, getErr := c.GetWorker(ctx, created.Metadata.Name); getErr == nil {
			return fresh, true, nil
		}
	}
	return created, true, fmt.Errorf("initialize status of %s: %w", created.Metadata.Name, err)
}

// initWorkerStatus writes the initial /status using created's resourceVersion
// so it cannot clobber a concurrent controller transition.
func (c *KubeClient) initWorkerStatus(ctx context.Context, created Worker, st WorkerStatus) (Worker, error) {
	if c.api != nil && created.Metadata.ResourceVersion != "" {
		putObj := created
		putObj.APIVersion = WorkerAPIVersion
		putObj.Kind = WorkerKind
		putObj.Metadata.Namespace = Namespace
		putObj.Status = st
		status, raw, err := c.api.request(ctx, http.MethodPut, workerItemPath(created.Metadata.Name)+"/status", contentTypeJSON, putObj)
		if err != nil {
			return Worker{}, err
		}
		if status >= 300 {
			return Worker{}, newStatusError("initialize worker status "+created.Metadata.Name, status, raw)
		}
		return decodeWorker(created.Metadata.Name, raw)
	}
	return c.UpdateWorkerStatus(ctx, created.Metadata.Name, st)
}

func (c *KubeClient) postWorker(ctx context.Context, w Worker) (Worker, bool, error) {
	if c.api != nil {
		status, raw, err := c.api.request(ctx, http.MethodPost, workerAPIPath, contentTypeJSON, w)
		if err != nil {
			return Worker{}, false, err
		}
		if status == http.StatusConflict {
			return Worker{}, false, nil
		}
		if status >= 300 {
			return Worker{}, false, newStatusError("create worker "+w.Metadata.Name, status, raw)
		}
		created, err := decodeWorker(w.Metadata.Name, raw)
		return created, true, err
	}
	payload, err := json.Marshal(w)
	if err != nil {
		return Worker{}, false, fmt.Errorf("encode worker %s: %w", w.Metadata.Name, err)
	}
	raw, err := kubectlIn(ctx, Namespace, payload, []string{"create", "-f", "-", "-o", kubectlJSON})
	if err != nil {
		if IsConflict(err) {
			return Worker{}, false, nil
		}
		return Worker{}, false, err
	}
	created, err := decodeWorker(w.Metadata.Name, raw)
	return created, true, err
}

// PatchWorkerInbox replaces a Worker's inbox using optimistic concurrency on
// resourceVersion so concurrent writers retry instead of overwriting each other.
func (c *KubeClient) PatchWorkerInbox(ctx context.Context, name, resourceVersion string, inbox []WorkerInboxMessage) (Worker, error) {
	ctx, cancel := boundedCtx(ctx)
	defer cancel()
	patch := map[string]any{"inbox": inbox}
	if resourceVersion != "" {
		patch["metadata"] = map[string]string{"resourceVersion": resourceVersion}
	}
	if c.api != nil {
		status, raw, err := c.api.request(ctx, http.MethodPatch, workerItemPath(name), contentTypeMerge, patch)
		if err != nil {
			return Worker{}, err
		}
		if status >= 300 {
			return Worker{}, newStatusError("patch worker inbox "+name, status, raw)
		}
		return decodeWorker(name, raw)
	}
	payload, err := json.Marshal(patch)
	if err != nil {
		return Worker{}, fmt.Errorf("encode inbox patch %s: %w", name, err)
	}
	raw, err := kubectlIn(ctx, Namespace, payload, []string{
		"patch", workerResource, name, "--type=merge", "--patch-file=/dev/stdin", "-o", kubectlJSON,
	})
	if err != nil {
		return Worker{}, err
	}
	return decodeWorker(name, raw)
}

// UpdateWorkerStatus replaces the /status subresource of a Worker atomically,
// clearing omitted optional fields without touching spec or inbox.
func (c *KubeClient) UpdateWorkerStatus(ctx context.Context, name string, st WorkerStatus) (Worker, error) {
	ctx, cancel := boundedCtx(ctx)
	defer cancel()
	ops := []map[string]any{{"op": "add", "path": "/status", "value": st}}
	if c.api != nil {
		status, raw, err := c.api.request(ctx, http.MethodPatch, workerItemPath(name)+"/status", contentTypeJSONPatch, ops)
		if err != nil {
			return Worker{}, err
		}
		if status >= 300 {
			return Worker{}, newStatusError("update worker status "+name, status, raw)
		}
		return decodeWorker(name, raw)
	}
	payload, err := json.Marshal(ops)
	if err != nil {
		return Worker{}, fmt.Errorf("encode status patch %s: %w", name, err)
	}
	raw, err := kubectlIn(ctx, Namespace, payload, []string{
		"patch", workerResource, name, "--subresource=status", "--type=json", "--patch-file=/dev/stdin", "-o", kubectlJSON,
	})
	if err != nil {
		return Worker{}, err
	}
	return decodeWorker(name, raw)
}

// DeleteWorker deletes a Worker by name, ignoring NotFound.
func (c *KubeClient) DeleteWorker(ctx context.Context, name string) error {
	ctx, cancel := boundedCtx(ctx)
	defer cancel()
	if c.api != nil {
		status, raw, err := c.api.request(ctx, http.MethodDelete, workerItemPath(name), "", nil)
		if err != nil {
			return err
		}
		if status == http.StatusNotFound {
			return nil
		}
		if status >= 300 {
			return newStatusError("delete worker "+name, status, raw)
		}
		return nil
	}
	_, err := kubectlIn(ctx, Namespace, nil, []string{"delete", workerResource, name, "--ignore-not-found"})
	return err
}

// PodNode returns the Kubernetes node name scheduled for pod in Nightshift's
// namespace.
func (c *KubeClient) PodNode(ctx context.Context, pod string) (string, error) {
	ctx, cancel := boundedCtx(ctx)
	defer cancel()
	if c.api != nil {
		path := "/api/v1/namespaces/" + Namespace + "/pods/" + url.PathEscape(pod)
		status, raw, err := c.api.request(ctx, http.MethodGet, path, "", nil)
		if err != nil {
			return "", err
		}
		if status >= 300 {
			return "", newStatusError("get pod "+pod, status, raw)
		}
		var p struct {
			Spec struct {
				NodeName string `json:"nodeName"`
			} `json:"spec"`
		}
		if err := json.Unmarshal(raw, &p); err != nil {
			return "", fmt.Errorf("parse pod %s: %w", pod, err)
		}
		return p.Spec.NodeName, nil
	}
	out, err := kubectlIn(ctx, Namespace, nil, []string{kubectlGet, "pod", pod, "-o", "jsonpath={.spec.nodeName}"})
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

func workerItemPath(name string) string {
	return workerAPIPath + "/" + url.PathEscape(name)
}

func decodeWorker(name string, raw []byte) (Worker, error) {
	var w Worker
	if err := json.Unmarshal(raw, &w); err != nil {
		return Worker{}, fmt.Errorf("parse worker %s: %w", name, err)
	}
	return w, nil
}
