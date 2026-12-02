package runs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	v1 "github.com/tmih06/nightshift/api/v1"
	"github.com/tmih06/nightshift/internal/services/checkout"
	"github.com/tmih06/nightshift/internal/services/cluster"
	"github.com/tmih06/nightshift/internal/services/session"
)

// fakeWorkerStore is an in-memory WorkerStore with resourceVersion concurrency.
type fakeWorkerStore struct {
	mu      sync.Mutex
	rv      int
	workers map[string]cluster.Worker
}

func newFakeWorkerStore() *fakeWorkerStore {
	return &fakeWorkerStore{workers: map[string]cluster.Worker{}}
}

func (s *fakeWorkerStore) nextRV() string {
	s.rv++
	return strconv.Itoa(s.rv)
}

func cloneWorker(w cluster.Worker) cluster.Worker {
	cp := w
	if w.Inbox != nil {
		cp.Inbox = append([]cluster.WorkerInboxMessage(nil), w.Inbox...)
	}
	if w.Status.ExitCode != nil {
		code := *w.Status.ExitCode
		cp.Status.ExitCode = &code
	}
	if w.Status.StartedAt != nil {
		ts := *w.Status.StartedAt
		cp.Status.StartedAt = &ts
	}
	if w.Status.Progress != nil {
		pr := *w.Status.Progress
		cp.Status.Progress = &pr
	}
	return cp
}

func (s *fakeWorkerStore) List(context.Context) ([]cluster.Worker, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]cluster.Worker, 0, len(s.workers))
	for k := range s.workers {
		out = append(out, cloneWorker(s.workers[k]))
	}
	return out, nil
}

func (s *fakeWorkerStore) Get(_ context.Context, name string) (cluster.Worker, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	w, ok := s.workers[name]
	if !ok {
		return cluster.Worker{}, errors.New("(NotFound)")
	}
	return cloneWorker(w), nil
}

func (s *fakeWorkerStore) Create(_ context.Context, w cluster.Worker) (cluster.Worker, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.workers[w.Metadata.Name]; exists {
		return cluster.Worker{}, false, nil
	}
	cp := cloneWorker(w)
	cp.Metadata.ResourceVersion = s.nextRV()
	s.workers[cp.Metadata.Name] = cp
	return cloneWorker(cp), true, nil
}

func (s *fakeWorkerStore) PatchInbox(_ context.Context, name, rv string, inbox []cluster.WorkerInboxMessage) (cluster.Worker, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	w, ok := s.workers[name]
	if !ok {
		return cluster.Worker{}, errors.New("(NotFound)")
	}
	if rv != "" && rv != w.Metadata.ResourceVersion {
		return cluster.Worker{}, errors.New("(Conflict)")
	}
	w.Inbox = append([]cluster.WorkerInboxMessage(nil), inbox...)
	w.Metadata.ResourceVersion = s.nextRV()
	s.workers[name] = w
	return cloneWorker(w), nil
}

func (s *fakeWorkerStore) UpdateStatus(_ context.Context, name string, st cluster.WorkerStatus) (cluster.Worker, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	w, ok := s.workers[name]
	if !ok {
		return cluster.Worker{}, errors.New("(NotFound)")
	}
	w.Status = st
	w.Metadata.ResourceVersion = s.nextRV()
	s.workers[name] = w
	return cloneWorker(w), nil
}

func (s *fakeWorkerStore) Delete(_ context.Context, name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.workers, name)
	return nil
}

// fakeLeaseStore enforces single-holder Lease semantics in memory.
type fakeLeaseStore struct {
	mu      sync.Mutex
	holder  string
	expires time.Time
}

func (l *fakeLeaseStore) AcquireOrRenew(_ context.Context, _, holder string, duration time.Duration) (bool, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	if l.holder == "" || l.holder == holder || !now.Before(l.expires) {
		l.holder = holder
		l.expires = now.Add(duration)
		return true, nil
	}
	return false, nil
}

func (l *fakeLeaseStore) Release(_ context.Context, _, holder string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.holder == holder {
		l.holder = ""
		l.expires = time.Time{}
	}
	return nil
}

