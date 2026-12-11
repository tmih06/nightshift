package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	v1 "github.com/tmih06/nightshift/api/v1"
)

func BenchmarkWorkerWatch(b *testing.B) {
	for _, n := range []int{20, 200} {
		b.Run(strconv.Itoa(n), func(b *testing.B) { benchmarkWorkerWatch(b, n) })
	}
}

func benchmarkWorkerWatch(b *testing.B, n int) {
	b.Helper()
	var payload strings.Builder
	emit := func(i int, state string) {
		if _, err := fmt.Fprintf(&payload, "event: run\ndata: {\"id\":\"wk-%d\",\"name\":\"worker-%d\",\"state\":%q}\n\n", i, i, state); err != nil {
			b.Fatal(err)
		}
	}
	for i := range 2 * n {
		emit(i%n, v1.RunWorking)
	}
	emit(n-1, v1.RunWaiting)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		if _, err := io.WriteString(w, payload.String()); err != nil {
			b.Errorf("write watch: %v", err)
		}
	}))
	b.Cleanup(server.Close)
	api, _, err := connect(context.Background(), options{api: server.URL, token: "full-token"})
	if err != nil {
		b.Fatal(err)
	}
	id := fmt.Sprintf("wk-%d", n-1)
	target := waitTarget{parent: "lead", ids: []string{fmt.Sprintf("worker-%d", n-1)}}
	b.ReportAllocs()
	for b.Loop() {
		states, ready, err := watchWorkers(b.Context(), api, target)
		if err != nil || !ready || states[id].State != v1.RunWaiting {
			b.Fatalf("watch: ready=%v err=%v", ready, err)
		}
	}
}

func TestWorkersReadyAnyAndAll(t *testing.T) {
	waiting := v1.Run{ID: "one", State: v1.RunWaiting}
	working := v1.Run{ID: "two", State: v1.RunWorking}
	runs := map[string]v1.Run{waiting.ID: waiting, working.ID: working}
	if !workersReady(runs, 0, false) {
		t.Fatal("any did not accept a waiting worker")
	}
	if workersReady(runs, 0, true) {
		t.Fatal("all accepted while one worker was working")
	}
	runs[working.ID] = v1.Run{ID: working.ID, State: v1.RunDone}
	if !workersReady(runs, 0, true) {
		t.Fatal("all rejected terminal workers")
	}
	if workersReady(runs, 3, true) {
		t.Fatal("all accepted before every named worker appeared")
	}
	if workersReady(nil, 0, false) {
		t.Fatal("an empty worker set is never ready")
	}
}

func TestWorkersReadyCountsADeletionAsResolved(t *testing.T) {
	deleted := v1.Run{ID: "one", Deleted: true}
	if !workersReady(map[string]v1.Run{deleted.ID: deleted}, 1, true) {
		t.Fatal("a deleted worker did not resolve the wait")
	}
}

