package runs

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	v1 "github.com/tmih06/nightshift/api/v1"
	"github.com/tmih06/nightshift/internal/services/checkout"
	"github.com/tmih06/nightshift/internal/services/cluster"
)

// fakeVolumes are the volumes of a fake cluster: a directory each, holding the
// events file, which the real read script is run against.
type fakeVolumes struct {
	t     *testing.T
	c     *fakeResidentCluster
	root  string
	reads atomic.Int64

	mu      sync.Mutex
	kept    map[string][]byte
	readers []string
}

func newFakeVolumes(t *testing.T) *fakeVolumes {
	t.Helper()
	return &fakeVolumes{t: t, c: newFakeResidentCluster(), root: t.TempDir(), kept: map[string][]byte{}}
}

// manager is one replica over the cluster, which reconciles nothing.
func (v *fakeVolumes) manager() *Manager {
	ops := v.c.ops("replica", nil)
	ops.Exec = v.exec
	ops.WorkerLinkToken = func(context.Context, string) (string, error) { return linkToken, nil }
	ops.KeepVolume = func(id string, tombstone []byte) error {
		v.mu.Lock()
		defer v.mu.Unlock()
		v.kept[id] = bytes.Clone(tombstone)
		return nil
	}
	ops.KeptVolume = func(id string) ([]byte, error) {
		v.mu.Lock()
		defer v.mu.Unlock()
		return v.kept[id], nil
	}
	ops.KeptVolumes = func() (map[string][]byte, error) {
		v.mu.Lock()
		defer v.mu.Unlock()
		return maps.Clone(v.kept), nil
	}
	remove := ops.DeleteVolume
	ops.DeleteVolume = func(id string) error {
		v.mu.Lock()
		delete(v.kept, id)
		v.mu.Unlock()
		return errors.Join(remove(id), os.RemoveAll(filepath.Join(v.root, id)))
	}
	ops.TranscriptReader = func(_ context.Context, id, _ string) (string, error) {
		v.mu.Lock()
		defer v.mu.Unlock()
		v.readers = append(v.readers, id)
		return "reader-" + id, nil
	}
	m := NewManager(ops)
	m.linkHold = 10 * time.Millisecond
	v.t.Cleanup(func() { m.Close(context.Background()) })
	return m
}

// exec runs the events read script against the pod's volume; anything else is
// the fake cluster's.
func (v *fakeVolumes) exec(pod string, stdin []byte, args ...string) ([]byte, error) {
	if len(args) != 3 || !strings.Contains(args[2], `f="$d/events.jsonl"`) {
		return v.c.handleExec(pod, stdin, args...)
	}
	v.reads.Add(1)
	id, reader := strings.CutPrefix(pod, "reader-")
	if !reader {
		id = strings.TrimPrefix(pod, "sbx-")
		v.c.mu.Lock()
		running := v.c.sandboxes[id] == pod
		v.c.mu.Unlock()
		if !running {
			return nil, errors.New("(NotFound) pod " + pod)
		}
	}
	dir := filepath.Join(v.root, id)
	quoted := checkout.Quote(dir)
	script := strings.NewReplacer(
		`"$HOME/workdesk"`, quoted, cluster.ReaderStateDir, quoted,
		`"$HOME/.nightshift/workdesk"`, checkout.Quote(dir+"/none"),
	).Replace(args[2])
	return shell(v.t.Context(), script, nil)
}

// shell runs script as a pod's shell would, from its standard input.
func shell(ctx context.Context, script string, env []string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "sh", "-s")
	cmd.Stdin, cmd.Env = strings.NewReader(script), env
	return cmd.Output()
}

// volume is the files of one worker's volume, which nothing outside it reaches.
func (v *fakeVolumes) volume(id string) *os.Root {
	v.t.Helper()
	root, err := os.OpenRoot(filepath.Join(v.root, id))
	if err != nil {
		v.t.Fatal(err)
	}
	v.t.Cleanup(func() {
		if err := root.Close(); err != nil {
			v.t.Error(err)
		}
	})
	return root
}

const eventsName = "events.jsonl"

func readFile(t *testing.T, root *os.Root, name string) []byte {
	t.Helper()
	held, err := root.ReadFile(name)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	return held
}