// fakeResidentCluster simulates sandboxes, durable status, and control.jsonl.
type fakeResidentCluster struct {
	mu            sync.Mutex
	store         *fakeWorkerStore
	lease         *fakeLeaseStore
	sandboxes     map[string]string // workerID -> sandbox name
	volumes       map[string]bool
	cloned        map[string]bool
	statusJSON    map[string]string // sandbox -> durable status JSON
	branch        string
	diffStat      string
	node          string
	controlLog    map[string][]controlLine
	launchScripts map[string]string
	execCount     atomic.Int64
	connected     atomic.Bool
	deleted       []string
	holdClone     chan struct{}
}

func newFakeResidentCluster() *fakeResidentCluster {
	return &fakeResidentCluster{
		store:         newFakeWorkerStore(),
		lease:         &fakeLeaseStore{},
		sandboxes:     map[string]string{},
		volumes:       map[string]bool{},
		cloned:        map[string]bool{},
		statusJSON:    map[string]string{},
		branch:        "feat/worker",
		diffStat:      " 1 file changed, 10 insertions(+)",
		node:          "worker-node-1",
		controlLog:    map[string][]controlLine{},
		launchScripts: map[string]string{},
	}
}

func (c *fakeResidentCluster) ops(holder string, actorCounter *atomic.Int64) Ops {
	bump := func() {
		if actorCounter != nil {
			actorCounter.Add(1)
		}
	}
	return Ops{
		Ops: checkout.Ops{
			PoolTemplate: func(pool string) (string, error) {
				if pool == "ompig-slim-pool" {
					return "ompig-slim-template", nil
				}
				return "claude-code-template", nil
			},
			TemplatePod: func(string) (map[string]any, string, error) { return map[string]any{}, "img", nil },
			VolumeState: func(id string) (bool, bool, error) {
				c.mu.Lock()
				defer c.mu.Unlock()
				return c.volumes[id], c.cloned[id], nil
			},
			Clone: func(id, _, _ string, _ time.Duration, _ func(string)) error {
				bump()
				if c.holdClone != nil {
					<-c.holdClone
				}
				c.mu.Lock()
				c.cloned[id] = true
				c.mu.Unlock()
				return nil
			},
			CreateSandbox: func(_ string, _ map[string]any, id, _ string) (string, error) {
				bump()
				sbx := "sbx-" + id
				c.mu.Lock()
				c.sandboxes[id] = sbx
				c.mu.Unlock()
				return sbx, nil
			},
			WaitPod: func(string, time.Duration, func(string)) error { return nil },
			SandboxOn: func(id string) (string, error) {
				c.mu.Lock()
				defer c.mu.Unlock()
				return c.sandboxes[id], nil
			},
			Ensure: func(string) error { c.connected.Store(true); return nil },
			Send:   func(string, []session.Key) error { c.connected.Store(true); return nil },
		},
		CreateRunVolume: func(id, _, _ string, _ []byte) (bool, error) {
			bump()
			c.mu.Lock()
			defer c.mu.Unlock()
			if c.volumes[id] {
				return false, nil
			}
			c.volumes[id] = true
			return true, nil
		},
		Exec: func(pod string, stdin []byte, args ...string) ([]byte, error) {
			bump()
			return c.handleExec(pod, stdin, args...)
		},
		DeleteSandbox: func(name string) error {
			c.mu.Lock()
			defer c.mu.Unlock()
			for id, sbx := range c.sandboxes {
				if sbx == name {
					delete(c.sandboxes, id)
				}
			}
			c.deleted = append(c.deleted, "sandbox:"+name)
			return nil
		},
		DeleteVolume: func(name string) error {
			c.mu.Lock()
			defer c.mu.Unlock()
			delete(c.volumes, name)
			delete(c.cloned, name)
			c.deleted = append(c.deleted, "volume:"+name)
			return nil
		},
		Workers:  c.store,
		Lease:    c.lease,
		PodNode:  func(string) (string, error) { return c.node, nil },
		HolderID: holder,
	}
}

