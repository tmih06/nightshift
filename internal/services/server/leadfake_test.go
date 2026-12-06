package server

import (
	"context"
	"fmt"
	"strconv"
	"sync"
	"time"

	v1 "github.com/tmih06/nightshift/api/v1"
	"github.com/tmih06/nightshift/internal/services/checkout"
)

// leadRuns is an in-memory Runs with worker semantics: ids are deterministic
// per parent and name, resourceVersions grow with every change, and Wait
// settles like the real backend. Tests steer it through set, and read what
// the server sent it through the recorded fields.
type leadRuns struct {
	mu         sync.Mutex
	runs       map[string]*v1.Run
	order      []string
	counter    int
	resource   int
	version    chan struct{} // closed and replaced on every change
	created    []v1.RunRequest
	messages   map[string][]v1.RunMessage
	msgSeq     map[string]int64
	deleted    map[string]bool // the worker id, to whether its volume was kept
	transcript v1.RunTranscript
	diff       v1.RunDiff
	err        error // every method fails with it when set

	waitIds   []string
	waitAll   bool
	deadline  time.Time // the deadline the last Wait's context carried
	watchedTo string    // the after the last WatchWorkers carried
	watchedBy string    // the parent the last WatchWorkers carried

	waits chan<- struct{} // when set, each Wait's start is announced on it
}

func newLeadRuns() *leadRuns {
	return &leadRuns{
		runs:     map[string]*v1.Run{},
		version:  make(chan struct{}),
		messages: map[string][]v1.RunMessage{},
		msgSeq:   map[string]int64{},
		deleted:  map[string]bool{},
	}
}

// notify wakes every watcher, with the resource version bumped.
func (f *leadRuns) notify() {
	close(f.version)
	f.version = make(chan struct{})
}

// set adds or replaces a worker, as the controller would.
func (f *leadRuns) set(run v1.Run) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.resource++
	run.ResourceVersion = strconv.Itoa(f.resource)
	if _, ok := f.runs[run.ID]; !ok {
		f.order = append(f.order, run.ID)
	}
	stored := run
	f.runs[run.ID] = &stored
	f.notify()
}

func (f *leadRuns) fail(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.err = err
}

func (f *leadRuns) Create(req v1.RunRequest) (v1.Run, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return v1.Run{}, f.err
	}
	f.created = append(f.created, req)
	for _, id := range f.order {
		run := f.runs[id]
		if req.Name != "" && run.Parent == req.Parent && run.Name == req.Name {
			return *run, nil
		}
	}
	f.counter++
	f.resource++
	id := fmt.Sprintf("wk-%d", f.counter)
	if req.Name != "" {
		id = "wk-" + req.Name
	}
	now := time.Now().UTC()
	run := &v1.Run{
		ID: id, State: v1.RunStarting, Source: req.Source, Pool: req.Pool, Model: req.Model,
		Parent: req.Parent, Name: req.Name, Resident: req.Resident,
		ResourceVersion: strconv.Itoa(f.resource),
		CreatedAt:       now, UpdatedAt: now,
	}
	f.runs[id] = run
	f.order = append(f.order, id)
	f.notify()
	return *run, nil
}

func (f *leadRuns) List(string) ([]v1.Run, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return nil, f.err
	}
	out := make([]v1.Run, 0, len(f.order))
	for _, id := range f.order {
		if _, gone := f.deleted[id]; !gone {
			out = append(out, *f.runs[id])
		}
	}
	return out, nil
}

func (f *leadRuns) Watch(id string) (v1.Run, <-chan struct{}, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return v1.Run{}, nil, f.err
	}
	run, ok := f.runs[id]
	if !ok {
		return v1.Run{}, nil, checkout.ErrNoRun
	}
	if _, gone := f.deleted[id]; gone {
		return v1.Run{}, nil, checkout.ErrNoRun
	}
	return *run, f.version, nil
}