func TestWorkerStateLineLeadsWithState(t *testing.T) {
	got := workerStateLine(v1.Run{ID: "wk-one", State: v1.RunWaiting, Question: "which branch?"})
	want := `wk-one waiting question="which branch?"`
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestWorkerStateLineMarksADeletedWorker(t *testing.T) {
	got := workerStateLine(v1.Run{ID: "wk-one", State: v1.RunWorking, Deleted: true})
	if got != "wk-one deleted" {
		t.Fatalf("got %q", got)
	}
}

func TestWorkerStatesTextNamesUnknownWorkers(t *testing.T) {
	got := workerStatesText([]v1.Run{{ID: "wk-one", State: v1.RunWorking}}, []string{"wk-one", "wk-gone"})
	if !strings.Contains(got, "wk-gone unknown") {
		t.Fatalf("got %q", got)
	}
}

func TestWorkerTokenCommandNeedsFullToken(t *testing.T) {
	if err := workersToken(options{}, []string{"--parent", "lead"}); err == nil {
		t.Fatal("workers token without a full token succeeded")
	}
}

type workerCall struct {
	method string
	path   string
	query  string
	body   string
}

type workerAPIServer struct {
	mu         sync.Mutex
	calls      []workerCall
	workers    []v1.Run
	created    v1.Run
	transcript v1.RunTranscript
	diff       v1.RunDiff
	failList   bool
	// closeWatch ends every watch stream after its snapshot, exercising the
	// wait's reconnect; snapshots serves connection n its own worker set.
	closeWatch bool
	snapshots  [][]v1.Run
	watches    int
}

func newWorkerAPIServer(t *testing.T) (*httptest.Server, *workerAPIServer) {
	t.Helper()
	fake := &workerAPIServer{
		created: v1.Run{ID: "wk-build", Name: "build", Parent: "lead", State: v1.RunStarting, Resident: true},
		workers: []v1.Run{
			{ID: "wk-build", Name: "build", Parent: "lead", State: v1.RunWaiting, Question: "which branch?", ResourceVersion: "101"},
			{ID: "wk-test", Name: "test", Parent: "lead", State: v1.RunWorking, ResourceVersion: "102"},
		},
		transcript: v1.RunTranscript{
			Events: []v1.WorkerEvent{{Type: "tool", Tool: "read", Output: "file contents"}},
			Next:   42,
		},
		diff: v1.RunDiff{Stat: " file.go | 2 +-\n", Diff: "diff --git a/file.go b/file.go\n"},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/runs", func(w http.ResponseWriter, r *http.Request) {
		body := readBody(t, r)
		fake.record(r, body)
		switch r.Method {
		case http.MethodPost:
			var req v1.RunRequest
			if err := json.Unmarshal([]byte(body), &req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			run := fake.created
			run.Source = req.Source
			run.Pool = req.Pool
			run.Model = req.Model
			run.Name = req.Name
			run.Parent = req.Parent
			run.Resident = req.Resident
			writeJSON(t, w, run)
		case http.MethodGet:
			workers, fail := fake.listed()
			if fail {
				http.Error(w, "cluster unavailable", http.StatusServiceUnavailable)
				return
			}
			parent := r.URL.Query().Get("parent")
			out := make([]v1.Run, 0, len(workers))
			for i := range workers {
				if parent == "" || workers[i].Parent == parent {
					out = append(out, workers[i])
				}
			}
			writeJSON(t, w, v1.Runs{Runs: out})
		default:
			http.Error(w, "method", http.StatusMethodNotAllowed)
		}
	})
	mux.HandleFunc("/v1/runs/watch", func(w http.ResponseWriter, r *http.Request) {
		fake.record(r, "")
		fake.serveWatch(t, w, r)
	})
	mux.HandleFunc("/v1/runs/", func(w http.ResponseWriter, r *http.Request) {
		body := readBody(t, r)
		fake.record(r, body)
		path := strings.TrimPrefix(r.URL.Path, "/v1/runs/")
		switch {
		case strings.HasSuffix(path, "/messages") && r.Method == http.MethodPost:
			var req v1.RunMessageRequest
			if err := json.Unmarshal([]byte(body), &req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			writeJSON(t, w, v1.RunMessage{Seq: 7, ID: req.ID, Text: req.Text})
		case strings.HasSuffix(path, "/transcript") && r.Method == http.MethodGet:
			writeJSON(t, w, fake.transcript)
		case strings.HasSuffix(path, "/diff") && r.Method == http.MethodGet:
			writeJSON(t, w, fake.diff)
		case r.Method == http.MethodGet:
			writeJSON(t, w, fake.workers[0])
		case r.Method == http.MethodDelete:
			w.WriteHeader(http.StatusNoContent)
		default:
			http.Error(w, "method", http.StatusMethodNotAllowed)
		}
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return server, fake
}

// serveWatch streams the fake's workers as run events, the way the native
// watch opens with a snapshot, then holds the stream until the client leaves
// or closes it at once when closeWatch is set.
func (f *workerAPIServer) serveWatch(t *testing.T, w http.ResponseWriter, r *http.Request) {
	t.Helper()
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "no flush", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)
	f.mu.Lock()
	f.watches++
	n := f.watches
	workers := append([]v1.Run{}, f.workers...)
	if n <= len(f.snapshots) {
		workers = f.snapshots[n-1]
	}
	closeIt := f.closeWatch
	f.mu.Unlock()
	for i := range workers {
		raw, err := json.Marshal(workers[i])
		if err != nil {
			t.Errorf("marshal a worker: %v", err)
			return
		}
		rv := workers[i].ResourceVersion
		if rv == "" {
			rv = "100"
		}
		if _, err := fmt.Fprintf(w, "id: %s\nevent: run\ndata: %s\n\n", rv, raw); err != nil {
			return
		}
		flusher.Flush()
	}
	if closeIt {
		return
	}
	<-r.Context().Done()
}

func (f *workerAPIServer) listed() ([]v1.Run, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]v1.Run{}, f.workers...), f.failList
}

func readBody(t *testing.T, r *http.Request) string {
	t.Helper()
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		t.Fatalf("read request body: %v", err)
	}
	return string(raw)
}

