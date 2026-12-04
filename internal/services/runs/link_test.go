package runs

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	v1 "github.com/tmih06/nightshift/api/v1"
	"github.com/tmih06/nightshift/internal/services/cluster"
)

const (
	linkWorkerID = "wk-linked"
	linkToken    = "linked-token"
)

// linkedController is a controller that answers links but reconciles nothing,
// over one worker in the given status.
func linkedController(t *testing.T, st cluster.WorkerStatus, inbox ...cluster.WorkerInboxMessage) (*Manager, *fakeResidentCluster) {
	t.Helper()
	c := newFakeResidentCluster()
	st.Sandbox, st.CreatedAt = "sbx-"+linkWorkerID, time.Now().UTC()
	if _, _, err := c.store.Create(context.Background(), cluster.Worker{
		Metadata: cluster.WorkerMetadata{Name: linkWorkerID},
		Spec:     cluster.WorkerSpec{Resident: true, TimeoutSeconds: 3600},
		Inbox:    inbox,
		Status:   st,
	}); err != nil {
		t.Fatal(err)
	}
	ops := c.ops("link", nil)
	ops.WorkerLinkToken = func(context.Context, string) (string, error) { return linkToken, nil }
	m := NewManager(ops)
	m.linkHold = 50 * time.Millisecond
	t.Cleanup(func() { m.Close(context.Background()) })
	return m, c
}

func link(t *testing.T, m *Manager, req v1.LinkRequest) v1.LinkResponse {
	t.Helper()
	if why := req.Problem(); why != "" {
		t.Fatalf("link request refused: %s", why)
	}
	resp, authorized, err := m.Link(t.Context(), linkWorkerID, linkToken, req)
	if err != nil || !authorized {
		t.Fatalf("Link = %+v, authorized %v, %v", resp, authorized, err)
	}
	return resp
}

func stored(t *testing.T, c *fakeResidentCluster) cluster.WorkerStatus {
	t.Helper()
	w, err := c.store.Get(t.Context(), linkWorkerID)
	if err != nil {
		t.Fatal(err)
	}
	return w.Status
}

func TestLinkAcksOnlyTheEventsItWasSent(t *testing.T) {
	m, c := linkedController(t, cluster.WorkerStatus{State: v1.RunWorking})
	resp := link(t, m, v1.LinkRequest{
		After:  100,
		Events: []v1.WorkerEvent{{Offset: 10}, {Offset: 20}},
		// The events file is far ahead of what this batch carries.
		Status: map[string]any{"status": "placed", "events_offset": 5000},
	})
	if resp.AckedOffset != 20 || stored(t, c).EventsOffset != 20 {
		t.Errorf("acked %d, stored %d, want 20: unsent events and inbox seqs are not acknowledgements", resp.AckedOffset, stored(t, c).EventsOffset)
	}
	again := link(t, m, v1.LinkRequest{Events: []v1.WorkerEvent{{Offset: 10}}, Status: map[string]any{}})
	if again.AckedOffset != 20 {
		t.Errorf("a resent batch acked %d, want the stored 20", again.AckedOffset)
	}
}

func TestLinkNeverAcksWhatItCouldNotRecord(t *testing.T) {
	m, c := linkedController(t, cluster.WorkerStatus{State: v1.RunWorking})
	c.store.statusErr = func(string, string, cluster.WorkerStatus) error { return errors.New("(Conflict)") }
	resp, _, err := m.Link(t.Context(), linkWorkerID, linkToken, v1.LinkRequest{
		Events: []v1.WorkerEvent{{Offset: 10}}, Status: map[string]any{},
	})
	if err == nil {
		t.Errorf("Link acknowledged %d without recording it", resp.AckedOffset)
	}
}

func TestLinkNeverRevivesAFinishedWorker(t *testing.T) {
	m, c := linkedController(t, cluster.WorkerStatus{State: v1.RunFailed, Error: errTurnTimeout})
	resp := link(t, m, v1.LinkRequest{Status: map[string]any{"status": "placed"}})
	if !resp.Stop || stored(t, c).State != v1.RunFailed {
		t.Errorf("stop %v, state %q, want a stop and the worker left failed", resp.Stop, stored(t, c).State)
	}
}

func TestLinkLeavesAWorkerStillBeingSetUp(t *testing.T) {
	m, c := linkedController(t, cluster.WorkerStatus{State: v1.RunStarting})
	link(t, m, v1.LinkRequest{Status: map[string]any{"status": "placed"}})
	if got := stored(t, c).State; got != v1.RunStarting {
		t.Errorf("state = %q: the controller has not recorded the launch yet", got)
	}
}

