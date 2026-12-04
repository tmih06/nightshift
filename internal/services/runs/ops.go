package runs

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sync"
	"time"

	"github.com/tmih06/nightshift/internal/services/checkout"
	"github.com/tmih06/nightshift/internal/services/cluster"
)

const (
	workerLeaseName = "nightshift-worker-controller"
	storeTimeout    = 30 * time.Second
)

// WorkerStore persists Worker custom resources.
type WorkerStore interface {
	List(ctx context.Context) ([]cluster.Worker, error)
	Get(ctx context.Context, name string) (cluster.Worker, error)
	Create(ctx context.Context, w cluster.Worker) (cluster.Worker, bool, error)
	PatchInbox(ctx context.Context, name, resourceVersion string, inbox []cluster.WorkerInboxMessage, seen []cluster.WorkerMessageReceipt) (cluster.Worker, error)
	UpdateStatus(ctx context.Context, name, resourceVersion string, status cluster.WorkerStatus) (cluster.Worker, error)
	Delete(ctx context.Context, name string) error
}

// LeaseStore coordinates single-leader reconciliation across replicas.
type LeaseStore interface {
	AcquireOrRenew(ctx context.Context, name, holder string, duration time.Duration) (bool, error)
	Release(ctx context.Context, name, holder string) error
}

// Ops is what a run does to the cluster: the checkout pipeline's steps, and
// what only a run needs. Live is the real thing; tests swap it.
type Ops struct {
	checkout.Ops
	CreateRunVolume       func(name, repo, branch string, record []byte) (created bool, err error)
	Records               func() (map[string][]byte, error)
	Save                  func(name string, record []byte) error
	Exec                  func(pod string, stdin []byte, args ...string) ([]byte, error)
	WorkerLinkToken       func(ctx context.Context, worker string) (string, error)
	EnsureWorkerLinkToken func(ctx context.Context, worker string) (string, error)
	DeleteLinkToken       func(ctx context.Context, worker string) error
	DeleteSandbox         func(name string) error
	DeleteVolume          func(name string) error

	// KeepVolume leaves a deleted run's volume behind with a tombstone, which
	// KeptVolume and KeptVolumes read back. TranscriptReader is a pod that has
	// a volume's state mounted when no sandbox does.
	KeepVolume             func(name string, tombstone []byte) error
	KeptVolume             func(name string) ([]byte, error)
	KeptVolumes            func() (map[string][]byte, error)
	TranscriptReader       func(ctx context.Context, volume, image string) (string, error)
	DeleteTranscriptReader func(volume string) error

	// Workers and Lease back runs with Worker CRs and leader election. When
	// Workers is nil, Manager adapts the legacy volume-annotation ops above.
	Workers  WorkerStore
	Lease    LeaseStore
	PodNode  func(pod string) (string, error)
	HolderID string
}

// Live is Ops against the cluster Nightshift points at.
func Live() Ops {
	kc := cluster.NewKubeClient()
	return Ops{
		Ops:                    checkout.Live(),
		KeepVolume:             cluster.KeepRunVolume,
		KeptVolume:             cluster.KeptRunVolume,
		KeptVolumes:            cluster.KeptRunVolumes,
		TranscriptReader:       cluster.TranscriptReader,
		DeleteTranscriptReader: cluster.DeleteTranscriptReader,
		CreateRunVolume:        cluster.CreateRunVolume,
		Records:                cluster.RunRecords,
		Save:                   cluster.SaveRunRecord,
		Exec:                   cluster.ExecInPod,
		DeleteSandbox:          cluster.DeleteSandbox,
		DeleteVolume:           cluster.DeleteVolume,
		Workers:                &clusterWorkerStore{kc: kc},
		Lease:                  &clusterLeaseStore{kc: kc},
		WorkerLinkToken:        kc.GetWorkerLinkToken,
		EnsureWorkerLinkToken:  kc.EnsureWorkerLinkToken,
		DeleteLinkToken:        kc.DeleteWorkerLinkToken,
		PodNode: func(pod string) (string, error) {
			ctx, cancel := context.WithTimeout(context.Background(), storeTimeout)
			defer cancel()
			node, err := kc.PodNode(ctx, pod)
			if err != nil {
				return "", fmt.Errorf("read node of pod %s: %w", pod, err)
			}
			return node, nil
		},
		HolderID: defaultHolderID(),
	}
}