func writeJSON(t *testing.T, w http.ResponseWriter, v any) {
	t.Helper()
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(v); err != nil {
		t.Fatalf("write response: %v", err)
	}
}

func (f *workerAPIServer) record(r *http.Request, body string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, workerCall{method: r.Method, path: r.URL.Path, query: r.URL.RawQuery, body: body})
}

func (f *workerAPIServer) recorded() []workerCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]workerCall{}, f.calls...)
}

func captureStdout(t *testing.T, fn func() error) (string, error) {
	t.Helper()
	old := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe stdout: %v", err)
	}
	os.Stdout = w
	runErr := fn()
	if err := w.Close(); err != nil {
		t.Fatalf("close stdout pipe: %v", err)
	}
	os.Stdout = old
	raw, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("read stdout pipe: %v", err)
	}
	if err := r.Close(); err != nil {
		t.Fatalf("close stdout reader: %v", err)
	}
	return string(raw), runErr
}

func runWorkerCommand(t *testing.T, server *httptest.Server, args ...string) (string, error) {
	t.Helper()
	return captureStdout(t, func() error {
		return runWorkers(options{api: server.URL, token: "full-token"}, args)
	})
}

func TestWorkersSpawnPostsAResidentWorker(t *testing.T) {
	server, fake := newWorkerAPIServer(t)
	out, err := runWorkerCommand(t, server, "spawn",
		"--repo", "https://github.com/acme/repo.git", "--task", "fix the tests",
		"--name", "build", "--parent", "lead", "--model", "openai/gpt-5")
	if err != nil {
		t.Fatalf("spawn: %v", err)
	}
	if out != "spawned wk-build starting\n" {
		t.Fatalf("stdout = %q", out)
	}
	calls := fake.recorded()
	if len(calls) != 1 || calls[0].method != http.MethodPost || calls[0].path != "/v1/runs" {
		t.Fatalf("calls = %#v", calls)
	}
	var req v1.RunRequest
	if err := json.Unmarshal([]byte(calls[0].body), &req); err != nil {
		t.Fatalf("decode create body: %v", err)
	}
	if req.Source.CloneURL != "https://github.com/acme/repo.git" || req.Prompt != "fix the tests" ||
		req.Pool != "" || req.Agent != "" || !req.Resident || req.Name != "build" || req.Parent != "lead" ||
		req.Model != "openai/gpt-5" {
		t.Fatalf("create request = %#v", req)
	}
}

// The server knows which agents run as workers, so the CLI names one and does
// not judge it.
func TestWorkersSpawnNamesTheAgentForTheServerToPlace(t *testing.T) {
	server, fake := newWorkerAPIServer(t)
	if _, err := runWorkerCommand(t, server, "spawn", "--repo", "https://github.com/acme/repo.git", "--task", "x", "--agent", "devin"); err != nil {
		t.Fatalf("spawn: %v", err)
	}
	calls := fake.recorded()
	if len(calls) != 1 {
		t.Fatalf("calls = %#v", calls)
	}
	var req v1.RunRequest
	if err := json.Unmarshal([]byte(calls[0].body), &req); err != nil {
		t.Fatalf("decode create body: %v", err)
	}
	if req.Agent != "devin" || req.Pool != "" {
		t.Fatalf("create request = %#v", req)
	}
}

func TestWorkersMessagePostsTheInboxMessage(t *testing.T) {
	server, fake := newWorkerAPIServer(t)
	out, err := runWorkerCommand(t, server, "message", "wk-build", "--text", "use main", "--id", "answer-1")
	if err != nil {
		t.Fatalf("message: %v", err)
	}
	if out != "queued wk-build seq 7\n" {
		t.Fatalf("stdout = %q", out)
	}
	calls := fake.recorded()
	if len(calls) != 1 || calls[0].path != "/v1/runs/wk-build/messages" {
		t.Fatalf("calls = %#v", calls)
	}
	var req v1.RunMessageRequest
	if err := json.Unmarshal([]byte(calls[0].body), &req); err != nil {
		t.Fatalf("decode message body: %v", err)
	}
	if req.Text != "use main" || req.ID != "answer-1" {
		t.Fatalf("message request = %#v", req)
	}
}

func TestWorkersListScopesToParentAndPrintsState(t *testing.T) {
	server, fake := newWorkerAPIServer(t)
	out, err := runWorkerCommand(t, server, "list", "--parent", "lead")
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if !strings.Contains(out, `wk-build waiting question="which branch?"`) || !strings.Contains(out, "wk-test working") {
		t.Fatalf("stdout = %q", out)
	}
	calls := fake.recorded()
	if len(calls) != 1 || calls[0].query != "parent=lead" {
		t.Fatalf("calls = %#v", calls)
	}
}