func TestLinkWaitsOnlyOnceEveryMessageIsAnswered(t *testing.T) {
	msg := cluster.WorkerInboxMessage{Seq: 2, ID: "m-2", Text: "and the tests?"}
	m, c := linkedController(t, cluster.WorkerStatus{State: v1.RunWorking, DeliveredSeq: 1, Question: "old"}, msg)
	idle := map[string]any{"status": "done", "waiting": true, "last_seq": 1}

	resp := link(t, m, v1.LinkRequest{After: 1, Status: idle})
	if len(resp.Messages) != 1 || resp.Messages[0].Seq != 2 {
		t.Fatalf("messages = %+v, want seq 2", resp.Messages)
	}
	if got := stored(t, c).State; got != v1.RunWorking {
		t.Errorf("state with a message still to deliver = %q", got)
	}
	// Applied to the control file, not yet admitted by the worker.
	link(t, m, v1.LinkRequest{After: 2, Status: idle})
	if st := stored(t, c); st.State != v1.RunWorking || st.DeliveredSeq != 2 || st.TurnStartedAt == nil || st.Question != "" {
		t.Errorf("after delivery: %+v, want a new working turn", st)
	}
	resp = link(t, m, v1.LinkRequest{After: 2, Status: map[string]any{"status": "done", "waiting": true, "last_seq": 2, "turn": 2}})
	if st := stored(t, c); st.State != v1.RunWaiting || st.Turn != 2 || len(resp.Messages) != 0 {
		t.Errorf("after the answer: %+v, messages %+v", st, resp.Messages)
	}
}

func TestLinkReadsOmpigSlimStatus(t *testing.T) {
	m, c := linkedController(t, cluster.WorkerStatus{State: v1.RunWorking, Report: "turn one", DiffStat: "1 file", Branch: "run/x"})
	link(t, m, v1.LinkRequest{Status: map[string]any{
		"status":   "placed",
		"progress": map[string]any{"present": true, "checkpoint": map[string]any{"revision": 3, "currentStep": "testing"}},
	}})
	st := stored(t, c)
	if st.Progress == nil || st.Progress.CurrentStep != "testing" {
		t.Errorf("progress = %+v", st.Progress)
	}
	if st.Report != "turn one" || st.DiffStat != "1 file" || st.Branch != "run/x" {
		t.Errorf("a status without them cleared fields: %+v", st)
	}
	link(t, m, v1.LinkRequest{Status: map[string]any{"status": "unanswered", "reason": "turn budget exhausted"}})
	if st := stored(t, c); st.State != v1.RunFailed || st.Error != "turn budget exhausted" {
		t.Errorf("unanswered: %+v", st)
	}
}

func TestLinkHoldsAnIdleRequestAndWakesForAMessage(t *testing.T) {
	m, _ := linkedController(t, cluster.WorkerStatus{State: v1.RunWaiting})
	m.linkHold = 100 * time.Millisecond
	started := time.Now()
	resp := link(t, m, v1.LinkRequest{Status: map[string]any{}})
	if held := time.Since(started); held < m.linkHold || len(resp.Messages) != 0 {
		t.Errorf("held %v with %+v, want an empty answer after %v", held, resp.Messages, m.linkHold)
	}
	m.linkHold = time.Minute
	sent := make(chan struct{})
	time.AfterFunc(50*time.Millisecond, func() {
		defer close(sent)
		if _, err := m.Message(linkWorkerID, v1.RunMessageRequest{Text: "wake"}); err != nil {
			t.Error(err)
		}
	})
	resp = link(t, m, v1.LinkRequest{Status: map[string]any{}})
	<-sent
	if len(resp.Messages) != 1 || !strings.Contains(resp.Messages[0].Text, "wake") {
		t.Errorf("messages = %+v", resp.Messages)
	}
}

// countingStore counts reads of the cluster's Workers.
type countingStore struct {
	WorkerStore

	gets, lists atomic.Int64
}

func (s *countingStore) List(ctx context.Context) ([]cluster.Worker, error) {
	s.lists.Add(1)
	return s.WorkerStore.List(ctx)
}

func (s *countingStore) Get(ctx context.Context, name string) (cluster.Worker, error) {
	s.gets.Add(1)
	return s.WorkerStore.Get(ctx, name)
}

