package cluster

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	v1 "github.com/tmih06/nightshift/api/v1"
)

type fakeAPIServer struct {
	mu           sync.Mutex
	rv           int
	workers      map[string]Worker
	leases       map[string]k8sLease
	nodes        map[string]string
	pageLimit    int // when > 0, overrides query limit for pagination tests
	oversizedGet bool
}

func newFakeAPIServer(t *testing.T) (*fakeAPIServer, *KubeClient) {
	t.Helper()
	f := &fakeAPIServer{
		workers: map[string]Worker{},
		leases:  map[string]k8sLease{},
		nodes:   map[string]string{},
	}
	ts := httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(ts.Close)
	kc := &KubeClient{
		api: &kubeAPI{
			baseURL: ts.URL,
			hc:      ts.Client(),
			readToken: func() ([]byte, error) {
				return []byte("test-token"), nil
			},
		},
	}
	return f, kc
}

func (f *fakeAPIServer) nextRV() string {
	f.rv++
	return strconv.Itoa(f.rv)
}

func (f *fakeAPIServer) serve(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer test-token" {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case r.URL.Path == workerAPIPath:
		f.serveWorkersCollection(w, r)
	case strings.HasPrefix(r.URL.Path, workerAPIPath+"/"):
		f.serveWorkerItem(w, r)
	case r.URL.Path == leaseAPIPath:
		f.serveLeaseCollection(w, r)
	case strings.HasPrefix(r.URL.Path, leaseAPIPath+"/"):
		f.serveLeaseItem(w, r)
	case strings.HasPrefix(r.URL.Path, "/api/v1/namespaces/"+Namespace+"/pods/"):
		f.servePod(w, r)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func writeTestJSON(w http.ResponseWriter, v any) {
	if err := json.NewEncoder(w).Encode(v); err != nil {
		w.WriteHeader(http.StatusInternalServerError)
	}
}

func (f *fakeAPIServer) serveWorkersCollection(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		if f.oversizedGet {
			if _, err := w.Write(bytes.Repeat([]byte("a"), maxAPIReply+1)); err != nil {
				w.WriteHeader(http.StatusInternalServerError)
			}
			return
		}
		names := make([]string, 0, len(f.workers))
		for k := range f.workers {
			names = append(names, k)
		}
		slices.Sort(names)
		start := 0
		if cont := r.URL.Query().Get("continue"); cont != "" {
			if idx, err := strconv.Atoi(cont); err == nil && idx >= 0 && idx <= len(names) {
				start = idx
			}
		}
		limit := len(names)
		if q := r.URL.Query().Get("limit"); q != "" {
			if n, err := strconv.Atoi(q); err == nil && n > 0 {
				limit = n
			}
		}
		if f.pageLimit > 0 && f.pageLimit < limit {
			limit = f.pageLimit
		}
		end := min(start+limit, len(names))
		items := make([]Worker, 0, end-start)
		for _, k := range names[start:end] {
			items = append(items, f.workers[k])
		}
		var list workerList
		list.Items = items
		if end < len(names) {
			list.Metadata.Continue = strconv.Itoa(end)
		}
		writeTestJSON(w, list)
	case http.MethodPost:
		var wk Worker
		if err := json.NewDecoder(r.Body).Decode(&wk); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if _, exists := f.workers[wk.Metadata.Name]; exists {
			w.WriteHeader(http.StatusConflict)
			return
		}
		// Match real Kubernetes CRD status subresource behavior: POST drops status.
		wk.Status = WorkerStatus{}
		wk.Metadata.ResourceVersion = f.nextRV()
		f.workers[wk.Metadata.Name] = wk
		w.WriteHeader(http.StatusCreated)
		writeTestJSON(w, wk)
	}
}