func TestWorkersWaitWatchesAndReturnsReadyStates(t *testing.T) {
	server, fake := newWorkerAPIServer(t)
	out, err := runWorkerCommand(t, server, "wait", "wk-build", "--timeout", "5", "--parent", "lead")
	if err != nil {
		t.Fatalf("wait: %v", err)
	}
	if !strings.HasPrefix(out, "ready\n") || !strings.Contains(out, `wk-build waiting question="which branch?"`) {
		t.Fatalf("stdout = %q", out)
	}
	var watch *workerCall
	for i := range fake.recorded() {
		call := fake.recorded()[i]
		if call.path == "/v1/runs/watch" {
			c := call
			watch = &c
		}
	}
	if watch == nil {
		t.Fatal("the wait never opened the watch")
	}
	if strings.Contains(watch.query, "after=") {
		t.Fatalf("the first watch did not ask for a snapshot: %q", watch.query)
	}
}

func TestWorkersWaitMatchesBothIDAndName(t *testing.T) {
	server, fake := newWorkerAPIServer(t)
	fake.workers = []v1.Run{
		{ID: "wk-other", Name: "other", Parent: "lead", State: v1.RunWorking},
		{ID: "wk-build", Name: "build", Parent: "lead", State: v1.RunWaiting},
		{ID: "wk-test", Name: "test", Parent: "lead", State: v1.RunDone},
	}
	out, err := runWorkerCommand(t, server, "wait", "build", "wk-test", "--all", "--timeout", "1")
	if want := "ready\nwk-build waiting\nwk-test done\n"; err != nil || out != want {
		t.Fatalf("wait = %q, %v; want %q", out, err, want)
	}
}

func TestWorkersWaitSurfacesListErrors(t *testing.T) {
	server, fake := newWorkerAPIServer(t)
	fake.failList = true
	_, err := runWorkerCommand(t, server, "wait", "wk-build", "--timeout", "5", "--parent", "lead")
	if err == nil {
		t.Fatal("wait hid the list error")
	}
}

func TestWorkersWaitTimesOutCleanly(t *testing.T) {
	server, fake := newWorkerAPIServer(t)
	fake.workers = []v1.Run{{ID: "wk-test", Name: "test", Parent: "lead", State: v1.RunWorking, ResourceVersion: "102"}}
	out, err := runWorkerCommand(t, server, "wait", "--timeout", "1", "--parent", "lead")
	if err != nil {
		t.Fatalf("wait: %v", err)
	}
	if !strings.HasPrefix(out, "timeout\n") || !strings.Contains(out, "wk-test working") {
		t.Fatalf("stdout = %q", out)
	}
}

func TestWorkersWaitWithNothingToWaitFor(t *testing.T) {
	server, fake := newWorkerAPIServer(t)
	fake.workers = nil
	out, err := runWorkerCommand(t, server, "wait", "--timeout", "5", "--parent", "lead")
	if err != nil {
		t.Fatalf("wait: %v", err)
	}
	if !strings.Contains(out, "nothing to wait for") {
		t.Fatalf("stdout = %q", out)
	}
	for _, call := range fake.recorded() {
		if call.path == "/v1/runs/watch" {
			t.Fatal("an empty wait opened the watch")
		}
	}
}

func TestWorkersWaitRejectsAnUnknownWorker(t *testing.T) {
	server, _ := newWorkerAPIServer(t)
	_, err := runWorkerCommand(t, server, "wait", "wk-gone", "--timeout", "5", "--parent", "lead")
	if err == nil || !strings.Contains(err.Error(), `unknown worker "wk-gone"`) {
		t.Fatalf("wait error = %v", err)
	}
}

func TestWorkersWaitReconnectsAClosedStream(t *testing.T) {
	server, fake := newWorkerAPIServer(t)
	fake.closeWatch = true
	fake.snapshots = [][]v1.Run{
		{{ID: "wk-build", Name: "build", Parent: "lead", State: v1.RunWorking, ResourceVersion: "101"}},
		{{ID: "wk-build", Name: "build", Parent: "lead", State: v1.RunWaiting, ResourceVersion: "103"}},
	}
	out, err := runWorkerCommand(t, server, "wait", "--timeout", "30", "--parent", "lead")
	if err != nil {
		t.Fatalf("wait: %v", err)
	}
	if !strings.HasPrefix(out, "ready\n") || !strings.Contains(out, "wk-build waiting") {
		t.Fatalf("stdout = %q", out)
	}
	if fake.watches < 2 {
		t.Fatalf("the wait connected only %d times", fake.watches)
	}
}