func (c *fakeResidentCluster) handleExec(pod string, stdin []byte, args ...string) ([]byte, error) {
	c.execCount.Add(1)
	last := args[len(args)-1]
	c.mu.Lock()
	defer c.mu.Unlock()
	if last == deliverScript {
		for _, line := range strings.Split(strings.TrimSpace(string(stdin)), "\n") {
			if line == "" {
				continue
			}
			var cl controlLine
			if err := json.Unmarshal([]byte(line), &cl); err != nil {
				return nil, err
			}
			c.controlLog[pod] = append(c.controlLog[pod], cl)
		}
		return nil, nil
	}
	if strings.Contains(last, residentStatusMarker) {
		st := c.statusJSON[pod]
		out := fmt.Sprintf("ALIVE\n%s\n%s\n%s\n%s\n%s\n%s\n",
			residentStatusMarker, st, residentBranchMarker, c.branch, residentDiffMarker, c.diffStat)
		return []byte(out), nil
	}
	if last == statusScript {
		return []byte("exit 0\nok\n"), nil
	}
	if len(args) >= 2 {
		c.launchScripts[pod] = args[len(args)-2]
	}
	return nil, nil
}

func (c *fakeResidentCluster) setStatus(t *testing.T, pod string, statusObj map[string]any) {
	t.Helper()
	raw, err := json.Marshal(statusObj)
	if err != nil {
		t.Fatal(err)
	}
	c.mu.Lock()
	c.statusJSON[pod] = string(raw)
	c.mu.Unlock()
}

func newTestController(t *testing.T, c *fakeResidentCluster, holder string, counter *atomic.Int64) *Manager {
	t.Helper()
	m := NewManager(c.ops(holder, counter))
	m.poll = 5 * time.Millisecond
	m.leaseDuration = 80 * time.Millisecond
	m.leaseRenew = 15 * time.Millisecond
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		m.Close(ctx)
	})
	return m
}

func residentReq(parent, name string) v1.RunRequest {
	return v1.RunRequest{
		Source:   v1.RunSource{CloneURL: "https://github.com/acme/rocket.git", Branch: "feat/worker"},
		Prompt:   "implement the feature",
		Pool:     "ompig-slim-pool",
		Model:    "anthropic/claude-sonnet-5-5",
		Parent:   parent,
		Name:     name,
		Resident: true,
	}
}

func TestStartingAResidentWorkerHoldsNoConnectionOpen(t *testing.T) {
	c := newFakeResidentCluster()
	m := newTestController(t, c, "ctrl-1", nil)
	m.Resume()

	run, err := m.Create(residentReq("lead-1", "w1"))
	if err != nil {
		t.Fatal(err)
	}
	until(t, m, run.ID, inState(v1.RunWorking))
	if c.connected.Load() {
		t.Error("resident worker opened a persistent session connection into its sandbox")
	}
	c.mu.Lock()
	script := c.launchScripts["sbx-"+run.ID]
	c.mu.Unlock()
	if !strings.Contains(script, "ompig-slim durable run --resident") {
		t.Errorf("launch script missing resident command: %q", script)
	}
}

func TestPostingSameMessageIDTwiceYieldsOneSeq(t *testing.T) {
	c := newFakeResidentCluster()
	m := newTestController(t, c, "ctrl-1", nil)

	run, err := m.Create(residentReq("lead-1", "dedup"))
	if err != nil {
		t.Fatal(err)
	}
	first, err := m.Message(run.ID, v1.RunMessageRequest{Text: "add unit tests", ID: "msg-abc"})
	if err != nil {
		t.Fatal(err)
	}
	second, err := m.Message(run.ID, v1.RunMessageRequest{Text: "add unit tests", ID: "msg-abc"})
	if err != nil {
		t.Fatal(err)
	}
	if first.Seq != 1 || second.Seq != first.Seq {
		t.Fatalf("first=%+v second=%+v, want identical Seq 1", first, second)
	}
	third, err := m.Message(run.ID, v1.RunMessageRequest{Text: "also check docs", ID: "msg-def"})
	if err != nil || third.Seq != 2 {
		t.Fatalf("third=%+v, %v, want Seq 2", third, err)
	}
	w, err := c.store.Get(context.Background(), run.ID)
	if err != nil || len(w.Inbox) != 2 {
		t.Fatalf("inbox len = %d, %v, want 2", len(w.Inbox), err)
	}

	// Non-resident run refuses messages.
	plainReq := request()
	plainReq.Pool = "claude-code-pool"
	plain, err := m.Create(plainReq)
	if err != nil {
		t.Fatal(err)
	}
	var inv *checkout.InvalidError
	if _, err := m.Message(plain.ID, v1.RunMessageRequest{Text: "hi"}); !errors.As(err, &inv) {
		t.Errorf("messaging non-resident run err = %v, want InvalidError", err)
	}
}