func (f *leadRuns) WatchWorkers(ctx context.Context, parent, after string, fn func(v1.Run) error) error {
	f.mu.Lock()
	f.watchedBy = parent
	f.watchedTo = after
	f.mu.Unlock()
	sent := map[string]int{}
	at, err := strconv.Atoi(after)
	if err != nil && after != "" {
		return fmt.Errorf("watch workers: after %q is not a resource version", after)
	}
	for {
		f.mu.Lock()
		var pending []v1.Run
		for _, id := range f.order {
			run := f.runs[id]
			if run.Parent != parent {
				continue
			}
			rv, verr := strconv.Atoi(run.ResourceVersion)
			if verr != nil || rv <= at || sent[id] >= rv {
				continue
			}
			pending = append(pending, *run)
		}
		changed := f.version
		err := f.err
		f.mu.Unlock()
		if err != nil {
			return err
		}
		for i := range pending {
			if err := fn(pending[i]); err != nil {
				return err
			}
			rv, verr := strconv.Atoi(pending[i].ResourceVersion)
			if verr != nil {
				return fmt.Errorf("watch workers: resource version %q is not a number", pending[i].ResourceVersion)
			}
			sent[pending[i].ID] = rv
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-changed:
		}
	}
}

func (f *leadRuns) Message(id string, req v1.RunMessageRequest) (v1.RunMessage, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return v1.RunMessage{}, f.err
	}
	if _, ok := f.runs[id]; !ok {
		return v1.RunMessage{}, checkout.ErrNoRun
	}
	if req.ID != "" {
		for _, msg := range f.messages[id] {
			if msg.ID == req.ID {
				return msg, nil
			}
		}
	}
	f.msgSeq[id]++
	msg := v1.RunMessage{Seq: f.msgSeq[id], ID: req.ID, Text: req.Text, CreatedAt: time.Now().UTC()}
	f.messages[id] = append(f.messages[id], msg)
	return msg, nil
}

func (f *leadRuns) Transcript(_ context.Context, id string, query v1.TranscriptQuery) (v1.RunTranscript, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return v1.RunTranscript{}, f.err
	}
	if run, ok := f.runs[id]; !ok || (query.Parent != "" && run.Parent != query.Parent) {
		return v1.RunTranscript{}, checkout.ErrNoRun
	}
	page := f.transcript
	if page.Events == nil {
		page.Events = []v1.WorkerEvent{}
	}
	return page, nil
}

func (f *leadRuns) Diff(id string, stat bool) (v1.RunDiff, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return v1.RunDiff{}, f.err
	}
	if _, ok := f.runs[id]; !ok {
		return v1.RunDiff{}, checkout.ErrNoRun
	}
	diff := f.diff
	if stat {
		diff.Diff = ""
	}
	return diff, nil
}

// Wait blocks until any or all of ids are settled, or the caller's context
// ends, exactly as the backend promises: an id it has never heard of is
// ErrNoRun, and a timeout returns the workers' current states with the
// context error. A test that never settles its workers and never times out is
// let go after five seconds, so a broken test fails instead of hanging.
func (f *leadRuns) Wait(ctx context.Context, ids []string, all bool) ([]v1.Run, error) {
	f.mu.Lock()
	f.waitIds = append([]string{}, ids...)
	f.waitAll = all
	if deadline, ok := ctx.Deadline(); ok {
		f.deadline = deadline
	}
	waits := f.waits
	f.mu.Unlock()
	if waits != nil {
		waits <- struct{}{}
	}
	stuck := time.Now().Add(5 * time.Second)
	for {
		f.mu.Lock()
		var runs []v1.Run
		missing := false
		settledCount := 0
		for _, id := range ids {
			run, ok := f.runs[id]
			if !ok {
				missing = true
				continue
			}
			runs = append(runs, *run)
			if settled(run.State) {
				settledCount++
			}
		}
		err := f.err
		f.mu.Unlock()
		if err != nil {
			return nil, err
		}
		if missing {
			return nil, checkout.ErrNoRun
		}
		ready := settledCount > 0
		if all {
			ready = settledCount >= len(ids)
		}
		if ready || time.Now().After(stuck) {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return runs, nil
		}
		timer := time.NewTimer(2 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return runs, fmt.Errorf("wait for workers: %w", ctx.Err())
		case <-timer.C:
		}
	}
}

func (f *leadRuns) Delete(id string, keep bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return f.err
	}
	if _, ok := f.runs[id]; !ok {
		return checkout.ErrNoRun
	}
	f.deleted[id] = keep
	f.notify()
	return nil
}

// worker is a terse way to state a worker in a test.
func worker(id, parent, state string) v1.Run {
	now := time.Now().UTC()
	return v1.Run{
		ID: id, Parent: parent, State: state, Pool: "ompig-slim-pool",
		Resident: true, CreatedAt: now, UpdatedAt: now,
	}
}
