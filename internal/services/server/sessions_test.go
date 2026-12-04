package server

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	v1 "github.com/tmih06/nightshift/api/v1"
	"github.com/tmih06/nightshift/internal/services/checkout"
)

// fakeSessions has one run and a thread that grows by an entry each time it is
// read to its end, up to three.
type fakeSessions struct {
	fakeRuns
	mu     sync.Mutex
	asked  []string
	failAt int
}

func (f *fakeSessions) note(parts ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.asked = append(f.asked, strings.Join(parts, " "))
}

func (f *fakeSessions) seen() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.asked...)
}

func (f *fakeSessions) Transcript(_ context.Context, id string, query v1.TranscriptQuery) (v1.RunTranscript, error) {
	f.note("transcript", id, strconv.FormatInt(query.After, 10), strconv.Itoa(query.Limit))
	if id != "run-1" {
		return v1.RunTranscript{}, checkout.ErrNoRun
	}
	return v1.RunTranscript{Events: []v1.WorkerEvent{{Offset: query.After + 1, Type: "text"}}, Next: query.After + 1, Truncated: true}, nil
}

func (f *fakeSessions) Sessions(context.Context) ([]v1.Session, error) {
	return []v1.Session{{Parent: "lead/one#2:a@b c", Workers: 2, Active: 1}}, nil
}

func (f *fakeSessions) Thread(_ context.Context, parent, after string) (v1.SessionThread, error) {
	f.note("thread", parent, after)
	n, err := strconv.Atoi(after)
	if after != "" && err != nil {
		return v1.SessionThread{}, &checkout.InvalidError{Reason: "after is not a thread cursor"}
	}
	if f.failAt != 0 && n >= f.failAt {
		return v1.SessionThread{}, errors.New("the cluster went away")
	}
	thread := v1.SessionThread{
		Version: v1.ThreadVersion, Parent: parent, Next: strconv.Itoa(n), Entries: []v1.ThreadEntry{},
		Participants: []v1.ThreadParticipant{{ID: parent, Role: v1.RoleLead}},
	}
	if n < 3 {
		thread.Next = strconv.Itoa(n + 1)
		thread.Entries = []v1.ThreadEntry{{ID: thread.Next, Thread: "run-1", From: "run-1", Kind: v1.EntryText}}
		thread.Truncated = n == 0
	}
	return thread, nil
}

func TestTheClientReadsTranscriptsAndThreads(t *testing.T) {
	sessions := &fakeSessions{}
	ts := newTestServer(t, &fake{}, func(c *Config) { c.Sessions, c.Runs = sessions, sessions })
	c := newClient(t, ts, token)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	info, err := c.Info(ctx)
	if err != nil || !info.Has(v1.CapSessions) {
		t.Errorf("Info = %+v, %v", info, err)
	}
	page, err := c.RunTranscript(ctx, "run-1", 40, 7)
	if err != nil || page.Next != 41 || !page.Truncated || len(page.Events) != 1 {
		t.Errorf("RunTranscript = %+v, %v", page, err)
	}
	if _, err := c.RunTranscript(ctx, "run-2", 0, 0); err == nil {
		t.Error("a transcript of no run")
	}
	list, err := c.Sessions(ctx)
	if err != nil || len(list) != 1 {
		t.Fatalf("Sessions = %+v, %v", list, err)
	}
	// A parent may hold any of the characters a path gives a meaning.
	parent := list[0].Parent
	thread, err := c.SessionThread(ctx, parent, "2")
	if err != nil || thread.Parent != parent || thread.Next != "3" {
		t.Errorf("SessionThread = %+v, %v", thread, err)
	}
	want := []string{"transcript run-1 40 7", "transcript run-2 0 100", "thread " + parent + " 2"}
	if got := sessions.seen(); strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("asked %q", got)
	}
	for path, want := range map[string]int{
		"/v1/runs/run-1/transcript?limit=101": http.StatusBadRequest,
		"/v1/runs/run-1/transcript?after=-1":  http.StatusBadRequest,
		"/v1/sessions/p/thread?after=x":       http.StatusUnprocessableEntity,
	} {
		if got, _ := call(t, ts, http.MethodGet, path, ""); got.StatusCode != want {
			t.Errorf("%s = %d, want %d", path, got.StatusCode, want)
		}
	}
}

// A followed thread sends what there is at once, then only what is new, and a
// client resumes from the last cursor it saw.
func TestTheClientFollowsAThread(t *testing.T) {
	sessions := &fakeSessions{}
	ts := newTestServer(t, &fake{}, func(c *Config) { c.Sessions = sessions })
	c := newClient(t, ts, token)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	done := errors.New("enough")
	var got []string
	err := c.FollowThread(ctx, "lead-1", "", func(thread v1.SessionThread) error {
		for _, e := range thread.Entries {
			got = append(got, e.ID)
		}
		if len(got) == 3 {
			return done
		}
		return nil
	})
	if !errors.Is(err, done) || strings.Join(got, "") != "123" {
		t.Errorf("followed %v, %v", got, err)
	}

	// A server of its own: the first stream's handler may still be reading.
	failing := newTestServer(t, &fake{}, func(c *Config) { c.Sessions = &fakeSessions{failAt: 2} })
	c = newClient(t, failing, token)
	got = nil
	err = c.FollowThread(ctx, "lead-1", "1", func(thread v1.SessionThread) error {
		got = append(got, thread.Next)
		return nil
	})
	if err == nil || !strings.Contains(err.Error(), "the cluster went away") || strings.Join(got, "") != "2" {
		t.Errorf("resumed %v, %v", got, err)
	}
}

func TestDeleteCanKeepTheVolume(t *testing.T) {
	runs := &fakeRuns{}
	ts := newTestServer(t, &fake{}, func(c *Config) { c.Runs = runs })
	c := newClient(t, ts, token)
	if err := c.StopRun(t.Context(), "run-1", true); err != nil || !runs.kept {
		t.Errorf("StopRun keeping = %v, kept %v", err, runs.kept)
	}
	if err := c.DeleteRun(t.Context(), "run-1"); err != nil || runs.kept {
		t.Errorf("DeleteRun = %v, kept %v", err, runs.kept)
	}
	got, _ := call(t, ts, http.MethodDelete, "/v1/runs/run-1?keep=maybe", "")
	if got.StatusCode != http.StatusBadRequest {
		t.Errorf("keep=maybe = %d", got.StatusCode)
	}
}