func TestIdleWorkersSpawnNoStatusExecs(t *testing.T) {
	c := newFakeResidentCluster()
	now := time.Now().UTC()
	for i := range 10 {
		id := fmt.Sprintf("wk-idle-%d", i)
		w := cluster.Worker{
			Metadata: cluster.WorkerMetadata{Name: id},
			Spec: cluster.WorkerSpec{
				Source:         v1.RunSource{CloneURL: "https://github.com/acme/rocket.git"},
				Prompt:         "work",
				Pool:           "ompig-slim-pool",
				Model:          "anthropic/claude-sonnet-5-5",
				TimeoutSeconds: 3600,
				Resident:       true,
			},
			Inbox: []cluster.WorkerInboxMessage{{Seq: 1, ID: "done-1", Text: "initial", CreatedAt: now}},
			Status: cluster.WorkerStatus{
				State:        v1.RunWaiting,
				Sandbox:      "sbx-" + id,
				Turn:         1,
				DeliveredSeq: 1,
				CreatedAt:    now,
				UpdatedAt:    now,
			},
		}
		if _, _, err := c.store.Create(context.Background(), w); err != nil {
			t.Fatal(err)
		}
	}

	m := newTestController(t, c, "ctrl-idle", nil)
	m.Resume()

	// Wait across many poll intervals (poll=5ms).
	timer := time.NewTimer(80 * time.Millisecond)
	defer timer.Stop()
	<-timer.C

	if got := c.execCount.Load(); got != 0 {
		t.Errorf("10 idle waiting workers triggered %d execs, want 0", got)
	}
}

func TestTwoControllersOnlyLeaseHolderActsAndFailoverResumes(t *testing.T) {
	c := newFakeResidentCluster()
	var acts1, acts2, acts3 atomic.Int64

	c1 := newTestController(t, c, "replica-1", &acts1)
	c2 := newTestController(t, c, "replica-2", &acts2)

	// Start c1 first so it wins the Lease, then start c2 as standby.
	c1.Resume()
	deadline := time.Now().Add(2 * time.Second)
	for !c1.isLeader.Load() && time.Now().Before(deadline) {
		pause(context.Background(), 5*time.Millisecond)
	}
	if !c1.isLeader.Load() {
		t.Fatal("replica-1 did not acquire Lease")
	}
	c2.Resume()
	pause(context.Background(), 40*time.Millisecond)
	if c2.isLeader.Load() {
		t.Fatal("replica-2 acquired Lease while replica-1 held it")
	}

	// Create a resident worker through the NON-leader replica-2.
	req := residentReq("lead-1", "failover")
	run, err := c2.Create(req)
	if err != nil {
		t.Fatal(err)
	}
	sbx := "sbx-" + run.ID
	c.setStatus(t, sbx, map[string]any{
		"turn":     1,
		"waiting":  true,
		"report":   "turn 1 finished",
		"last_seq": 0,
	})

	// Replica-1 (leader) reconciles it to waiting; replica-2 never acts on the cluster.
	got := until(t, c2, run.ID, inState(v1.RunWaiting))
	if got.Turn != 1 || got.Report != "turn 1 finished" {
		t.Errorf("turn 1 state = %+v", got)
	}
	if acts1.Load() == 0 {
		t.Error("leader replica-1 performed 0 actions")
	}
	if acts2.Load() != 0 {
		t.Errorf("standby replica-2 performed %d actions while not holding Lease", acts2.Load())
	}

	// Shut down leader replica-1; replica-2 must take over the Lease and process turn 2.
	closeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	c1.Close(closeCtx)
	cancel()

	if _, err := c2.Message(run.ID, v1.RunMessageRequest{Text: "continue to turn 2", ID: "m-2"}); err != nil {
		t.Fatal(err)
	}
	c.setStatus(t, sbx, map[string]any{
		"turn":     2,
		"waiting":  true,
		"report":   "turn 2 by replica-2",
		"last_seq": 1,
	})
	got = until(t, c2, run.ID, func(r v1.Run) bool { return r.State == v1.RunWaiting && r.Turn == 2 })
	if got.Report != "turn 2 by replica-2" {
		t.Errorf("after failover to replica-2: %+v", got)
	}
	if acts2.Load() == 0 {
		t.Error("replica-2 performed 0 actions after taking over Lease")
	}

	// Shut down replica-2 and boot a fresh replica-3 from scratch: resumes from Worker objects alone.
	closeCtx2, cancel2 := context.WithTimeout(context.Background(), 5*time.Second)
	c2.Close(closeCtx2)
	cancel2()

	c3 := newTestController(t, c, "replica-3", &acts3)
	c3.Resume()
	if _, err := c3.Message(run.ID, v1.RunMessageRequest{Text: "turn 3", ID: "m-3"}); err != nil {
		t.Fatal(err)
	}
	c.setStatus(t, sbx, map[string]any{
		"turn":     3,
		"waiting":  true,
		"report":   "turn 3 by fresh replica-3",
		"last_seq": 2,
	})
	got = until(t, c3, run.ID, func(r v1.Run) bool { return r.State == v1.RunWaiting && r.Turn == 3 })
	if got.Report != "turn 3 by fresh replica-3" {
		t.Errorf("after fresh start of replica-3: %+v", got)
	}
}