func (f *fakeAPIServer) serveWorkerItem(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, workerAPIPath+"/")
	name, sub, hasSub := strings.Cut(rest, "/")
	cur, ok := f.workers[name]
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	if hasSub && sub == "status" {
		switch r.Method {
		case http.MethodPatch:
			var ops []struct {
				Op    string       `json:"op"`
				Path  string       `json:"path"`
				Value WorkerStatus `json:"value"`
			}
			if err := json.NewDecoder(r.Body).Decode(&ops); err != nil || len(ops) != 1 || ops[0].Path != "/status" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			cur.Status = ops[0].Value
		case http.MethodPut:
			var next Worker
			if err := json.NewDecoder(r.Body).Decode(&next); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if next.Metadata.ResourceVersion != cur.Metadata.ResourceVersion {
				w.WriteHeader(http.StatusConflict)
				return
			}
			cur.Status = next.Status
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		cur.Metadata.ResourceVersion = f.nextRV()
		f.workers[name] = cur
		writeTestJSON(w, cur)
		return
	}
	switch r.Method {
	case http.MethodGet:
		writeTestJSON(w, cur)
	case http.MethodPatch:
		var patch struct {
			Metadata struct {
				ResourceVersion string `json:"resourceVersion"`
			} `json:"metadata"`
			Inbox        []WorkerInboxMessage   `json:"inbox"`
			SeenMessages []WorkerMessageReceipt `json:"seenMessages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&patch); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if patch.Metadata.ResourceVersion != "" && patch.Metadata.ResourceVersion != cur.Metadata.ResourceVersion {
			w.WriteHeader(http.StatusConflict)
			return
		}
		cur.Inbox = patch.Inbox
		if patch.SeenMessages != nil {
			cur.SeenMessages = patch.SeenMessages
		}
		cur.Metadata.ResourceVersion = f.nextRV()
		f.workers[name] = cur
		writeTestJSON(w, cur)
	case http.MethodDelete:
		delete(f.workers, name)
		w.WriteHeader(http.StatusOK)
	}
}

func (f *fakeAPIServer) serveLeaseCollection(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	var l k8sLease
	if err := json.NewDecoder(r.Body).Decode(&l); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if _, exists := f.leases[l.Metadata.Name]; exists {
		w.WriteHeader(http.StatusConflict)
		return
	}
	l.Metadata.ResourceVersion = f.nextRV()
	f.leases[l.Metadata.Name] = l
	w.WriteHeader(http.StatusCreated)
	writeTestJSON(w, l)
}

func (f *fakeAPIServer) serveLeaseItem(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimPrefix(r.URL.Path, leaseAPIPath+"/")
	cur, ok := f.leases[name]
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	switch r.Method {
	case http.MethodGet:
		writeTestJSON(w, cur)
	case http.MethodPut:
		var next k8sLease
		if err := json.NewDecoder(r.Body).Decode(&next); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if next.Metadata.ResourceVersion != cur.Metadata.ResourceVersion {
			w.WriteHeader(http.StatusConflict)
			return
		}
		next.Metadata.ResourceVersion = f.nextRV()
		f.leases[name] = next
		writeTestJSON(w, next)
	}
}

func (f *fakeAPIServer) servePod(w http.ResponseWriter, r *http.Request) {
	pod := strings.TrimPrefix(r.URL.Path, "/api/v1/namespaces/"+Namespace+"/pods/")
	node, ok := f.nodes[pod]
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	writeTestJSON(w, map[string]any{
		"spec": map[string]string{"nodeName": node},
	})
}

func TestKubeClientWorkersCRUDAndOptimisticConcurrency(t *testing.T) {
	f, kc := newFakeAPIServer(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)

	w := Worker{
		Metadata: WorkerMetadata{Name: "wk-1"},
		Spec: WorkerSpec{
			Source:         v1.RunSource{CloneURL: "https://github.com/acme/rocket.git"},
			Prompt:         "fix bug",
			Pool:           "ompig-slim-pool",
			TimeoutSeconds: 3600,
			Resident:       true,
		},
		Status: WorkerStatus{State: v1.RunQueued, CreatedAt: now, UpdatedAt: now},
	}
	created, ok, err := kc.CreateWorker(ctx, w)
	if err != nil || !ok {
		t.Fatalf("CreateWorker = %v, %v", ok, err)
	}
	if created.Status.State != v1.RunQueued {
		t.Errorf("initial status not initialized via /status subresource: %+v", created.Status)
	}
	// Duplicate creation returns created=false without error.
	if _, ok, err := kc.CreateWorker(ctx, w); err != nil || ok {
		t.Errorf("duplicate CreateWorker = %v, %v, want false, nil", ok, err)
	}

	// Patch inbox with current RV succeeds; stale RV returns Conflict.
	msg := WorkerInboxMessage{Seq: 1, ID: "m1", Text: "hello", CreatedAt: now}
	seen := []WorkerMessageReceipt{{ID: "old-0", Seq: 0, CreatedAt: now}}
	patched, err := kc.PatchWorkerInbox(ctx, "wk-1", created.Metadata.ResourceVersion, []WorkerInboxMessage{msg}, seen)
	if err != nil || len(patched.Inbox) != 1 || patched.Inbox[0].Seq != 1 || len(patched.SeenMessages) != 1 {
		t.Fatalf("PatchWorkerInbox = inbox:%+v seen:%+v, %v", patched.Inbox, patched.SeenMessages, err)
	}
	if _, err := kc.PatchWorkerInbox(ctx, "wk-1", created.Metadata.ResourceVersion, []WorkerInboxMessage{msg}, nil); !IsConflict(err) {
		t.Errorf("stale PatchWorkerInbox err = %v, want conflict", err)
	}

	// UpdateWorkerStatus enforces resourceVersion CAS and replaces entire /status.
	st := patched.Status
	st.State, st.Question = v1.RunWaiting, "need input?"
	if _, err := kc.UpdateWorkerStatus(ctx, "wk-1", created.Metadata.ResourceVersion, st); !IsConflict(err) {
		t.Errorf("stale UpdateWorkerStatus err = %v, want conflict", err)
	}
	waiting, err := kc.UpdateWorkerStatus(ctx, "wk-1", patched.Metadata.ResourceVersion, st)
	if err != nil {
		t.Fatal(err)
	}
	st = waiting.Status
	st.State, st.Question = v1.RunWorking, ""
	updated, err := kc.UpdateWorkerStatus(ctx, "wk-1", waiting.Metadata.ResourceVersion, st)
	if err != nil {
		t.Fatal(err)
	}
	if updated.Status.Question != "" || updated.Status.State != v1.RunWorking {
		t.Errorf("status after clearing question = %+v", updated.Status)
	}

	// ListWorkers excludes terminating workers.
	f.mu.Lock()
	f.workers["wk-del"] = Worker{Metadata: WorkerMetadata{Name: "wk-del", DeletionTimestamp: "2026-12-02T00:00:00Z"}}
	f.nodes["ompig-pod-1"] = "kind-worker2"
	f.mu.Unlock()

	list, err := kc.ListWorkers(ctx)
	if err != nil || len(list) != 1 || list[0].Metadata.Name != "wk-1" {
		t.Errorf("ListWorkers = %+v, %v", list, err)
	}
	node, err := kc.PodNode(ctx, "ompig-pod-1")
	if err != nil || node != "kind-worker2" {
		t.Errorf("PodNode = %q, %v", node, err)
	}
	if err := kc.DeleteWorker(ctx, "wk-1"); err != nil {
		t.Fatal(err)
	}
	if err := kc.DeleteWorker(ctx, "wk-1"); err != nil {
		t.Errorf("DeleteWorker on missing worker should ignore 404: %v", err)
	}
	if _, err := kc.GetWorker(ctx, "wk-1"); !IsNotFound(err) {
		t.Errorf("GetWorker after delete = %v, want IsNotFound", err)
	}
}

func TestKubeClientLeaseAcquireRenewTakeoverAndRelease(t *testing.T) {
	f, kc := newFakeAPIServer(t)
	ctx := context.Background()
	const leaseName = "nightshift-worker-controller"

	held, err := kc.AcquireOrRenewLease(ctx, leaseName, "pod-a", 15*time.Second)
	if err != nil || !held {
		t.Fatalf("pod-a initial acquire = %v, %v", held, err)
	}
	// Active lease blocks pod-b.
	held, err = kc.AcquireOrRenewLease(ctx, leaseName, "pod-b", 15*time.Second)
	if err != nil || held {
		t.Fatalf("pod-b acquire while pod-a active = %v, %v, want false", held, err)
	}
	// pod-a renews cleanly.
	held, err = kc.AcquireOrRenewLease(ctx, leaseName, "pod-a", 15*time.Second)
	if err != nil || !held {
		t.Fatalf("pod-a renew = %v, %v", held, err)
	}
	// pod-b cannot release pod-a's lease.
	if err := kc.ReleaseLease(ctx, leaseName, "pod-b"); err != nil {
		t.Fatal(err)
	}
	held, err = kc.AcquireOrRenewLease(ctx, leaseName, "pod-b", 15*time.Second)
	if err != nil || held {
		t.Fatalf("pod-b should still be blocked after releasing someone else's lease: %v, %v", held, err)
	}
	// Expire pod-a's lease; pod-b takes over.
	f.mu.Lock()
	l := f.leases[leaseName]
	past := formatMicroTime(time.Now().UTC().Add(-30 * time.Second))
	l.Spec.RenewTime = &past
	f.leases[leaseName] = l
	f.mu.Unlock()

	held, err = kc.AcquireOrRenewLease(ctx, leaseName, "pod-b", 15*time.Second)
	if err != nil || !held {
		t.Fatalf("pod-b takeover after expiry = %v, %v", held, err)
	}
	// pod-b releases; pod-a immediately acquires.
	if err := kc.ReleaseLease(ctx, leaseName, "pod-b"); err != nil {
		t.Fatal(err)
	}
	held, err = kc.AcquireOrRenewLease(ctx, leaseName, "pod-a", 15*time.Second)
	if err != nil || !held {
		t.Fatalf("pod-a acquire after release = %v, %v", held, err)
	}
}

func TestKubeClientListWorkersPaginatesContinueTokens(t *testing.T) {
	f, kc := newFakeAPIServer(t)
	f.mu.Lock()
	f.pageLimit = 2
	for i := range 5 {
		name := "wk-" + strconv.Itoa(i)
		w := Worker{Metadata: WorkerMetadata{Name: name}}
		if i == 2 {
			w.Metadata.DeletionTimestamp = "2026-12-02T00:00:00Z"
		}
		f.workers[name] = w
	}
	f.mu.Unlock()

	got, err := kc.ListWorkers(context.Background())
	if err != nil {
		t.Fatalf("ListWorkers paginated: %v", err)
	}
	if len(got) != 4 {
		t.Fatalf("ListWorkers len = %d, want 4 active workers across 3 pages", len(got))
	}
}

func TestKubeClientRejectsOversizedAPIReply(t *testing.T) {
	f, kc := newFakeAPIServer(t)
	f.mu.Lock()
	f.oversizedGet = true
	f.mu.Unlock()

	_, err := kc.ListWorkers(context.Background())
	if err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("ListWorkers oversized err = %v, want explicit size limit error", err)
	}
}