func defaultHolderID() string {
	host, err := os.Hostname()
	if err != nil || host == "" {
		host = "nightshiftd"
	}
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		return host
	}
	return host + "-" + hex.EncodeToString(b[:])
}

type clusterWorkerStore struct {
	kc *cluster.KubeClient
}

func (s *clusterWorkerStore) WatchWorkerChanges(ctx context.Context, after string, send func(cluster.WorkerChange) error) error {
	if err := s.kc.WatchWorkerChanges(ctx, after, send); err != nil {
		return fmt.Errorf("watch Worker resources: %w", err)
	}
	return nil
}

func (s *clusterWorkerStore) List(ctx context.Context) ([]cluster.Worker, error) {
	items, err := s.kc.ListWorkers(ctx)
	if err != nil {
		return nil, fmt.Errorf("list workers: %w", err)
	}
	return items, nil
}

func (s *clusterWorkerStore) Get(ctx context.Context, name string) (cluster.Worker, error) {
	w, err := s.kc.GetWorker(ctx, name)
	if err != nil {
		return cluster.Worker{}, fmt.Errorf("get worker %s: %w", name, err)
	}
	return w, nil
}

func (s *clusterWorkerStore) Create(ctx context.Context, w cluster.Worker) (cluster.Worker, bool, error) {
	created, ok, err := s.kc.CreateWorker(ctx, w)
	if err != nil {
		return cluster.Worker{}, false, fmt.Errorf("create worker %s: %w", w.Metadata.Name, err)
	}
	return created, ok, nil
}

func (s *clusterWorkerStore) PatchInbox(
	ctx context.Context,
	name, resourceVersion string,
	inbox []cluster.WorkerInboxMessage,
	seen []cluster.WorkerMessageReceipt,
) (cluster.Worker, error) {
	w, err := s.kc.PatchWorkerInbox(ctx, name, resourceVersion, inbox, seen)
	if err != nil {
		return cluster.Worker{}, fmt.Errorf("patch inbox of %s: %w", name, err)
	}
	return w, nil
}

func (s *clusterWorkerStore) UpdateStatus(ctx context.Context, name, resourceVersion string, status cluster.WorkerStatus) (cluster.Worker, error) {
	w, err := s.kc.UpdateWorkerStatus(ctx, name, resourceVersion, status)
	if err != nil {
		return cluster.Worker{}, fmt.Errorf("update status of %s: %w", name, err)
	}
	return w, nil
}

func (s *clusterWorkerStore) Delete(ctx context.Context, name string) error {
	if err := s.kc.DeleteWorker(ctx, name); err != nil {
		return fmt.Errorf("delete worker %s: %w", name, err)
	}
	return nil
}

type clusterLeaseStore struct {
	kc *cluster.KubeClient
}

func (s *clusterLeaseStore) AcquireOrRenew(ctx context.Context, name, holder string, duration time.Duration) (bool, error) {
	held, err := s.kc.AcquireOrRenewLease(ctx, name, holder, duration)
	if err != nil {
		return false, fmt.Errorf("acquire lease %s: %w", name, err)
	}
	return held, nil
}

func (s *clusterLeaseStore) Release(ctx context.Context, name, holder string) error {
	if err := s.kc.ReleaseLease(ctx, name, holder); err != nil {
		return fmt.Errorf("release lease %s: %w", name, err)
	}
	return nil
}

// alwaysLeaderLease grants leadership unconditionally for single-process tests
// and the legacy volume-annotation adapter.
type alwaysLeaderLease struct{}

func (alwaysLeaderLease) AcquireOrRenew(context.Context, string, string, time.Duration) (bool, error) {
	return true, nil
}

func (alwaysLeaderLease) Release(context.Context, string, string) error { return nil }

// legacyWorkerStore adapts the original PVC-annotation Ops so existing callers
// and tests keep working through the Worker model.
type legacyWorkerStore struct {
	ops Ops

	mu      sync.Mutex
	workers map[string]cluster.Worker
}

func newLegacyWorkerStore(ops Ops) *legacyWorkerStore {
	return &legacyWorkerStore{ops: ops, workers: map[string]cluster.Worker{}}
}