func TestResidentWorkerLifecycleAndMultiTurn(t *testing.T) {
	c := newFakeResidentCluster()
	m := newTestController(t, c, "ctrl-life", nil)
	m.Resume()

	req := residentReq("lead-42", "auth")
	run, err := m.Create(req)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(run.ID, "wk-") {
		t.Errorf("named worker ID = %q, want wk- prefix", run.ID)
	}
	// Repeating the same (parent, name) with same spec returns the same Worker.
	again, err := m.Create(req)
	if err != nil || again.ID != run.ID {
		t.Fatalf("idempotent create = %+v, %v, want %s", again, err, run.ID)
	}
	// Different spec under same (parent, name) is a conflict.
	different := req
	different.Prompt = "something different"
	var conflict *checkout.ConflictError
	if _, err := m.Create(different); !errors.As(err, &conflict) {
		t.Errorf("conflicting spec under same (parent, name) = %v, want ConflictError", err)
	}

	sbx := "sbx-" + run.ID
	c.setStatus(t, sbx, map[string]any{
		"turn":     1,
		"waiting":  true,
		"question": "should we rotate keys?",
		"report":   "drafted auth middleware",
		"last_seq": 0,
		"progress": map[string]any{
			"revision":       1,
			"completed_work": []string{"middleware"},
			"current_step":   "awaiting decision",
			"next_action":    "add tests",
		},
	})

	got := until(t, m, run.ID, inState(v1.RunWaiting))
	if got.Turn != 1 || got.Question != "should we rotate keys?" || got.Report != "drafted auth middleware" ||
		got.Node != "worker-node-1" || got.Branch != "feat/worker" || got.DiffStat == "" ||
		got.Progress == nil || got.Progress.CurrentStep != "awaiting decision" {
		t.Fatalf("turn 1 waiting run = %+v", got)
	}

	// Filter by parent works.
	list, err := m.ListFiltered("", "lead-42")
	if err != nil || len(list) != 1 || list[0].ID != run.ID {
		t.Errorf("ListFiltered(lead-42) = %+v, %v", list, err)
	}

	// Send message 1 (deduped). While durable status still reports last_seq=0,
	// controller MUST stay in working and NOT flip back to waiting prematurely.
	msg1, err := m.Message(run.ID, v1.RunMessageRequest{Text: "yes, rotate every 24h", ID: "ans-1"})
	if err != nil || msg1.Seq != 1 {
		t.Fatalf("msg1 = %+v, %v", msg1, err)
	}
	until(t, m, run.ID, inState(v1.RunWorking))
	pause(context.Background(), 25*time.Millisecond)
	stillWorking, _, err := m.Watch(run.ID)
	if err != nil || stillWorking.State != v1.RunWorking {
		t.Fatalf("premature transition before last_seq caught up: %+v, %v", stillWorking, err)
	}

	// Send a second message while working to verify immediate steering delivery.
	msg2, err := m.Message(run.ID, v1.RunMessageRequest{Text: "also update changelog", ID: "steer-2"})
	if err != nil || msg2.Seq != 2 {
		t.Fatalf("msg2 = %+v, %v", msg2, err)
	}

	// Now ompig-slim finishes turn 2 having admitted seq 2.
	c.setStatus(t, sbx, map[string]any{
		"turn":     2,
		"waiting":  true,
		"report":   "rotation and changelog done",
		"last_seq": 2,
	})
	got = until(t, m, run.ID, func(r v1.Run) bool { return r.State == v1.RunWaiting && r.Turn == 2 })
	if got.Question != "" || got.Report != "rotation and changelog done" {
		t.Errorf("turn 2 waiting run = %+v", got)
	}
	c.mu.Lock()
	delivered := append([]controlLine(nil), c.controlLog[sbx]...)
	c.mu.Unlock()
	if len(delivered) != 2 || delivered[0].Seq != 1 || delivered[1].Seq != 2 {
		t.Errorf("control.jsonl lines = %+v, want seq 1 and 2", delivered)
	}

	// Delete cleans up sandbox, volume, and Worker CR.
	if err := m.Delete(run.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := c.store.Get(context.Background(), run.ID); !cluster.IsNotFound(err) {
		t.Errorf("Worker still in store after Delete: %v", err)
	}
	c.mu.Lock()
	deleted := strings.Join(c.deleted, ",")
	c.mu.Unlock()
	if !strings.Contains(deleted, "sandbox:"+sbx) || !strings.Contains(deleted, "volume:"+run.ID) {
		t.Errorf("Delete did not clean sandbox and volume: %s", deleted)
	}
}

func TestStatusReaderSharesInFlightAndRateLimits(t *testing.T) {
	var calls atomic.Int64
	gate := make(chan struct{})
	execFn := func(string, []byte, ...string) ([]byte, error) {
		calls.Add(1)
		<-gate
		return []byte("ALIVE\n" + residentStatusMarker + "\n{\"turn\":1,\"waiting\":false}\n" + residentBranchMarker + "\nmain\n" + residentDiffMarker + "\n"), nil
	}
	reader := newStatusReader(execFn, make(chan struct{}, looks), func() time.Duration { return time.Hour })

	var wg sync.WaitGroup
	errs := make(chan error, 4)
	for range 4 {
		wg.Go(func() {
			_, err := reader.Read(context.Background(), "wk-1", "sbx-1", "/work")
			errs <- err
		})
	}
	pause(context.Background(), 15*time.Millisecond)
	close(gate)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("concurrent reads triggered %d execs, want 1", got)
	}
	// Cached read within interval spawns 0 execs.
	if _, err := reader.Read(context.Background(), "wk-1", "sbx-1", "/work"); err != nil {
		t.Fatal(err)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("rate-limited read triggered %d execs, want 1", got)
	}
	// Invalidate forces a fresh exec.
	reader.Invalidate("wk-1")
	if _, err := reader.Read(context.Background(), "wk-1", "sbx-1", "/work"); err != nil {
		t.Fatal(err)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("read after Invalidate triggered %d execs, want 2", got)
	}
}

