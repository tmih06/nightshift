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
	mu        sync.Mutex
	rv        int
	workers   map[string]cluster.Worker
	onList    func()
	statusErr func(name, rv string, st cluster.WorkerStatus) error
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
	if w.SeenMessages != nil {
		cp.SeenMessages = append([]cluster.WorkerMessageReceipt(nil), w.SeenMessages...)
	}
	if w.Status.ExitCode != nil {
		code := *w.Status.ExitCode
		cp.Status.ExitCode = &code
	}
	if w.Status.StartedAt != nil {
		ts := *w.Status.StartedAt
		cp.Status.StartedAt = &ts
	}
	if w.Status.TurnStartedAt != nil {
		ts := *w.Status.TurnStartedAt
		cp.Status.TurnStartedAt = &ts
	}
	if w.Status.Progress != nil {
		pr := *w.Status.Progress
		cp.Status.Progress = &pr
	}
	return cp
}

func (s *fakeWorkerStore) List(context.Context) ([]cluster.Worker, error) {
	s.mu.Lock()
	hook := s.onList
	out := make([]cluster.Worker, 0, len(s.workers))
	for k := range s.workers {
		out = append(out, cloneWorker(s.workers[k]))
	}
	s.mu.Unlock()
	if hook != nil {
		hook()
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

func (s *fakeWorkerStore) PatchInbox(
	_ context.Context,
	name, rv string,
	inbox []cluster.WorkerInboxMessage,
	seen []cluster.WorkerMessageReceipt,
) (cluster.Worker, error) {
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
	w.SeenMessages = append([]cluster.WorkerMessageReceipt(nil), seen...)
	w.Metadata.ResourceVersion = s.nextRV()
	s.workers[name] = w
	return cloneWorker(w), nil
}

func (s *fakeWorkerStore) UpdateStatus(_ context.Context, name, rv string, st cluster.WorkerStatus) (cluster.Worker, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.statusErr != nil {
		if err := s.statusErr(name, rv, st); err != nil {
			return cluster.Worker{}, err
		}
	}
	w, ok := s.workers[name]
	if !ok {
		return cluster.Worker{}, errors.New("(NotFound)")
	}
	if rv != "" && rv != w.Metadata.ResourceVersion {
		return cluster.Worker{}, errors.New("(Conflict)")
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
	mu        sync.Mutex
	holder    string
	expires   time.Time
	onRelease func(holder string)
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
	hook := l.onRelease
	if l.holder == holder {
		l.holder = ""
		l.expires = time.Time{}
	}
	l.mu.Unlock()
	if hook != nil {
		hook(holder)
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
	plainStatus   map[string]string // sandbox -> plain statusScript reply
	branch        string
	diffStat      string
	node          string
	controlLog    map[string][]controlLine
	launchScripts map[string]string
	launchCount   map[string]int
	podExecs      map[string]int64
	execCount     atomic.Int64
	connected     atomic.Bool
	deleted       []string
	holdClone     chan struct{}
	cloneErr      error
	poolErr       error
	deliverErr    func(pod string) error
	statusExecErr func(pod string) error
	onCreateSbx   func(id, sbx string)
}

func newFakeResidentCluster() *fakeResidentCluster {
	return &fakeResidentCluster{
		store:         newFakeWorkerStore(),
		lease:         &fakeLeaseStore{},
		sandboxes:     map[string]string{},
		volumes:       map[string]bool{},
		cloned:        map[string]bool{},
		statusJSON:    map[string]string{},
		plainStatus:   map[string]string{},
		branch:        "feat/worker",
		diffStat:      " 1 file changed, 10 insertions(+)",
		node:          "worker-node-1",
		controlLog:    map[string][]controlLine{},
		launchScripts: map[string]string{},
		launchCount:   map[string]int{},
		podExecs:      map[string]int64{},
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
				c.mu.Lock()
				err := c.poolErr
				c.mu.Unlock()
				if err != nil {
					return "", err
				}
				if pool == "devin-pool" {
					return "devin-template", nil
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
				err := c.cloneErr
				if err == nil {
					c.cloned[id] = true
				}
				c.mu.Unlock()
				return err
			},
			CreateSandbox: func(_ string, _ map[string]any, id, _ string) (string, error) {
				bump()
				sbx := "sbx-" + id
				c.mu.Lock()
				c.sandboxes[id] = sbx
				hook := c.onCreateSbx
				c.mu.Unlock()
				if hook != nil {
					hook(id, sbx)
				}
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
	c.podExecs[pod]++
	switch {
	case last == deliverScript:
		return nil, c.handleDeliverLocked(pod, stdin)
	case strings.Contains(last, residentStatusMarker):
		return c.handleResidentStatusLocked(pod)
	case last == statusScript:
		return c.handlePlainStatusLocked(pod), nil
	default:
		if len(args) >= 2 {
			c.launchScripts[pod] = args[len(args)-2]
			c.launchCount[pod]++
		}
		return nil, nil
	}
}

func (c *fakeResidentCluster) handleDeliverLocked(pod string, stdin []byte) error {
	if c.deliverErr != nil {
		if err := c.deliverErr(pod); err != nil {
			return err
		}
	}
	for _, line := range strings.Split(strings.TrimSpace(string(stdin)), "\n") {
		if line == "" {
			continue
		}
		var cl controlLine
		if err := json.Unmarshal([]byte(line), &cl); err != nil {
			return err
		}
		c.controlLog[pod] = append(c.controlLog[pod], cl)
	}
	return nil
}

func (c *fakeResidentCluster) handleResidentStatusLocked(pod string) ([]byte, error) {
	if c.statusExecErr != nil {
		if err := c.statusExecErr(pod); err != nil {
			return nil, err
		}
	}
	if c.launchScripts[pod] == "" {
		return []byte("GONE\n"), nil
	}
	st := c.statusJSON[pod]
	out := fmt.Sprintf("ALIVE\n%s\n%s\n%s\n%s\n%s\n%s\n",
		residentStatusMarker, st, residentBranchMarker, c.branch, residentDiffMarker, c.diffStat)
	return []byte(out), nil
}

func (c *fakeResidentCluster) handlePlainStatusLocked(pod string) []byte {
	if c.launchScripts[pod] == "" {
		return []byte("gone\n")
	}
	if reply, ok := c.plainStatus[pod]; ok {
		return []byte(reply)
	}
	return []byte("exit 0\nok\n")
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
		Pool:     "devin-pool",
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
	if !strings.Contains(script, "nightshift-acp-worker '--agent' devin durable run --resident") || strings.Contains(script, "--extension") {
		t.Errorf("launch script missing the resident command, or holds an extension: %q", script)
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
				Pool:           "devin-pool",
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
	// Positive control: one waiting worker with an undelivered message proves
	// the controller reconciliation loop actually runs and acts on pending work.
	activeID := "wk-active-control"
	activeSbx := "sbx-" + activeID
	c.mu.Lock()
	c.sandboxes[activeID] = activeSbx
	c.launchScripts[activeSbx] = "launched"
	c.mu.Unlock()
	c.setStatus(t, activeSbx, map[string]any{"turn": 2, "waiting": true, "last_seq": 1})
	if _, _, err := c.store.Create(context.Background(), cluster.Worker{
		Metadata: cluster.WorkerMetadata{Name: activeID},
		Spec: cluster.WorkerSpec{
			Source:         v1.RunSource{CloneURL: "https://github.com/acme/rocket.git"},
			Prompt:         "work",
			Pool:           "devin-pool",
			Model:          "anthropic/claude-sonnet-5-5",
			TimeoutSeconds: 3600,
			Resident:       true,
		},
		Inbox: []cluster.WorkerInboxMessage{{Seq: 1, ID: "pending-1", Text: "wake up", CreatedAt: now}},
		Status: cluster.WorkerStatus{
			State:        v1.RunWaiting,
			Sandbox:      activeSbx,
			Turn:         1,
			DeliveredSeq: 0,
			CreatedAt:    now,
			UpdatedAt:    now,
		},
	}); err != nil {
		t.Fatal(err)
	}

	m := newTestController(t, c, "ctrl-idle", nil)
	m.Resume()

	waitForControlSeq(t, c, activeSbx, 1, "wake up")

	// Wait across additional poll intervals (poll=5ms).
	timer := time.NewTimer(50 * time.Millisecond)
	defer timer.Stop()
	<-timer.C

	c.mu.Lock()
	defer c.mu.Unlock()
	for i := range 10 {
		pod := fmt.Sprintf("sbx-wk-idle-%d", i)
		if got := c.podExecs[pod]; got != 0 {
			t.Errorf("idle waiting worker %s triggered %d execs, want 0", pod, got)
		}
	}
}

func waitForControlSeq(t *testing.T, c *fakeResidentCluster, pod string, wantSeq int64, wantText string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		c.mu.Lock()
		for _, cl := range c.controlLog[pod] {
			if cl.Seq == wantSeq && cl.Content == wantText {
				c.mu.Unlock()
				return
			}
		}
		c.mu.Unlock()
		pause(context.Background(), 5*time.Millisecond)
	}
	t.Fatalf("sandbox %s never received control message seq=%d text=%q", pod, wantSeq, wantText)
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
	waitForControlSeq(t, c, sbx, 1, "continue to turn 2")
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
	waitForControlSeq(t, c, sbx, 2, "turn 3")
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

	list, err := m.List("")
	if err != nil || len(list) != 1 || list[0].ID != run.ID || list[0].Parent != "lead-42" {
		t.Errorf("List() = %+v, %v", list, err)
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

	// Now the worker finishes turn 2 having admitted seq 2.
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
	if err := m.Delete(run.ID, false); err != nil {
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
	started := make(chan struct{}, 1)
	gate := make(chan struct{})
	execFn := func(string, []byte, ...string) ([]byte, error) {
		if calls.Add(1) == 1 {
			started <- struct{}{}
		}
		<-gate
		return []byte("ALIVE\n" + residentStatusMarker + "\n{\"turn\":1,\"waiting\":false}\n" + residentBranchMarker + "\nmain\n" + residentDiffMarker + "\n"), nil
	}
	reader := newStatusReader(execFn, make(chan struct{}, looks), func() time.Duration { return time.Hour })

	var wg sync.WaitGroup
	errs := make(chan error, 3)
	// Start primary reader and wait until its exec is actually in flight.
	wg.Go(func() {
		_, err := reader.Read(context.Background(), devinWorker(t), "wk-1", "sbx-1", "/work")
		errs <- err
	})
	<-started

	// Prove genuine in-flight sharing (not cache reuse): a concurrent caller
	// waiting on the gated exec respects its own cancellation BEFORE gate opens.
	cancelCtx, cancel := context.WithCancel(context.Background())
	cancelDone := make(chan error, 1)
	go func() {
		_, err := reader.Read(cancelCtx, devinWorker(t), "wk-1", "sbx-1", "/work")
		cancelDone <- err
	}()
	pause(context.Background(), 15*time.Millisecond)
	cancel()
	if err := <-cancelDone; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled waiter err = %v, want context.Canceled", err)
	}

	// Additional concurrent callers join the same in-flight exec.
	for range 2 {
		wg.Go(func() {
			_, err := reader.Read(context.Background(), devinWorker(t), "wk-1", "sbx-1", "/work")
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
	if _, err := reader.Read(context.Background(), devinWorker(t), "wk-1", "sbx-1", "/work"); err != nil {
		t.Fatal(err)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("rate-limited read triggered %d execs, want 1", got)
	}
	// Invalidate forces a fresh exec.
	reader.Invalidate("wk-1")
	if _, err := reader.Read(context.Background(), devinWorker(t), "wk-1", "sbx-1", "/work"); err != nil {
		t.Fatal(err)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("read after Invalidate triggered %d execs, want 2", got)
	}
}

func TestResidentAgentScriptStartsAndResumes(t *testing.T) {
	home := t.TempDir()
	work := t.TempDir()
	// The agent outlasts the link's start, so that a link is seen if one ran.
	// The worker program is told its agent first (--agent devin), so the
	// subcommand is the third word.
	stub := "#!/bin/sh\nif [ \"$3\" = link ]; then touch \"$HOME/linked\"; exit 0; fi\n" +
		"printf '%s|' \"$@\" >> \"$HOME/worker.args\"; echo >> \"$HOME/worker.args\"\n" +
		"touch \"$HOME/.nightshift/workdesk/job.json\"\nsleep 0.3\n"
	if err := os.WriteFile(filepath.Join(home, "nightshift-acp-worker"), []byte(stub), 0o600); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(home, ".nightshift")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	script := residentAgentScript(residentLaunchSpec{
		worker: devinWorker(t), dir: work, id: "wk-test", model: "anthropic/claude-sonnet-5-5",
		linkURL: "https://nightshiftd.link.internal/v1/link/wk-test", linkPlaceholder: v1.LinkPlaceholder("wk-test", "token"),
	})
	if err := os.WriteFile(filepath.Join(dir, scriptFile), []byte(script), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, promptFile), []byte("initial task"), 0o600); err != nil {
		t.Fatal(err)
	}

	runOnce := func() string {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, "sh", "-c", `chmod 700 "$HOME/nightshift-acp-worker" && rm -f "$HOME/.nightshift/exit" && bash "$HOME/.nightshift/run.sh"`)
		cmd.Env = append(os.Environ(), "HOME="+home, "PATH="+home+":"+os.Getenv("PATH"))
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("run.sh: %v\n%s", err, out)
		}
		got, err := fs.ReadFile(os.DirFS(home), "worker.args")
		if err != nil {
			t.Fatal(err)
		}
		return string(got)
	}

	first := runOnce()
	if !strings.Contains(first, "--agent|devin|durable|run|--resident|") || !strings.Contains(first, "|--|initial task|") {
		t.Errorf("first boot args = %q, want --agent devin durable run --resident with -- before prompt", first)
	}
	if strings.Contains(first, "--extension") || strings.Contains(first, "durable|enable|") {
		t.Errorf("a worker with no extension must pin nothing and migrate nothing, got %q", first)
	}
	if err := os.Remove(filepath.Join(home, "worker.args")); err != nil {
		t.Fatal(err)
	}

	second := runOnce()
	resume := "--agent|devin|durable|resume|--state|" + filepath.Join(home, ".nightshift", "workdesk") + "|"
	if !strings.Contains(second, resume+"\n") {
		t.Errorf("second boot args = %q, want exactly %q resuming the persisted workdesk", second, resume)
	}
	if strings.Contains(second, "durable|enable|") || strings.Contains(second, "--extension") {
		t.Errorf("second boot args = %q, want no enable step for a worker with no extension", second)
	}
	if _, err := fs.Stat(os.DirFS(home), "linked"); err != nil {
		t.Errorf("no link ran beside the agent: %v", err)
	}

	// With no token to send, no link is started.
	unlinked := residentAgentScript(residentLaunchSpec{
		worker: devinWorker(t), dir: work, id: "wk-test", model: "anthropic/claude-sonnet-5-5",
		linkURL: "https://nightshiftd.link.internal/v1/link/wk-test",
	})
	if err := os.WriteFile(filepath.Join(dir, scriptFile), []byte(unlinked), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(home, "linked")); err != nil {
		t.Fatal(err)
	}
	runOnce()
	if _, err := fs.Stat(os.DirFS(home), "linked"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a worker with no link token still started a link: %v", err)
	}
}

func TestParseResidentStatusMatchesWorkerWireFormat(t *testing.T) {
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

func TestDeliverScriptRecoversIncompleteControlTail(t *testing.T) {
	home := t.TempDir()
	workdesk := filepath.Join(home, ".nightshift", workdeskSubdir)
	if err := os.MkdirAll(workdesk, 0o700); err != nil {
		t.Fatal(err)
	}
	controlPath := filepath.Join(workdesk, "control.jsonl")
	// Simulate an interrupted prior write leaving a partial JSON line with no trailing newline.
	if err := os.WriteFile(controlPath, []byte(`{"seq":1,"content":"trun`), 0o600); err != nil {
		t.Fatal(err)
	}
	payload, err := encodeControlMessages([]cluster.WorkerInboxMessage{
		{Seq: 1, ID: "m-1", Text: "full retry message"},
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "sh", "-c", deliverScript)
	cmd.Env = append(os.Environ(), "HOME="+home)
	cmd.Stdin = strings.NewReader(string(payload))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("deliverScript: %v\n%s", err, out)
	}
	raw, err := fs.ReadFile(os.DirFS(workdesk), "control.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n")
	if len(lines) != 2 {
		t.Fatalf("control.jsonl lines = %q, want 2 separate lines", string(raw))
	}
	var cl controlLine
	if err := json.Unmarshal([]byte(lines[1]), &cl); err != nil {
		t.Fatalf("retried line did not parse as JSON: %v (%q)", err, lines[1])
	}
	if cl.Seq != 1 || cl.ID != "m-1" || cl.Content != "full retry message" {
		t.Errorf("parsed retried control line = %+v", cl)
	}
}

func TestParseResidentStatusPreservesMarkersInsideJSON(t *testing.T) {
	raw := "ALIVE\n" +
		residentStatusMarker + "\n" +
		`{"status":"done","answer":"contains ---STATUS--- and ---BRANCH--- and ---DIFFSTAT--- markers","turn":1,"waiting":true,"last_seq":0}` + "\n" +
		residentBranchMarker + "\n" +
		"feat/markers\n" +
		residentDiffMarker + "\n" +
		" 2 files changed\n"
	st, err := parseResidentStatus([]byte(raw))
	if err != nil {
		t.Fatalf("parseResidentStatus: %v", err)
	}
	wantAnswer := "contains ---STATUS--- and ---BRANCH--- and ---DIFFSTAT--- markers"
	if st.report != wantAnswer {
		t.Errorf("report = %q, want %q", st.report, wantAnswer)
	}
	if st.branch != "feat/markers" || st.diffStat != "2 files changed" {
		t.Errorf("branch=%q diffStat=%q", st.branch, st.diffStat)
	}
}

func TestMessageReplayAfterTerminalStateAndTrimmingAndFullInbox(t *testing.T) {
	c := newFakeResidentCluster()
	m := newTestController(t, c, "ctrl-msg", nil)

	run, err := m.Create(residentReq("lead-1", "inbox-edges"))
	if err != nil {
		t.Fatal(err)
	}
	// Fill inbox to capacity with undelivered messages.
	for i := range maxInboxMessages {
		msg, err := m.Message(run.ID, v1.RunMessageRequest{
			Text: fmt.Sprintf("msg %d", i+1),
			ID:   fmt.Sprintf("id-%d", i+1),
		})
		if err != nil || msg.Seq != int64(i+1) {
			t.Fatalf("message %d = %+v, %v", i+1, msg, err)
		}
	}
	// Next distinct message MUST be rejected with ConflictError without dropping undelivered messages.
	var conflict *checkout.ConflictError
	if _, err := m.Message(run.ID, v1.RunMessageRequest{Text: "overflow", ID: "id-overflow"}); !errors.As(err, &conflict) {
		t.Fatalf("overflow message err = %v, want ConflictError", err)
	}
	w, err := c.store.Get(context.Background(), run.ID)
	if err != nil || len(w.Inbox) != maxInboxMessages || w.Inbox[0].Seq != 1 {
		t.Fatalf("undelivered messages were dropped: len=%d first=%+v err=%v", len(w.Inbox), w.Inbox[0], err)
	}

	// Mark all 100 messages delivered, then append 5 more so oldest 5 delivered messages trim into SeenMessages.
	w.Status.DeliveredSeq = maxInboxMessages
	if _, err := c.store.UpdateStatus(context.Background(), run.ID, w.Metadata.ResourceVersion, w.Status); err != nil {
		t.Fatal(err)
	}
	for i := range 5 {
		msg, err := m.Message(run.ID, v1.RunMessageRequest{
			Text: fmt.Sprintf("after %d", i+1),
			ID:   fmt.Sprintf("id-%d", maxInboxMessages+i+1),
		})
		if err != nil || msg.Seq != int64(maxInboxMessages+i+1) {
			t.Fatalf("post-delivery msg %d = %+v, %v", i+1, msg, err)
		}
	}
	// Replaying a trimmed delivered message ID returns its original Seq without creating a duplicate.
	replayed, err := m.Message(run.ID, v1.RunMessageRequest{Text: "msg 1", ID: "id-1"})
	if err != nil || replayed.Seq != 1 || replayed.ID != "id-1" {
		t.Fatalf("replayed trimmed message = %+v, %v, want seq 1", replayed, err)
	}

	// Move worker to failed terminal state: replaying an accepted ID still succeeds, new ID returns ConflictError.
	w, err = c.store.Get(context.Background(), run.ID)
	if err != nil {
		t.Fatal(err)
	}
	w.Status.State = v1.RunFailed
	w.Status.Error = "boom"
	if _, err := c.store.UpdateStatus(context.Background(), run.ID, w.Metadata.ResourceVersion, w.Status); err != nil {
		t.Fatal(err)
	}
	afterFail, err := m.Message(run.ID, v1.RunMessageRequest{Text: "msg 1", ID: "id-1"})
	if err != nil || afterFail.Seq != 1 {
		t.Fatalf("replay after failed = %+v, %v, want seq 1", afterFail, err)
	}
	afterFailInInbox, err := m.Message(run.ID, v1.RunMessageRequest{Text: "after 1", ID: fmt.Sprintf("id-%d", maxInboxMessages+1)})
	if err != nil || afterFailInInbox.Seq != maxInboxMessages+1 {
		t.Fatalf("replay in-inbox after failed = %+v, %v", afterFailInInbox, err)
	}
	if _, err := m.Message(run.ID, v1.RunMessageRequest{Text: "brand new", ID: "id-after-fail"}); !errors.As(err, &conflict) {
		t.Fatalf("new message after failed err = %v, want ConflictError", err)
	}
}

func TestCreateReplayNormalizedTimeoutAndBeforePoolLookup(t *testing.T) {
	c := newFakeResidentCluster()
	m := newTestController(t, c, "ctrl-create", nil)

	omitted := residentReq("lead-1", "norm")
	omitted.TimeoutSeconds = 0
	first, err := m.Create(omitted)
	if err != nil {
		t.Fatal(err)
	}

	explicit := omitted
	explicit.TimeoutSeconds = v1.DefaultRunSeconds
	// Break pool lookup to prove deterministic replay returns existing Worker before calling taskForSpec.
	c.mu.Lock()
	c.poolErr = errors.New("pool temporarily unavailable")
	c.mu.Unlock()

	replayed, err := m.Create(explicit)
	if err != nil || replayed.ID != first.ID {
		t.Fatalf("replay with explicit default timeout & broken pool = %+v, %v, want %s", replayed, err, first.ID)
	}
}

func TestRestartInStartingSkipsRelaunchWhenAgentAlreadyRunning(t *testing.T) {
	t.Run("resident", func(t *testing.T) {
		c := newFakeResidentCluster()
		now := time.Now().UTC()
		id := "wk-starting-res"
		sbx := "sbx-" + id
		c.mu.Lock()
		c.volumes[id] = true
		c.cloned[id] = true
		c.sandboxes[id] = sbx
		c.launchScripts[sbx] = "already-running"
		c.mu.Unlock()
		c.setStatus(t, sbx, map[string]any{"turn": 1, "waiting": false, "last_seq": 0})

		if _, _, err := c.store.Create(context.Background(), cluster.Worker{
			Metadata: cluster.WorkerMetadata{Name: id},
			Spec: cluster.WorkerSpec{
				Source:         v1.RunSource{CloneURL: "https://github.com/acme/rocket.git"},
				Prompt:         "work",
				Pool:           "devin-pool",
				Model:          "anthropic/claude-sonnet-5-5",
				TimeoutSeconds: 3600,
				Resident:       true,
			},
			Status: cluster.WorkerStatus{
				State:     v1.RunStarting,
				Sandbox:   sbx,
				CreatedAt: now,
				UpdatedAt: now,
			},
		}); err != nil {
			t.Fatal(err)
		}

		m := newTestController(t, c, "ctrl-res-probe", nil)
		m.Resume()
		until(t, m, id, inState(v1.RunWorking))

		c.mu.Lock()
		launches := c.launchCount[sbx]
		c.mu.Unlock()
		if launches != 0 {
			t.Errorf("restarted controller relaunched running resident agent %d times, want 0", launches)
		}
	})

	t.Run("plain", func(t *testing.T) {
		c := newFakeResidentCluster()
		now := time.Now().UTC()
		id := "run-starting-plain"
		sbx := "sbx-" + id
		c.mu.Lock()
		c.volumes[id] = true
		c.cloned[id] = true
		c.sandboxes[id] = sbx
		c.launchScripts[sbx] = "already-running"
		c.plainStatus[sbx] = "running\n"
		c.mu.Unlock()

		if _, _, err := c.store.Create(context.Background(), cluster.Worker{
			Metadata: cluster.WorkerMetadata{Name: id},
			Spec: cluster.WorkerSpec{
				Source:         v1.RunSource{CloneURL: "https://github.com/acme/rocket.git"},
				Prompt:         "work",
				Pool:           "claude-code-pool",
				TimeoutSeconds: 3600,
			},
			Status: cluster.WorkerStatus{
				State:     v1.RunStarting,
				Sandbox:   sbx,
				CreatedAt: now,
				UpdatedAt: now,
			},
		}); err != nil {
			t.Fatal(err)
		}

		m := newTestController(t, c, "ctrl-plain-probe", nil)
		m.Resume()
		until(t, m, id, inState(v1.RunWorking))

		c.mu.Lock()
		launches := c.launchCount[sbx]
		c.mu.Unlock()
		if launches != 0 {
			t.Errorf("restarted controller relaunched running plain agent %d times, want 0", launches)
		}
	})
}

func TestResidentTurnDeadlineEnforcedOnErrorsPendingDeliveryAndImmuneToProgress(t *testing.T) {
	past := time.Now().UTC().Add(-(grace + 10*time.Second))
	recent := time.Now().UTC()

	t.Run("status_read_error_past_deadline", func(t *testing.T) {
		c := newFakeResidentCluster()
		id := "wk-timeout-readerr"
		sbx := "sbx-" + id
		c.mu.Lock()
		c.sandboxes[id] = sbx
		c.launchScripts[sbx] = "launched"
		c.statusExecErr = func(string) error { return errors.New("transient exec error") }
		c.mu.Unlock()
		if _, _, err := c.store.Create(context.Background(), cluster.Worker{
			Metadata: cluster.WorkerMetadata{Name: id},
			Spec: cluster.WorkerSpec{
				Source:         v1.RunSource{CloneURL: "https://github.com/acme/rocket.git"},
				Prompt:         "work",
				Pool:           "devin-pool",
				Model:          "anthropic/claude-sonnet-5-5",
				TimeoutSeconds: 1,
				Resident:       true,
			},
			Status: cluster.WorkerStatus{
				State:         v1.RunWorking,
				Sandbox:       sbx,
				CreatedAt:     past,
				UpdatedAt:     recent,
				StartedAt:     &past,
				TurnStartedAt: &past,
			},
		}); err != nil {
			t.Fatal(err)
		}
		m := newTestController(t, c, "ctrl-to-1", nil)
		m.Resume()
		got := until(t, m, id, v1.Run.Finished)
		if got.State != v1.RunFailed || !strings.Contains(got.Error, errTurnTimeout) {
			t.Fatalf("status read error past deadline ended as %+v", got)
		}
	})

	t.Run("pending_delivery_loop_past_deadline", func(t *testing.T) {
		c := newFakeResidentCluster()
		id := "wk-timeout-deliver"
		sbx := "sbx-" + id
		c.mu.Lock()
		c.sandboxes[id] = sbx
		c.launchScripts[sbx] = "launched"
		c.deliverErr = func(string) error { return errors.New("disk full") }
		c.mu.Unlock()
		c.setStatus(t, sbx, map[string]any{"turn": 1, "waiting": true, "last_seq": 0})
		if _, _, err := c.store.Create(context.Background(), cluster.Worker{
			Metadata: cluster.WorkerMetadata{Name: id},
			Spec: cluster.WorkerSpec{
				Source:         v1.RunSource{CloneURL: "https://github.com/acme/rocket.git"},
				Prompt:         "work",
				Pool:           "devin-pool",
				Model:          "anthropic/claude-sonnet-5-5",
				TimeoutSeconds: 1,
				Resident:       true,
			},
			Inbox: []cluster.WorkerInboxMessage{{Seq: 1, ID: "m-1", Text: "stuck", CreatedAt: past}},
			Status: cluster.WorkerStatus{
				State:         v1.RunWaiting,
				Sandbox:       sbx,
				CreatedAt:     past,
				UpdatedAt:     recent,
				StartedAt:     &past,
				TurnStartedAt: &past,
			},
		}); err != nil {
			t.Fatal(err)
		}
		m := newTestController(t, c, "ctrl-to-2", nil)
		m.Resume()
		got := until(t, m, id, v1.Run.Finished)
		if got.State != v1.RunFailed || !strings.Contains(got.Error, errTurnTimeout) {
			t.Fatalf("pending delivery past deadline ended as %+v", got)
		}
	})

	t.Run("progress_updates_do_not_extend_turn_deadline", func(t *testing.T) {
		c := newFakeResidentCluster()
		id := "wk-timeout-progress"
		sbx := "sbx-" + id
		c.mu.Lock()
		c.sandboxes[id] = sbx
		c.launchScripts[sbx] = "launched"
		c.mu.Unlock()
		c.setStatus(t, sbx, map[string]any{
			"turn":     1,
			"waiting":  false,
			"last_seq": 0,
			"progress": map[string]any{"revision": 5, "current_step": "still spinning"},
		})
		if _, _, err := c.store.Create(context.Background(), cluster.Worker{
			Metadata: cluster.WorkerMetadata{Name: id},
			Spec: cluster.WorkerSpec{
				Source:         v1.RunSource{CloneURL: "https://github.com/acme/rocket.git"},
				Prompt:         "work",
				Pool:           "devin-pool",
				Model:          "anthropic/claude-sonnet-5-5",
				TimeoutSeconds: 1,
				Resident:       true,
			},
			Status: cluster.WorkerStatus{
				State:         v1.RunWorking,
				Sandbox:       sbx,
				CreatedAt:     past,
				UpdatedAt:     recent,
				StartedAt:     &past,
				TurnStartedAt: &past,
			},
		}); err != nil {
			t.Fatal(err)
		}
		m := newTestController(t, c, "ctrl-to-3", nil)
		m.Resume()
		got := until(t, m, id, v1.Run.Finished)
		if got.State != v1.RunFailed || !strings.Contains(got.Error, errTurnTimeout) {
			t.Fatalf("progress-refreshed worker past TurnStartedAt deadline ended as %+v", got)
		}
	})
}

func TestStaleLeaderStatusWriteRejectedAndSetupRetriesFailedTerminalWrite(t *testing.T) {
	c := newFakeResidentCluster()
	m := newTestController(t, c, "ctrl-cas", nil)

	// 1. Stale RV write returns Conflict and refreshes entry rather than clobbering newer state.
	now := time.Now().UTC()
	created, _, err := c.store.Create(context.Background(), cluster.Worker{
		Metadata: cluster.WorkerMetadata{Name: "wk-cas"},
		Spec:     cluster.WorkerSpec{Pool: "devin-pool", Prompt: "p", Resident: true, TimeoutSeconds: 60},
		Status:   cluster.WorkerStatus{State: v1.RunWorking, Turn: 1, CreatedAt: now, UpdatedAt: now},
	})
	if err != nil {
		t.Fatal(err)
	}
	e := m.syncEntry(created)
	// Another leader advances the Worker in the store.
	newerStatus := created.Status
	newerStatus.State = v1.RunWaiting
	newerStatus.Turn = 2
	if _, err := c.store.UpdateStatus(context.Background(), "wk-cas", created.Metadata.ResourceVersion, newerStatus); err != nil {
		t.Fatal(err)
	}
	if err := m.update(context.Background(), e, func(st *cluster.WorkerStatus) { st.State = v1.RunFailed; st.Error = "stale" }); !cluster.IsConflict(err) {
		t.Fatalf("stale update err = %v, want conflict", err)
	}
	stored, err := c.store.Get(context.Background(), "wk-cas")
	if err != nil || stored.Status.State != v1.RunWaiting || stored.Status.Turn != 2 {
		t.Fatalf("stale leader overwrote store: %+v, %v", stored.Status, err)
	}
	if gotState := m.entryState(e); gotState != v1.RunWaiting {
		t.Errorf("local entry after conflict = %q, want waiting", gotState)
	}

	// 2. driveSetup retries failing terminal write instead of letting reconcileLoop repeat setup.
	var failWrites atomic.Int64
	c.mu.Lock()
	c.cloneErr = errors.New("repo 404")
	c.mu.Unlock()
	c.store.mu.Lock()
	c.store.statusErr = func(_ string, _ string, st cluster.WorkerStatus) error {
		if st.State == v1.RunFailed && failWrites.Add(1) <= 2 {
			return errors.New("transient apiserver 503")
		}
		return nil
	}
	c.store.mu.Unlock()

	m.Resume()
	run, err := m.Create(residentReq("lead-1", "retry-fail"))
	if err != nil {
		t.Fatal(err)
	}
	got := until(t, m, run.ID, v1.Run.Finished)
	if got.State != v1.RunFailed || !strings.Contains(got.Error, "repo 404") {
		t.Fatalf("retried fail ended as %+v", got)
	}
	if failWrites.Load() < 3 {
		t.Errorf("expected fail write to retry after transient errors, got %d attempts", failWrites.Load())
	}
}

func TestPruneDeletedPreservesConcurrentCreateAndClearsReaderCache(t *testing.T) {
	c := newFakeResidentCluster()
	m := newTestController(t, c, "ctrl-prune", nil)

	// Pre-populate an entry that will be pruned (missing from store) and a
	// concurrent entry created DURING List.
	goneWorker := cluster.Worker{
		Metadata: cluster.WorkerMetadata{Name: "wk-gone", ResourceVersion: "1"},
		Status:   cluster.WorkerStatus{State: v1.RunWorking},
	}
	m.syncEntry(goneWorker)

	// Start an in-flight status read for wk-gone so we can prove Forget prevents cache repopulation.
	gate := make(chan struct{})
	started := make(chan struct{}, 1)
	var execCalls atomic.Int64
	m.reader = newStatusReader(func(string, []byte, ...string) ([]byte, error) {
		if execCalls.Add(1) == 1 {
			started <- struct{}{}
			<-gate
		}
		return []byte("ALIVE\n" + residentStatusMarker + "\n{\"turn\":1,\"waiting\":false}\n" + residentBranchMarker + "\nmain\n" + residentDiffMarker + "\n"), nil
	}, make(chan struct{}, looks), func() time.Duration { return time.Hour })

	readDone := make(chan error, 1)
	go func() {
		_, err := m.reader.Read(context.Background(), devinWorker(t), "wk-gone", "sbx-wk-gone", "/work")
		readDone <- err
	}()
	<-started

	var concurrentID string
	var once sync.Once
	c.store.mu.Lock()
	c.store.onList = func() {
		once.Do(func() {
			r, err := m.Create(residentReq("lead-1", "concurrent-new"))
			if err == nil {
				concurrentID = r.ID
			}
		})
	}
	c.store.mu.Unlock()

	var wg sync.WaitGroup
	m.reconcileOnce(context.Background(), &wg)
	wg.Wait()
	close(gate)
	if err := <-readDone; err != nil {
		t.Fatalf("in-flight Read returned unexpected error: %v", err)
	}

	m.mu.Lock()
	_, hasGone := m.runs["wk-gone"]
	_, hasNew := m.runs[concurrentID]
	m.mu.Unlock()
	if hasGone {
		t.Error("wk-gone should have been pruned")
	}
	if concurrentID == "" || !hasNew {
		t.Errorf("concurrently created worker %q was erroneously pruned", concurrentID)
	}

	// Because pruneDeleted called Forget("wk-gone") while read was in flight,
	// completing that in-flight read must NOT have populated reader.cached["wk-gone"].
	m.reader.mu.Lock()
	_, cached := m.reader.cached["wk-gone"]
	m.reader.mu.Unlock()
	if cached {
		t.Error("in-flight read repopulated statusReader cache after Forget")
	}
}

func TestConcurrentDeleteDuringSetupCleansUpOrphanedResources(t *testing.T) {
	c := newFakeResidentCluster()
	m := newTestController(t, c, "ctrl-del-setup", nil)

	// Delete the Worker from the store right as CreateSandbox runs, simulating a
	// concurrent Delete handled by another replica.
	c.mu.Lock()
	c.onCreateSbx = func(id, _ string) {
		if err := c.store.Delete(context.Background(), id); err != nil {
			t.Errorf("delete during CreateSandbox: %v", err)
		}
	}
	c.mu.Unlock()

	run, err := m.Create(residentReq("lead-1", "del-race"))
	if err != nil {
		t.Fatal(err)
	}
	m.Resume()

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		c.mu.Lock()
		deleted := strings.Join(c.deleted, ",")
		c.mu.Unlock()
		if strings.Contains(deleted, "sandbox:sbx-"+run.ID) && strings.Contains(deleted, "volume:"+run.ID) {
			return
		}
		pause(context.Background(), 5*time.Millisecond)
	}
	c.mu.Lock()
	deleted := strings.Join(c.deleted, ",")
	c.mu.Unlock()
	t.Fatalf("orphaned sandbox/volume not cleaned up after concurrent delete: %q", deleted)
}

func TestLeadershipLossWaitsForReconcilersAndPreservesWatch(t *testing.T) {
	c := newFakeResidentCluster()
	c.holdClone = make(chan struct{})

	c1 := newTestController(t, c, "leader-1", nil)
	c2 := newTestController(t, c, "leader-2", nil)
	c1.Resume()

	deadline := time.Now().Add(2 * time.Second)
	for !c1.isLeader.Load() && time.Now().Before(deadline) {
		pause(context.Background(), 5*time.Millisecond)
	}
	if !c1.isLeader.Load() {
		t.Fatal("leader-1 did not become leader")
	}

	run, err := c1.Create(residentReq("lead-1", "handover"))
	if err != nil {
		t.Fatal(err)
	}
	// Open a Watch on leader-1 BEFORE it loses leadership.
	_, ch, err := c1.Watch(run.ID)
	if err != nil {
		t.Fatal(err)
	}
	until(t, c1, run.ID, inState(v1.RunCloning))

	// Force leader-1 to lose the Lease while its clone reconciler is still blocked.
	var releasedWhileBlocked atomic.Bool
	var releasedCh = make(chan struct{}, 1)
	var cloneOpen atomic.Bool
	c.lease.mu.Lock()
	c.lease.onRelease = func(holder string) {
		if holder == "leader-1" {
			if !cloneOpen.Load() {
				releasedWhileBlocked.Store(true)
			}
			select {
			case releasedCh <- struct{}{}:
			default:
			}
		}
	}
	c.lease.holder = "leader-2"
	c.lease.expires = time.Now().Add(time.Minute)
	c.lease.mu.Unlock()

	// Wait past a lease renewal interval while clone is still blocked: leader-1
	// must NOT call Release until its active reconciler finishes.
	pause(context.Background(), 40*time.Millisecond)
	if releasedWhileBlocked.Load() {
		t.Fatal("leader-1 called Release before its active reconciler finished")
	}

	// Unblock clone so leader-1's reconciler finishes and Release runs.
	cloneOpen.Store(true)
	close(c.holdClone)
	select {
	case <-releasedCh:
	case <-time.After(2 * time.Second):
		t.Fatal("leader-1 did not release after its active reconciler finished")
	}

	// Start leader-2 to take over and finish turn 1.
	sbx := "sbx-" + run.ID
	c.setStatus(t, sbx, map[string]any{"turn": 1, "waiting": true, "report": "done by leader-2", "last_seq": 0})
	c2.Resume()

	// leader-1 (now standby) must keep updating Watch channels opened while it was leader!
	got := until(t, c1, run.ID, inState(v1.RunWaiting))
	if got.Report != "done by leader-2" {
		t.Errorf("watch on demoted leader-1 = %+v, want report from leader-2", got)
	}
	select {
	case <-ch:
	default:
	}
}