// Ten idle links once cost the API server twenty reads a second.
func TestHeldLinksShareOneClusterRead(t *testing.T) {
	c := newFakeResidentCluster()
	ids := []string{"wk-a", "wk-b", "wk-c", "wk-d", "wk-e"}
	for _, id := range ids {
		if _, _, err := c.store.Create(t.Context(), cluster.Worker{
			Metadata: cluster.WorkerMetadata{Name: id},
			Spec:     cluster.WorkerSpec{Resident: true},
			Status:   cluster.WorkerStatus{State: v1.RunWaiting, Sandbox: "sbx-" + id, CreatedAt: time.Now().UTC()},
		}); err != nil {
			t.Fatal(err)
		}
	}
	ops := c.ops("link", nil)
	ops.WorkerLinkToken = func(context.Context, string) (string, error) { return linkToken, nil }
	store := &countingStore{WorkerStore: ops.Workers}
	ops.Workers = store
	m := NewManager(ops)
	m.linkHold = 3 * linkLookEvery
	t.Cleanup(func() { m.Close(context.Background()) })

	var held sync.WaitGroup
	for _, id := range ids {
		held.Go(func() {
			if _, _, err := m.Link(t.Context(), id, linkToken, v1.LinkRequest{Status: map[string]any{}}); err != nil {
				t.Error(err)
			}
		})
	}
	held.Wait()
	// One read each to record the request, and none per look after that.
	if got := store.gets.Load(); got >= int64(2*len(ids)) {
		t.Errorf("%d held links read single workers %d times", len(ids), got)
	}
	// One list per look between them all, with room for a slow machine.
	if got := store.lists.Load(); got > int64(len(ids)) {
		t.Errorf("%d held links listed the workers %d times in 3 looks", len(ids), got)
	}
}

// failingStore cannot list the Workers.
type failingStore struct {
	WorkerStore

	lists atomic.Int64
}

func (s *failingStore) List(context.Context) ([]cluster.Worker, error) {
	s.lists.Add(1)
	return nil, errors.New("api down")
}

func TestAFailedListIsSharedToo(t *testing.T) {
	c := newFakeResidentCluster()
	ops := c.ops("link", nil)
	store := &failingStore{WorkerStore: ops.Workers}
	ops.Workers = store
	m := NewManager(ops)
	t.Cleanup(func() { m.Close(context.Background()) })

	var waiting sync.WaitGroup
	for range 10 {
		waiting.Go(func() {
			if _, err := m.lookAtWorker(t.Context(), linkWorkerID); err == nil {
				t.Error("a failed list read as a Worker")
			}
		})
	}
	waiting.Wait()
	if got := store.lists.Load(); got != 1 {
		t.Errorf("10 waiting links listed %d times", got)
	}
}

// A worker idle for longer than its timeout once looked overdue as soon as a
// message was queued for it.
func TestAFollowUpStartsANewTurnClock(t *testing.T) {
	old := time.Now().UTC().Add(-3 * time.Hour)
	m, c := linkedController(t, cluster.WorkerStatus{State: v1.RunWaiting, TurnStartedAt: &old, StartedAt: &old},
		cluster.WorkerInboxMessage{Seq: 1, ID: "m1", Text: "follow up"})
	// The worker has not been handed the message yet.
	waiting := v1.LinkRequest{Status: map[string]any{"status": "placed", "waiting": true}}
	link(t, m, waiting)
	first := stored(t, c)
	if first.State != v1.RunWorking || first.TurnStartedAt == nil || time.Since(*first.TurnStartedAt) > time.Minute {
		t.Fatalf("a queued follow-up left %s with a turn started %v", first.State, first.TurnStartedAt)
	}
	// Reporting again must not push the deadline back.
	link(t, m, waiting)
	if got := stored(t, c).TurnStartedAt; got == nil || !got.Equal(*first.TurnStartedAt) {
		t.Errorf("a report moved the turn start from %v to %v", first.TurnStartedAt, got)
	}
}

func TestAFailedTokenDeleteLeavesTheWorkerToRetry(t *testing.T) {
	c := newFakeResidentCluster()
	if _, _, err := c.store.Create(t.Context(), cluster.Worker{
		Metadata: cluster.WorkerMetadata{Name: linkWorkerID},
		Spec:     cluster.WorkerSpec{Resident: true},
		Status:   cluster.WorkerStatus{State: v1.RunDone, CreatedAt: time.Now().UTC()},
	}); err != nil {
		t.Fatal(err)
	}
	failing, deleted := true, 0
	ops := c.ops("link", nil)
	ops.DeleteLinkToken = func(context.Context, string) error {
		if failing {
			return errors.New("api down")
		}
		deleted++
		return nil
	}
	m := NewManager(ops)
	t.Cleanup(func() { m.Close(context.Background()) })

	if err := m.Delete(linkWorkerID, false); err == nil {
		t.Fatal("Delete reported success with the token left behind")
	}
	// Another replica, or a restart, can only retry from the Worker.
	if _, err := c.store.Get(t.Context(), linkWorkerID); err != nil {
		t.Fatalf("the Worker went before its token: %v", err)
	}
	failing = false
	if err := m.Delete(linkWorkerID, false); err != nil || deleted != 1 {
		t.Errorf("the retry: %v, token deleted %d times", err, deleted)
	}
}