func TestResidentAgentScriptStartsAndResumes(t *testing.T) {
	home := t.TempDir()
	work := t.TempDir()
	stub := "#!/bin/sh\nprintf '%s|' \"$@\" > \"$HOME/ompig.args\"\ntouch \"$HOME/.nightshift/workdesk/job.json\"\n"
	if err := os.WriteFile(filepath.Join(home, "ompig-slim"), []byte(stub), 0o600); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(home, ".nightshift")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	script := residentAgentScript(work, "wk-test", "anthropic/claude-sonnet-5-5")
	if err := os.WriteFile(filepath.Join(dir, scriptFile), []byte(script), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, promptFile), []byte("initial task"), 0o600); err != nil {
		t.Fatal(err)
	}

	runOnce := func() string {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, "sh", "-c", `chmod 700 "$HOME/ompig-slim" && rm -f "$HOME/.nightshift/exit" && bash "$HOME/.nightshift/run.sh"`)
		cmd.Env = append(os.Environ(), "HOME="+home, "PATH="+home+":"+os.Getenv("PATH"))
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("run.sh: %v\n%s", err, out)
		}
		got, err := fs.ReadFile(os.DirFS(home), "ompig.args")
		if err != nil {
			t.Fatal(err)
		}
		return string(got)
	}

	first := runOnce()
	if !strings.Contains(first, "durable|run|--resident|") || !strings.Contains(first, "initial task|") {
		t.Errorf("first boot args = %q, want durable run --resident", first)
	}
	second := runOnce()
	if !strings.Contains(second, "durable|resume|--resident|") {
		t.Errorf("second boot args = %q, want durable resume --resident", second)
	}
	if strings.Contains(second, "|--cwd|") {
		t.Errorf("durable resume must not pass --cwd, got %q", second)
	}
}