func (s *legacyWorkerStore) List(_ context.Context) ([]cluster.Worker, error) {
	records, err := s.ops.Records()
	if err != nil {
		return nil, fmt.Errorf("read the runs: %w", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]cluster.Worker, 0, len(records))
	for name, raw := range records {
		var rec record
		if err := json.Unmarshal(raw, &rec); err != nil || rec.Run.ID != name {
			continue
		}
		w := workerFromRecord(rec)
		if existing, ok := s.workers[name]; ok && existing.Spec.Prompt != "" {
			w.Spec.Prompt = existing.Spec.Prompt
			w.Inbox = existing.Inbox
			w.SeenMessages = existing.SeenMessages
		}
		s.workers[name] = w
		out = append(out, w)
	}
	return out, nil
}

func (s *legacyWorkerStore) Get(_ context.Context, name string) (cluster.Worker, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	w, ok := s.workers[name]
	if !ok {
		return cluster.Worker{}, errors.New("(NotFound)")
	}
	return w, nil
}

func (s *legacyWorkerStore) Create(_ context.Context, w cluster.Worker) (cluster.Worker, bool, error) {
	rec := record{Run: workerToRun(w), Digest: w.Spec.Digest}
	raw, err := json.Marshal(rec)
	if err != nil {
		return cluster.Worker{}, false, fmt.Errorf("record the run: %w", err)
	}
	id, src := w.Metadata.Name, w.Spec.Source
	created, err := s.ops.CreateRunVolume(id, src.RepoPath(), branchOf(id, src), raw)
	if err != nil {
		return cluster.Worker{}, false, fmt.Errorf("keep the run: %w", err)
	}
	if !created {
		return cluster.Worker{}, false, nil
	}
	s.mu.Lock()
	s.workers[id] = w
	s.mu.Unlock()
	return w, true, nil
}

func (s *legacyWorkerStore) PatchInbox(
	_ context.Context,
	name, _ string,
	inbox []cluster.WorkerInboxMessage,
	seen []cluster.WorkerMessageReceipt,
) (cluster.Worker, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	w, ok := s.workers[name]
	if !ok {
		return cluster.Worker{}, errors.New("(NotFound)")
	}
	w.Inbox = append([]cluster.WorkerInboxMessage(nil), inbox...)
	w.SeenMessages = append([]cluster.WorkerMessageReceipt(nil), seen...)
	s.workers[name] = w
	return w, nil
}

func (s *legacyWorkerStore) UpdateStatus(_ context.Context, name, _ string, st cluster.WorkerStatus) (cluster.Worker, error) {
	s.mu.Lock()
	w, ok := s.workers[name]
	if !ok {
		s.mu.Unlock()
		return cluster.Worker{}, errors.New("(NotFound)")
	}
	w.Status = st
	s.workers[name] = w
	rec := record{Run: workerToRun(w), Digest: w.Spec.Digest}
	s.mu.Unlock()

	raw, err := json.Marshal(rec)
	if err != nil {
		return w, fmt.Errorf("marshal run record: %w", err)
	}
	if err := s.ops.Save(name, raw); err != nil {
		return w, fmt.Errorf("save run record: %w", err)
	}
	return w, nil
}

func (s *legacyWorkerStore) Delete(_ context.Context, name string) error {
	s.mu.Lock()
	delete(s.workers, name)
	s.mu.Unlock()
	return nil
}

func workerFromRecord(rec record) cluster.Worker {
	r := rec.Run
	return cluster.Worker{
		Metadata: cluster.WorkerMetadata{Name: r.ID},
		Spec: cluster.WorkerSpec{
			Parent:         r.Parent,
			Name:           r.Name,
			Source:         r.Source,
			Pool:           r.Pool,
			Model:          r.Model,
			ExternalRef:    r.ExternalRef,
			TimeoutSeconds: r.TimeoutSeconds,
			Resident:       r.Resident,
			Digest:         rec.Digest,
		},
		Status: cluster.WorkerStatus{
			State:     r.State,
			Sandbox:   r.Sandbox,
			Turn:      r.Turn,
			Question:  r.Question,
			Report:    r.Report,
			Progress:  r.Progress,
			Branch:    r.Branch,
			DiffStat:  r.DiffStat,
			Node:      r.Node,
			Error:     r.Error,
			ExitCode:  r.ExitCode,
			Output:    r.Output,
			CreatedAt: r.CreatedAt,
			UpdatedAt: r.UpdatedAt,
			StartedAt: r.StartedAt,
		},
	}
}
