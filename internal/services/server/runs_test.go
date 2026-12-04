package server

import (
	"context"
	"encoding/json"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/tmih06/nightshift/api/client"
	v1 "github.com/tmih06/nightshift/api/v1"
	"github.com/tmih06/nightshift/internal/services/checkout"
)

// fakeRuns holds one run, which finishes the first time it is watched twice.
type fakeRuns struct {
	mu       sync.Mutex
	req      v1.RunRequest
	watched  int
	ref      string
	deleted  string
	kept     bool
	messages []v1.RunMessage
	list     []v1.Run
}

func (f *fakeRuns) run(state string) v1.Run {
	now := time.Now().UTC()
	return v1.Run{
		ID: "run-1", State: state, Source: f.req.Source, Pool: f.req.Pool,
		ExternalRef: f.req.ExternalRef, CreatedAt: now, UpdatedAt: now,
	}
}

func (f *fakeRuns) Create(req v1.RunRequest) (v1.Run, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if req.IdempotencyKey == "taken" {
		return v1.Run{}, &checkout.ConflictError{Reason: "taken"}
	}
	f.req = req
	return f.run(v1.RunQueued), nil
}

func (f *fakeRuns) List(ref string) ([]v1.Run, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ref = ref
	return f.list, nil
}

func (f *fakeRuns) Message(id string, req v1.RunMessageRequest) (v1.RunMessage, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if id != "run-1" {
		return v1.RunMessage{}, checkout.ErrNoRun
	}
	if req.ID != "" {
		for _, msg := range f.messages {
			if msg.ID == req.ID {
				return msg, nil
			}
		}
	}
	msg := v1.RunMessage{
		Seq:       int64(len(f.messages) + 1),
		ID:        req.ID,
		Text:      req.Text,
		CreatedAt: time.Now().UTC(),
	}
	f.messages = append(f.messages, msg)
	return msg, nil
}

func (f *fakeRuns) Watch(id string) (v1.Run, <-chan struct{}, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if id != "run-1" {
		return v1.Run{}, nil, checkout.ErrNoRun
	}
	f.watched++
	changed := make(chan struct{})
	close(changed)
	if f.watched > 1 {
		return f.run(v1.RunDone), changed, nil
	}
	return f.run(v1.RunWorking), changed, nil
}

func (f *fakeRuns) Delete(id string, keep bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deleted, f.kept = id, keep
	return nil
}

func (f *fakeRuns) WatchWorkers(ctx context.Context, parent, after string, fn func(v1.Run) error) error {
	<-ctx.Done()
	return ctx.Err()
}

func (f *fakeRuns) Transcript(_ context.Context, id string, query v1.TranscriptQuery) (v1.RunTranscript, error) {
	if id != "run-1" {
		return v1.RunTranscript{}, checkout.ErrNoRun
	}
	return v1.RunTranscript{Events: []v1.WorkerEvent{}, Next: query.After}, nil
}

func (f *fakeRuns) Diff(id string, stat bool) (v1.RunDiff, error) {
	if id != "run-1" {
		return v1.RunDiff{}, checkout.ErrNoRun
	}
	return v1.RunDiff{Stat: " 1 file changed"}, nil
}

func (f *fakeRuns) Wait(ctx context.Context, ids []string, all bool) ([]v1.Run, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestTheClientDrivesRuns(t *testing.T) {
	runs := &fakeRuns{}
	ts := newTestServer(t, &fake{}, func(c *Config) { c.Runs = runs })
	c := newClient(t, ts, token)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	req := v1.RunRequest{
		Source: v1.RunSource{CloneURL: "https://gitlab.com/acme/rocket.git"},
		Prompt: "fix it", Pool: "pi-pool", ExternalRef: "linear:ENG-42",
	}
	run, err := c.CreateRun(ctx, req)
	if err != nil || run.ID != "run-1" || run.ExternalRef != "linear:ENG-42" {
		t.Fatalf("CreateRun = %+v, %v", run, err)
	}
	var states []string
	if err := c.FollowRun(ctx, run.ID, func(r v1.Run) error { states = append(states, r.State); return nil }); err != nil {
		t.Fatal(err)
	}
	if len(states) != 2 || states[1] != v1.RunDone {
		t.Errorf("FollowRun states = %v", states)
	}
	if got, err := c.GetRun(ctx, run.ID); err != nil || got.State != v1.RunDone {
		t.Errorf("GetRun = %+v, %v", got, err)
	}
	if list, err := c.Runs(ctx, "linear:ENG-42"); err != nil || list == nil || runs.ref != "linear:ENG-42" {
		t.Errorf("Runs = %v, %v, filter %q", list, err, runs.ref)
	}
	if err := c.DeleteRun(ctx, run.ID); err != nil || runs.deleted != run.ID {
		t.Errorf("DeleteRun: %v, deleted %q", err, runs.deleted)
	}
	if _, err := c.GetRun(ctx, "run-2"); !client.IsNotFound(err) {
		t.Errorf("GetRun of an unknown run: %v", err)
	}
	req.IdempotencyKey = "taken"
	if _, err := c.CreateRun(ctx, req); !client.IsConflict(err) {
		t.Errorf("CreateRun under a taken key: %v", err)
	}
	req.Source.CloneURL = "file:///etc"
	if _, err := c.CreateRun(ctx, req); err == nil {
		t.Error("CreateRun accepted a file address")
	}
}

func TestMessageRunEndpointAndParentFilter(t *testing.T) {
	runs := &fakeRuns{
		list: []v1.Run{
			{ID: "wk-a", State: v1.RunWaiting, Parent: "lead-1", Pool: "ompig-slim-pool"},
			{ID: "wk-b", State: v1.RunWaiting, Parent: "lead-2", Pool: "ompig-slim-pool"},
		},
	}
	ts := newTestServer(t, &fake{}, func(c *Config) { c.Runs = runs })
	c := newClient(t, ts, token)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	first, err := c.MessageRun(ctx, "run-1", v1.RunMessageRequest{Text: "check tests", ID: "msg-1"})
	if err != nil || first.Seq != 1 || first.ID != "msg-1" {
		t.Fatalf("first MessageRun = %+v, %v", first, err)
	}
	again, err := c.MessageRun(ctx, "run-1", v1.RunMessageRequest{Text: "check tests", ID: "msg-1"})
	if err != nil || again.Seq != first.Seq {
		t.Fatalf("repeated MessageRun = %+v, %v, want seq %d", again, err, first.Seq)
	}
	if _, err := c.MessageRun(ctx, "missing", v1.RunMessageRequest{Text: "hi"}); !client.IsNotFound(err) {
		t.Errorf("MessageRun on missing run = %v, want not found", err)
	}
	if _, err := c.MessageRun(ctx, "run-1", v1.RunMessageRequest{Text: "  "}); err == nil {
		t.Error("MessageRun accepted blank text")
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/v1/runs?parent=lead-1", http.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	httpReq.Header.Set("Authorization", "Bearer "+token)
	resp, err := ts.Client().Do(httpReq)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if cerr := resp.Body.Close(); cerr != nil {
			t.Error(cerr)
		}
	}()
	var body v1.Runs
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	if len(body.Runs) != 1 || body.Runs[0].ID != "wk-a" {
		t.Errorf("GET /v1/runs?parent=lead-1 = %+v, want [wk-a]", body.Runs)
	}
}