func TestLinkRejectsAnotherWorkersToken(t *testing.T) {
	m, c := linkedController(t, cluster.WorkerStatus{State: v1.RunWorking})
	_, authorized, err := m.Link(t.Context(), linkWorkerID, "someone-else", v1.LinkRequest{Status: map[string]any{}})
	if err != nil || authorized || stored(t, c).LinkSeenAt != nil {
		t.Errorf("authorized %v, %v: a wrong token must change nothing", authorized, err)
	}
}

// The link is optional: the egress proxy, and so the token Secret, may be
// missing, or the services may not be allowed to write it.
func TestAWorkerLaunchesWithoutALinkToken(t *testing.T) {
	for name, failure := range map[string]string{
		"no-secret": "(NotFound)",
		"refused":   "(Forbidden)",
	} {
		t.Run(name, func(t *testing.T) {
			c := newFakeResidentCluster()
			ops := c.ops("ctrl-no-link", nil)
			ops.EnsureWorkerLinkToken = func(context.Context, string) (string, error) {
				return "", errors.New(failure)
			}
			m := NewManager(ops)
			m.poll = 5 * time.Millisecond
			t.Cleanup(func() { m.Close(context.Background()) })
			m.Resume()

			run, err := m.Create(residentReq("lead-1", name))
			if err != nil {
				t.Fatal(err)
			}
			until(t, m, run.ID, inState(v1.RunWorking))
		})
	}
}

func TestALinkedTurnStillTimesOut(t *testing.T) {
	past, now := time.Now().UTC().Add(-time.Hour), time.Now().UTC()
	c := newFakeResidentCluster()
	if _, _, err := c.store.Create(context.Background(), cluster.Worker{
		Metadata: cluster.WorkerMetadata{Name: linkWorkerID},
		Spec:     cluster.WorkerSpec{Resident: true, TimeoutSeconds: 1, Source: v1.RunSource{CloneURL: "https://github.com/acme/rocket.git"}},
		Status:   cluster.WorkerStatus{State: v1.RunWorking, Sandbox: "sbx", CreatedAt: past, TurnStartedAt: &past, LinkSeenAt: &now},
	}); err != nil {
		t.Fatal(err)
	}
	m := newTestController(t, c, "ctrl-link-timeout", nil)
	m.Resume()
	got := until(t, m, linkWorkerID, v1.Run.Finished)
	if got.State != v1.RunFailed || !strings.Contains(got.Error, errTurnTimeout) {
		t.Errorf("a linked turn past its deadline ended as %+v", got)
	}
	if n := c.execCount.Load(); n != 0 {
		t.Errorf("a freshly linked worker got %d execs", n)
	}
}

func TestLinkStopsCleanlyWhenWorkerIsDeleted(t *testing.T) {
	t.Run("deleted while poll is held", func(t *testing.T) {
		m, c := linkedController(t, cluster.WorkerStatus{State: v1.RunWaiting, EventsOffset: 42})
		m.linkHold = time.Minute
		deleted := make(chan struct{})
		time.AfterFunc(30*time.Millisecond, func() {
			defer close(deleted)
			if err := c.store.Delete(context.Background(), linkWorkerID); err != nil {
				t.Error(err)
			}
		})
		resp, authorized, err := m.Link(t.Context(), linkWorkerID, linkToken, v1.LinkRequest{Status: map[string]any{}})
		<-deleted
		if err != nil || !authorized {
			t.Fatalf("Link after delete = %+v, authorized %v, err %v", resp, authorized, err)
		}
		if !resp.Stop || resp.AckedOffset != 42 {
			t.Errorf("Link after delete = %+v, want Stop=true AckedOffset=42", resp)
		}
	})

	t.Run("deleted before link records", func(t *testing.T) {
		m, c := linkedController(t, cluster.WorkerStatus{State: v1.RunWaiting, EventsOffset: 42})
		if err := c.store.Delete(t.Context(), linkWorkerID); err != nil {
			t.Fatal(err)
		}
		resp, authorized, err := m.Link(t.Context(), linkWorkerID, linkToken, v1.LinkRequest{
			Events: []v1.WorkerEvent{{Offset: 99}},
			Status: map[string]any{},
		})
		if err != nil || !authorized {
			t.Fatalf("Link on deleted worker = %+v, authorized %v, err %v", resp, authorized, err)
		}
		if !resp.Stop || resp.AckedOffset != 0 {
			t.Errorf("Link on deleted worker = %+v, want Stop=true and AckedOffset=0 (unrecorded events must not be acked)", resp)
		}
	})
}