func writeFile(t *testing.T, root *os.Root, name string, data []byte) {
	t.Helper()
	if err := root.WriteFile(name, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

// waitOut waits out one of the intervals that keep reads apart.
func waitOut(t *testing.T, d time.Duration) {
	t.Helper()
	if err := sleep(t.Context(), d); err != nil {
		t.Fatal(err)
	}
}

// worker adds a resident worker with a sandbox and a volume.
func (v *fakeVolumes) worker(id, parent, name string, st cluster.WorkerStatus) {
	v.t.Helper()
	st.Sandbox = "sbx-" + id
	if st.CreatedAt.IsZero() {
		st.CreatedAt = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	}
	if _, _, err := v.c.store.Create(context.Background(), cluster.Worker{
		Metadata: cluster.WorkerMetadata{Name: id, UID: "uid-of-" + id},
		Spec:     cluster.WorkerSpec{Parent: parent, Name: name, Pool: "devin-pool", Resident: true, TimeoutSeconds: 3600},
		Status:   st,
	}); err != nil {
		v.t.Fatal(err)
	}
	v.c.mu.Lock()
	v.c.sandboxes[id], v.c.volumes[id] = st.Sandbox, true
	v.c.mu.Unlock()
	if err := os.MkdirAll(filepath.Join(v.root, id), 0o700); err != nil {
		v.t.Fatal(err)
	}
}

// append writes events to a worker's file and returns them as its link would
// send them: each with the offset where its line ends.
func (v *fakeVolumes) append(id string, events ...v1.WorkerEvent) (from int64, sent []v1.WorkerEvent) {
	v.t.Helper()
	root := v.volume(id)
	held := readFile(v.t, root, eventsName)
	from = int64(len(held))
	for i := range events {
		e := events[i]
		line, err := json.Marshal(e)
		if err != nil {
			v.t.Fatal(err)
		}
		// The offset is where the line ends in the file, not part of it.
		line = bytes.Replace(line, []byte(`"offset":0,`), nil, 1)
		held = append(append(held, line...), '\n')
		e.Offset = int64(len(held))
		sent = append(sent, e)
	}
	writeFile(v.t, root, eventsName, held)
	return from, sent
}

// textEvents are n events with IDs from first.
func textEvents(first, n int) []v1.WorkerEvent {
	events := make([]v1.WorkerEvent, n)
	for i := range events {
		events[i] = v1.WorkerEvent{ID: strconv.Itoa(first + i), Type: "text", Content: fmt.Sprintf("line %d", first+i)}
	}
	return events
}

// readAll pages through a transcript with pages of limit.
func readAll(t *testing.T, m *Manager, id string, limit int) []v1.WorkerEvent {
	t.Helper()
	var all []v1.WorkerEvent
	var after int64
	for range 1000 {
		page, err := m.Transcript(t.Context(), id, v1.TranscriptQuery{After: after, Limit: limit})
		if err != nil {
			t.Fatalf("Transcript(%s, %d): %v", id, after, err)
		}
		raw, err := json.Marshal(page.Events)
		if err != nil {
			t.Fatal(err)
		}
		if len(page.Events) > limit || (len(page.Events) > 1 && len(raw) > v1.MaxTranscriptBytes+len(page.Events)+1) {
			t.Fatalf("a page of %d events and %d bytes", len(page.Events), len(raw))
		}
		all = append(all, page.Events...)
		after = page.Next
		if !page.Truncated {
			return all
		}
	}
	t.Fatal("the transcript never ends")
	return nil
}

func ids(events []v1.WorkerEvent) []string {
	out := make([]string, len(events))
	for i := range events {
		out[i] = events[i].ID
	}
	return out
}

func asJSON(t *testing.T, v any) string {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestTranscriptPagesWithoutGapsOrRepeats(t *testing.T) {
	v := newFakeVolumes(t)
	v.worker("wk-long", "lead-1", "long", cluster.WorkerStatus{State: v1.RunWaiting})
	events := textEvents(1, 260)
	// Pages are bounded by bytes too, and a read of the volume by its chunk.
	for i := 100; i < 220; i++ {
		events[i].Content = strings.Repeat("é", 9000)
	}
	_, sent := v.append("wk-long", events...)
	for _, limit := range []int{100, 7} {
		got := readAll(t, v.manager(), "wk-long", limit)
		if !slices.Equal(ids(got), ids(sent)) {
			t.Fatalf("limit %d read %d events %v...", limit, len(got), ids(got)[:min(len(got), 10)])
		}
		for i := range got {
			if got[i].Offset != sent[i].Offset {
				t.Fatalf("event %s at offset %d, written at %d", got[i].ID, got[i].Offset, sent[i].Offset)
			}
		}
		if long := got[150]; !long.Truncated || len(long.Content) > eventsText+len(eventsCutNote) || !strings.HasSuffix(long.Content, eventsCutNote) {
			t.Errorf("a long event: truncated %v, %d bytes", long.Truncated, len(long.Content))
		}
	}
	// A page from the middle of a cache nobody filled starts at the same place.
	m := v.manager()
	page, err := m.Transcript(t.Context(), "wk-long", v1.TranscriptQuery{After: sent[41].Offset, Limit: 2})
	if err != nil || !slices.Equal(ids(page.Events), []string{"43", "44"}) || !page.Truncated {
		t.Errorf("from the middle: %v %v, %v", ids(page.Events), page.Truncated, err)
	}
}

func TestTranscriptGrowsWithTheFile(t *testing.T) {
	v := newFakeVolumes(t)
	v.worker("wk-grow", "lead-1", "grow", cluster.WorkerStatus{State: v1.RunWorking})
	v.append("wk-grow", textEvents(1, 2)...)
	// A half-written line is not an event yet.
	root := v.volume("wk-grow")
	held := readFile(t, root, eventsName)
	writeFile(t, root, eventsName, append(held, `{"id":"3"`...))
	m := v.manager()
	first, err := m.Transcript(t.Context(), "wk-grow", v1.TranscriptQuery{After: 0, Limit: 100})
	if err != nil || len(first.Events) != 2 || first.Truncated {
		t.Fatalf("first = %+v, %v", first, err)
	}
	writeFile(t, root, eventsName, held)
	v.append("wk-grow", textEvents(3, 1)...)
	next, err := m.Transcript(t.Context(), "wk-grow", v1.TranscriptQuery{After: first.Next, Limit: 100})
	if err != nil || !slices.Equal(ids(next.Events), []string{"3"}) {
		t.Errorf("next = %+v, %v", next, err)
	}
}

// A replica that was fed by the link and one that never saw it answer alike,
// for the transcript and for the thread, and a cold restart changes nothing.
func TestReplicasAnswerByteForByte(t *testing.T) {
	v := newFakeVolumes(t)
	seen := time.Now().UTC()
	v.worker("wk-pair", "lead-1", "pair", cluster.WorkerStatus{State: v1.RunWorking, LinkSeenAt: &seen})
	linked, other := v.manager(), v.manager()
	// Somebody is reading on one replica before the link uploads.
	if _, err := linked.Transcript(t.Context(), "wk-pair", v1.TranscriptQuery{After: 0, Limit: 100}); err != nil {
		t.Fatal(err)
	}
	huge := strings.Repeat("x", 300<<10)
	from, sent := v.append("wk-pair",
		v1.WorkerEvent{ID: "1", Type: "input", Content: "go", RequestID: "wk-pair"},
		v1.WorkerEvent{ID: "2", Type: "tool_call", Tool: "write", CallID: "c1", Input: map[string]any{"path": "a", "text": strings.Repeat("y", 20<<10)}},
		v1.WorkerEvent{ID: "3", Type: "tool_result", Tool: "read", CallID: "c1", Output: strings.Repeat("é", 20<<10)},
		v1.WorkerEvent{ID: "4", Type: "tool_result", Tool: "bash", CallID: "c2", Output: huge},
		v1.WorkerEvent{ID: "5", Type: "usage", StopReason: "stop", Usage: map[string]any{"input_tokens": 10, "cost_usd": 0.25}},
	)
	// The link cuts a line over 256 KiB itself, and says so.
	uploaded := slices.Clone(sent)
	uploaded[3].Output, uploaded[3].Truncated = huge[:eventsText]+eventsCutNote, true
	req := v1.LinkRequest{From: &from, Events: uploaded, Status: map[string]any{}}
	if why := req.Problem(); why != "" {
		t.Fatal(why)
	}
	if _, authorized, err := linked.Link(t.Context(), "wk-pair", linkToken, req); err != nil || !authorized {
		t.Fatalf("link: %v %v", authorized, err)
	}
	waitOut(t, linkLookEvery)

	answers := func(m *Manager) string {
		t.Helper()
		page, err := m.Transcript(t.Context(), "wk-pair", v1.TranscriptQuery{After: 0, Limit: 100})
		if err != nil {
			t.Fatal(err)
		}
		thread, err := m.Thread(t.Context(), "lead-1", "")
		if err != nil {
			t.Fatal(err)
		}
		if len(page.Events) != 5 || len(thread.Entries) == 0 {
			t.Fatalf("%d events, %d entries", len(page.Events), len(thread.Entries))
		}
		return asJSON(t, page) + asJSON(t, thread)
	}
	before := v.reads.Load()
	fromLink := answers(linked)
	if v.reads.Load() != before {
		t.Errorf("the replica the link fed read the volume %d times", v.reads.Load()-before)
	}
	if fromVolume := answers(other); fromVolume != fromLink {
		t.Errorf("replicas differ:\n%.600s\n%.600s", fromLink, fromVolume)
	}
	linked.Close(context.Background())
	if restarted := answers(v.manager()); restarted != fromLink {
		t.Errorf("a restart changed the answer:\n%.600s\n%.600s", fromLink, restarted)
	}
}

// While a link is fresh a page holds no more than it reported, so a replica
// that reads the volume cannot run ahead of one that was fed.
func TestLiveTranscriptStopsWhereTheLinkHasGot(t *testing.T) {
	v := newFakeVolumes(t)
	_, sent := func() (int64, []v1.WorkerEvent) {
		seen := time.Now().UTC()
		v.worker("wk-live", "lead-1", "live", cluster.WorkerStatus{State: v1.RunWorking, LinkSeenAt: &seen})
		return v.append("wk-live", textEvents(1, 3)...)
	}()
	w, err := v.c.store.Get(t.Context(), "wk-live")
	if err != nil {
		t.Fatal(err)
	}
	w.Status.EventsOffset = sent[1].Offset
	if _, err := v.c.store.UpdateStatus(t.Context(), "wk-live", "", w.Status); err != nil {
		t.Fatal(err)
	}
	page, err := v.manager().Transcript(t.Context(), "wk-live", v1.TranscriptQuery{After: 0, Limit: 100})
	if err != nil || !slices.Equal(ids(page.Events), []string{"1", "2"}) || page.Truncated {
		t.Errorf("page = %v %v, %v", ids(page.Events), page.Truncated, err)
	}
}

func TestAGapInTheLinkIsFilledFromTheVolume(t *testing.T) {
	v := newFakeVolumes(t)
	v.worker("wk-gap", "lead-1", "gap", cluster.WorkerStatus{State: v1.RunWorking})
	m := v.manager()
	v.append("wk-gap", textEvents(1, 1)...)
	if _, err := m.Transcript(t.Context(), "wk-gap", v1.TranscriptQuery{After: 0, Limit: 100}); err != nil {
		t.Fatal(err)
	}
	v.append("wk-gap", textEvents(2, 1)...)
	from, third := v.append("wk-gap", textEvents(3, 1)...)
	// Only the third batch reaches this replica.
	m.transcripts.feed("wk-gap", "uid-of-wk-gap", &from, third)
	waitOut(t, liveReread)
	if got := ids(readAll(t, m, "wk-gap", 100)); !slices.Equal(got, []string{"1", "2", "3"}) {
		t.Errorf("events = %v", got)
	}
}

func TestADeletedWorkersTranscriptComesFromItsKeptVolume(t *testing.T) {
	v := newFakeVolumes(t)
	v.worker(workerName("lead-1", "gone"), "lead-1", "gone", cluster.WorkerStatus{State: v1.RunWorking})
	id := workerName("lead-1", "gone")
	_, sent := v.append(id, textEvents(1, 3)...)
	m := v.manager()
	if err := m.Delete(id, true); err != nil {
		t.Fatalf("Delete keeping the volume: %v", err)
	}
	if _, _, err := m.Watch(id); !errors.Is(err, checkout.ErrNoRun) {
		t.Errorf("the deleted run is still there: %v", err)
	}
	for name, replica := range map[string]*Manager{"the same replica": m, "a fresh one": v.manager()} {
		own, err := replica.Transcript(t.Context(), id, v1.TranscriptQuery{Parent: "lead-1"})
		if err != nil || !slices.Equal(ids(own.Events), ids(sent)) {
			t.Errorf("%s: owner read %v, %v", name, ids(own.Events), err)
		}
		if _, err := replica.Transcript(t.Context(), id, v1.TranscriptQuery{Parent: "lead-2"}); !errors.Is(err, checkout.ErrNoRun) {
			t.Errorf("%s: another lead read the kept transcript: %v", name, err)
		}
		if got := readAll(t, replica, id, 100); !slices.Equal(ids(got), ids(sent)) {
			t.Errorf("%s read %v", name, ids(got))
		}
		thread, err := replica.Thread(t.Context(), "lead-1", "")
		if err != nil || len(thread.Participants) != 2 || !thread.Participants[1].Deleted || len(thread.Entries) != 3 {
			t.Errorf("%s: thread = %+v, %v", name, thread, err)
		}
	}
	if !slices.Contains(v.readers, id) {
		t.Errorf("readers = %v: the sandbox is gone, so a reader mounts the volume", v.readers)
	}
	// The name stays taken, so no new worker resumes the old conversation.
	_, err := m.Create(v1.RunRequest{
		Source: v1.RunSource{CloneURL: "https://github.com/acme/rocket.git"},
		Prompt: "again", Pool: "devin-pool", Parent: "lead-1", Name: "gone", Resident: true,
	})
	var conflict *checkout.ConflictError
	if !errors.As(err, &conflict) {
		t.Errorf("Create over a kept volume: %v", err)
	}
	// A setup that lost the race to the delete leaves the volume alone.
	m.cleanupOrphanedVolume(id)
	if err := m.Delete(id, true); err != nil {
		t.Errorf("keeping it again: %v", err)
	}
	if got := readAll(t, v.manager(), id, 100); len(got) != 3 {
		t.Errorf("the kept volume lost its events: %v", ids(got))
	}
	if err := m.Delete(id, false); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := v.manager().Transcript(t.Context(), id, v1.TranscriptQuery{After: 0, Limit: 100}); !errors.Is(err, checkout.ErrNoRun) {
		t.Errorf("after the volume went: %v", err)
	}
	if err := m.Delete(id, false); !errors.Is(err, checkout.ErrNoRun) {
		t.Errorf("deleting nothing: %v", err)
	}
}

// A worker still being set up has written nothing. A reader started then would
// hold the volume the clone and the sandbox are about to mount.
func TestNothingMountsAVolumeBeforeItsSandbox(t *testing.T) {
	v := newFakeVolumes(t)
	states := []string{v1.RunQueued, v1.RunCloning, v1.RunStarting, v1.RunFailed}
	for _, state := range states {
		if _, _, err := v.c.store.Create(t.Context(), cluster.Worker{
			Metadata: cluster.WorkerMetadata{Name: "wk-" + state, UID: "uid-of-" + state},
			Spec:     cluster.WorkerSpec{Parent: "lead-1", Name: state, Pool: "devin-pool", Resident: true},
			Status:   cluster.WorkerStatus{State: state},
		}); err != nil {
			t.Fatal(err)
		}
		v.c.mu.Lock()
		v.c.volumes["wk-"+state] = true
		v.c.mu.Unlock()
		if err := os.MkdirAll(filepath.Join(v.root, "wk-"+state), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	m := v.manager()
	for _, state := range states {
		if got := readAll(t, m, "wk-"+state, 100); len(got) != 0 {
			t.Errorf("%s worker's events = %v", state, ids(got))
		}
	}
	// Deleted before it had a sandbox, it still never had one.
	if err := m.Delete("wk-"+v1.RunFailed, true); err != nil {
		t.Fatal(err)
	}
	if got := readAll(t, v.manager(), "wk-"+v1.RunFailed, 100); len(got) != 0 {
		t.Errorf("kept worker's events = %v", ids(got))
	}
	thread, err := m.Thread(t.Context(), "lead-1", "")
	if err != nil {
		t.Fatalf("Thread: %v", err)
	}
	for _, p := range thread.Participants {
		if p.Unavailable != "" {
			t.Errorf("participant %s unavailable = %q", p.ID, p.Unavailable)
		}
	}
	if len(v.readers) != 0 {
		t.Errorf("readers = %v", v.readers)
	}
}

// A run over and gone quiet is read through its sandbox while that answers, and
// through a reader once it does not. A running one never gets a reader, which
// would hold its volume.
func TestOnlyAFinishedOrGoneSandboxIsReadAroundIts(t *testing.T) {
	v := newFakeVolumes(t)
	v.worker("wk-up", "lead-1", "up", cluster.WorkerStatus{State: v1.RunWorking})
	v.worker("wk-down", "lead-1", "down", cluster.WorkerStatus{State: v1.RunFailed})
	v.append("wk-up", textEvents(1, 1)...)
	v.append("wk-down", textEvents(1, 1)...)
	v.c.mu.Lock()
	v.c.sandboxes["wk-up"], v.c.sandboxes["wk-down"] = "restarting", "restarting"
	v.c.mu.Unlock()
	m := v.manager()
	if _, err := m.Transcript(t.Context(), "wk-up", v1.TranscriptQuery{After: 0, Limit: 100}); err == nil {
		t.Error("a running worker with a restarting pod was read some other way")
	}
	if got := readAll(t, m, "wk-down", 100); len(got) != 1 {
		t.Errorf("a failed worker's events = %v", ids(got))
	}
	if !slices.Equal(v.readers, []string{"wk-down"}) {
		t.Errorf("readers = %v", v.readers)
	}
	thread, err := m.Thread(t.Context(), "lead-1", "")
	if err != nil || len(thread.Entries) != 1 {
		t.Fatalf("one unreadable worker hid the other: %+v, %v", thread, err)
	}
	for _, p := range thread.Participants {
		if (p.ID == "wk-up") != (p.Unavailable != "") {
			t.Errorf("participant %s unavailable = %q", p.ID, p.Unavailable)
		}
	}
}

func TestAnIdleFinishedRunIsNotReadAgainAndAgain(t *testing.T) {
	v := newFakeVolumes(t)
	v.worker("wk-done", "lead-1", "done", cluster.WorkerStatus{State: v1.RunDone})
	v.append("wk-done", textEvents(1, 2)...)
	m := v.manager()
	for range 20 {
		if _, err := m.Thread(t.Context(), "lead-1", ""); err != nil {
			t.Fatal(err)
		}
	}
	if n := v.reads.Load(); n != 1 {
		t.Errorf("%d volume reads for 20 requests", n)
	}
}

func TestTranscriptCacheIsBounded(t *testing.T) {
	var store transcriptStore
	for i := range 3 * cachedLogs {
		store.log(strconv.Itoa(i), "u")
	}
	if len(store.logs) != cachedLogs {
		t.Errorf("%d logs cached", len(store.logs))
	}
	l := store.log("big", "u")
	var offset int64
	for range 2 * logBytes / eventsText {
		offset += eventsText
		l.add(v1.WorkerEvent{Offset: offset, Content: strings.Repeat("x", eventsText)})
	}
	l.trim(offset)
	if l.size > logBytes || l.high != offset || l.base == 0 || l.events[0].event.Offset <= l.base {
		t.Errorf("size %d, base %d, high %d", l.size, l.base, l.high)
	}
	if store.log("big", "another uid") == l {
		t.Error("a new worker of the same name inherited the old one's events")
	}
}

func TestReplacedPodIsResumedNotFailed(t *testing.T) {
	home := t.TempDir()
	root, err := os.OpenRoot(home)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := root.Close(); err != nil {
			t.Error(err)
		}
	})
	status := func() residentStatus {
		t.Helper()
		out, err := shell(t.Context(), residentStatusScript(devinWorker(t), home), append(os.Environ(), "HOME="+home))
		if err != nil {
			t.Fatal(err)
		}
		st, err := parseResidentStatus(out)
		if err != nil {
			t.Fatal(err)
		}
		return st
	}
	if st := status(); !st.gone {
		t.Errorf("an empty home = %+v, want gone", st)
	}
	// The volume still has the workdesk; the new pod's home has no run script.
	if err := root.Mkdir("workdesk", 0o700); err != nil {
		t.Fatal(err)
	}
	writeFile(t, root, "workdesk/job.json", []byte("{}"))
	st := status()
	if !st.lost || st.gone {
		t.Fatalf("a replaced pod = %+v, want lost", st)
	}

	v := newFakeVolumes(t)
	v.worker("wk-lost", "lead-1", "lost", cluster.WorkerStatus{State: v1.RunWorking})
	m := v.manager()
	w, err := v.c.store.Get(t.Context(), "wk-lost")
	if err != nil {
		t.Fatal(err)
	}
	e := m.syncEntry(w)
	if done := m.applyResidentStatus(t.Context(), e, w, st, time.Now().Add(time.Hour)); done {
		t.Error("the controller stopped watching a worker it restarted")
	}
	v.c.mu.Lock()
	launches := v.c.launchCount["sbx-wk-lost"]
	script := v.c.launchScripts["sbx-wk-lost"]
	v.c.mu.Unlock()
	if launches != 1 || !strings.Contains(script, "nightshift-acp-worker '--agent' devin durable resume --state") || strings.Contains(script, "durable enable") || strings.Contains(script, "--extension") {
		t.Errorf("%d launches of %q", launches, script)
	}
}