func TestWorkersWaitSaysWhenAWorkerIsDeleted(t *testing.T) {
	server, fake := newWorkerAPIServer(t)
	fake.snapshots = [][]v1.Run{{
		{ID: "wk-build", Name: "build", Parent: "lead", State: v1.RunWorking, ResourceVersion: "101"},
		{ID: "wk-test", Name: "test", Parent: "lead", State: v1.RunWorking, Deleted: true, ResourceVersion: "104"},
	}}
	out, err := runWorkerCommand(t, server, "wait", "wk-test", "--timeout", "5", "--parent", "lead")
	if err != nil {
		t.Fatalf("wait: %v", err)
	}
	if !strings.HasPrefix(out, "ready\n") {
		t.Fatalf("stdout = %q", out)
	}
	if !strings.Contains(out, "wk-test deleted") {
		t.Fatalf("the deletion never reached the output: %q", out)
	}
	if strings.Contains(out, "wk-test working") {
		t.Fatalf("the deletion was silent behind its last state: %q", out)
	}
}

func TestWatchWorkersStopsWhenCancelled(t *testing.T) {
	server, fake := newWorkerAPIServer(t)
	fake.workers = []v1.Run{{ID: "wk-test", Parent: "lead", State: v1.RunWorking, ResourceVersion: "102"}}
	api, _, err := connect(context.Background(), options{api: server.URL, token: "full-token"})
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(300*time.Millisecond, cancel)
	done := make(chan error, 1)
	go func() {
		_, ready, err := watchWorkers(ctx, api, waitTarget{parent: "lead"})
		if ready {
			done <- errors.New("a cancelled wait reported ready")
			return
		}
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "context canceled") {
			t.Fatalf("err = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a cancelled wait never returned")
	}
}

func TestWorkersGetReadsSummaryTranscriptAndDiff(t *testing.T) {
	server, fake := newWorkerAPIServer(t)
	out, err := runWorkerCommand(t, server, "get", "wk-build")
	if err != nil || !strings.Contains(out, "wk-build waiting") {
		t.Fatalf("summary out=%q err=%v", out, err)
	}
	out, err = runWorkerCommand(t, server, "get", "wk-build", "--view", "transcript", "--after", "12", "--limit", "3")
	if err != nil || !strings.Contains(out, "tool read file contents") || !strings.Contains(out, "next 42 truncated false") {
		t.Fatalf("transcript out=%q err=%v", out, err)
	}
	out, err = runWorkerCommand(t, server, "get", "wk-build", "--view", "diff")
	if err != nil || !strings.Contains(out, "file.go | 2 +-") || !strings.Contains(out, "diff --git") {
		t.Fatalf("diff out=%q err=%v", out, err)
	}
	calls := fake.recorded()
	if len(calls) != 3 {
		t.Fatalf("calls = %#v", calls)
	}
	if !strings.Contains(calls[1].query, "after=12") || !strings.Contains(calls[1].query, "limit=3") {
		t.Fatalf("transcript query = %q", calls[1].query)
	}
	if !strings.Contains(calls[2].query, "stat=false") {
		t.Fatalf("diff query = %q", calls[2].query)
	}
}

func TestWorkersStopGetsFinalStateThenDeletesWithKeep(t *testing.T) {
	server, fake := newWorkerAPIServer(t)
	out, err := runWorkerCommand(t, server, "stop", "wk-build", "--keep")
	if err != nil {
		t.Fatalf("stop: %v", err)
	}
	if out != "stopped wk-build final waiting\n" {
		t.Fatalf("stdout = %q", out)
	}
	calls := fake.recorded()
	if len(calls) != 2 || calls[0].method != http.MethodGet || calls[1].method != http.MethodDelete {
		t.Fatalf("calls = %#v", calls)
	}
	if calls[1].query != "keep=true" {
		t.Fatalf("delete query = %q", calls[1].query)
	}
}

func TestWorkersTokenPrintsAScopedToken(t *testing.T) {
	server, _ := newWorkerAPIServer(t)
	out, err := runWorkerCommand(t, server, "token", "--parent", "lead")
	if err != nil {
		t.Fatalf("token: %v", err)
	}
	token := strings.TrimSpace(out)
	parent, ok := v1.ParseWorkerToken(token, "full-token")
	if !ok {
		t.Fatal("printed token does not parse")
	}
	if parent != "lead" {
		t.Fatalf("parent = %q", parent)
	}
}