func TestParseResidentStatusMatchesOmpigSlimWireFormat(t *testing.T) {
	raw := "ALIVE\n" +
		residentStatusMarker + "\n" +
		`{"request_id":"wk-1","status":"done","answer":"recalled COBALT-7491","progress":{"present":true,"checkpoint":{"assignmentRequestId":"wk-1","revision":2,"criteria":["done"],"completedWork":["step1"],"currentStep":"verify","constraints":[],"decisions":[],"blockers":[],"nextAction":"report"}},"turn":2,"waiting":true,"question":"","last_seq":1,"events_offset":485}` + "\n" +
		residentBranchMarker + "\n" +
		"nightshift/wk-1\n" +
		residentDiffMarker + "\n" +
		" 1 file changed, 3 insertions(+)\n"
	st, err := parseResidentStatus([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	if st.report != "recalled COBALT-7491" || st.turn != 2 || !st.waiting || st.lastSeq != 1 || st.eventsOffset != 485 {
		t.Errorf("parsed status = %+v", st)
	}
	if st.progress == nil || st.progress.Revision != 2 || st.progress.CurrentStep != "verify" {
		t.Errorf("parsed progress = %+v", st.progress)
	}
	if st.branch != "nightshift/wk-1" || st.diffStat != "1 file changed, 3 insertions(+)" {
		t.Errorf("parsed git fields = branch:%q diff:%q", st.branch, st.diffStat)
	}

	unanswered := "ALIVE\n" + residentStatusMarker + "\n" +
		`{"request_id":"wk-1","status":"unanswered","reason":"model_error","progress":{"present":false},"turn":1,"waiting":false,"question":"","last_seq":0,"events_offset":0}` + "\n" +
		residentBranchMarker + "\nmain\n" + residentDiffMarker + "\n"
	st2, err := parseResidentStatus([]byte(unanswered))
	if err != nil {
		t.Fatal(err)
	}
	if st2.status != "unanswered" || st2.errMsg != "model_error" || st2.progress != nil {
		t.Errorf("parsed unanswered = %+v", st2)
	}
}

func TestStaleSnapshotNeverRevertsWorkerStatus(t *testing.T) {
	c := newFakeResidentCluster()
	m := newTestController(t, c, "ctrl-stale", nil)

	newer := cluster.Worker{
		Metadata: cluster.WorkerMetadata{Name: "wk-1", ResourceVersion: "5"},
		Status:   cluster.WorkerStatus{State: v1.RunStarting, Sandbox: "sbx-wk-1"},
	}
	older := cluster.Worker{
		Metadata: cluster.WorkerMetadata{Name: "wk-1", ResourceVersion: "3"},
		Status:   cluster.WorkerStatus{State: v1.RunCloning, Sandbox: ""},
	}
	m.syncEntry(newer)
	e := m.syncEntry(older)
	m.mu.Lock()
	got := e.worker
	m.mu.Unlock()
	if got.Metadata.ResourceVersion != "5" || got.Status.Sandbox != "sbx-wk-1" {
		t.Errorf("stale snapshot overwrote newer worker: %+v", got)
	}
}
