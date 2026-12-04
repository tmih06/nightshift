package server

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	v1 "github.com/tmih06/nightshift/api/v1"
)

// sseEvent is one server-sent event a test read.
type sseEvent struct {
	name string
	id   string
	data string
}

// sseReader parses a stream of events in the background, so a test can read
// what it needs and walk away.
type sseReader struct {
	events   chan sseEvent
	comments chan struct{}
	cancel   context.CancelFunc
}

func openSSE(t *testing.T, base, tok, path string) *sseReader {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+path, http.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "text/event-stream" {
		cancel()
		if err := resp.Body.Close(); err != nil {
			t.Error(err)
		}
		t.Fatalf("%s = %d %q, want an event stream", path, resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	r := &sseReader{events: make(chan sseEvent, 64), comments: make(chan struct{}, 64), cancel: cancel}
	t.Cleanup(func() {
		cancel()
		if err := resp.Body.Close(); err != nil {
			t.Error(err)
		}
	})
	go r.parse(ctx, resp.Body)
	return r
}

func (r *sseReader) parse(ctx context.Context, body io.Reader) {
	defer close(r.events)
	sc := bufio.NewScanner(body)
	sc.Buffer(make([]byte, 0, 1<<20), 1<<20)
	var ev sseEvent
	flush := func() {
		if ev.name != "" {
			select {
			case r.events <- ev:
			case <-ctx.Done():
			}
		}
		ev = sseEvent{}
	}
	for sc.Scan() {
		line := sc.Text()
		switch {
		case line == "":
			flush()
		case strings.HasPrefix(line, ":"):
			select {
			case r.comments <- struct{}{}:
			default:
			}
		case strings.HasPrefix(line, "event: "):
			ev.name = strings.TrimPrefix(line, "event: ")
		case strings.HasPrefix(line, "id: "):
			ev.id = strings.TrimPrefix(line, "id: ")
		case strings.HasPrefix(line, "data: "):
			ev.data += strings.TrimPrefix(line, "data: ")
		}
	}
	flush()
}

// next is the stream's next event, or a failure after two seconds.
func (r *sseReader) next(t *testing.T) sseEvent {
	t.Helper()
	select {
	case ev, ok := <-r.events:
		if !ok {
			t.Fatal("watch closed before the next event")
		}
		return ev
	case <-time.After(2 * time.Second):
		t.Fatal("no event within two seconds")
		return sseEvent{}
	}
}

// keepAlive is whether the stream said it is still open within d.
func (r *sseReader) keepAlive(t *testing.T, d time.Duration) bool {
	t.Helper()
	deadline := time.After(d)
	for {
		select {
		case <-r.comments:
			return true
		case ev, ok := <-r.events:
			if !ok {
				return false
			}
			t.Logf("an event arrived instead: %s", ev.name)
		case <-deadline:
			return false
		}
	}
}

// watchFixture is a quiet server whose runs a test drives by hand, with fast
// keepalives.
func watchFixture(t *testing.T) (backend *leadRuns, url string) {
	t.Helper()
	runs := newLeadRuns()
	ts := newTestServer(t, &fake{}, func(c *Config) {
		c.Runs = runs
		c.StreamKeepAlive = 20 * time.Millisecond
	})
	return runs, ts.URL
}

func TestRunsWatchStreamsChangesCarryingTheirVersions(t *testing.T) {
	toks := mintTokens(t)
	runs, ts := watchFixture(t)

	stream := openSSE(t, ts, toks.full, "/v1/runs/watch?parent=lead-1")

	runs.set(worker("w-a", "lead-1", v1.RunWorking))
	first := stream.next(t)
	if first.name != "run" {
		t.Fatalf("first event = %q", first.name)
	}
	var run v1.Run
	if err := json.Unmarshal([]byte(first.data), &run); err != nil {
		t.Fatal(err)
	}
	if run.ID != "w-a" || first.id == "" || first.id != run.ResourceVersion {
		t.Errorf("first = id %q run %+v", first.id, run)
	}
	resume := first.id

	// A change streams within moments, and the other lead's worker never does.
	runs.set(worker("w-b", "lead-2", v1.RunWorking))
	runs.set(func() v1.Run {
		r := worker("w-a", "lead-1", v1.RunWaiting)
		r.Question = "which branch?"
		return r
	}())
	second := stream.next(t)
	if err := json.Unmarshal([]byte(second.data), &run); err != nil {
		t.Fatal(err)
	}
	if run.ID != "w-a" || run.State != v1.RunWaiting || second.id == resume {
		t.Errorf("second = id %q run %s %s", second.id, run.ID, run.State)
	}

	// Resuming after the first version replays only what came after it.
	again := openSSE(t, ts, toks.full, "/v1/runs/watch?parent=lead-1&after="+resume)
	replayed := again.next(t)
	if err := json.Unmarshal([]byte(replayed.data), &run); err != nil {
		t.Fatal(err)
	}
	if run.State != v1.RunWaiting {
		t.Errorf("resumed after %s replayed %s %s, want only the later change", resume, run.ID, run.State)
	}
}

func TestRunsWatchStaysAliveWithKeepalives(t *testing.T) {
	toks := mintTokens(t)
	_, ts := watchFixture(t)
	stream := openSSE(t, ts, toks.full, "/v1/runs/watch?parent=lead-1")
	if !stream.keepAlive(t, 500*time.Millisecond) {
		t.Error("a quiet watch said nothing for half a second")
	}
}

func TestRunsWatchOfAScopedTokenIsForcedToItsParent(t *testing.T) {
	toks := mintTokens(t)
	runs, ts := watchFixture(t)

	// The query may name another parent; the token's own is what counts, so
	// the other lead's worker never arrives even when it changes first.
	stream := openSSE(t, ts, toks.lead1, "/v1/runs/watch?parent=lead-2")
	runs.set(worker("w-b", "lead-2", v1.RunWorking))
	runs.set(worker("w-a", "lead-1", v1.RunWorking))
	ev := stream.next(t)
	var run v1.Run
	if err := json.Unmarshal([]byte(ev.data), &run); err != nil {
		t.Fatal(err)
	}
	if run.Parent != "lead-1" {
		t.Errorf("a scoped watch sent a worker of parent %q", run.Parent)
	}
}

func TestRunsWatchEndsWithTheErrorTheBackendHit(t *testing.T) {
	toks := mintTokens(t)
	runs, ts := watchFixture(t)
	runs.fail(errors.New("the watch broke"))
	stream := openSSE(t, ts, toks.full, "/v1/runs/watch?parent=lead-1")
	ev := stream.next(t)
	if ev.name != "error" {
		t.Fatalf("the stream's answer to a broken backend = %q", ev.name)
	}
	var p v1.Problem
	if err := json.Unmarshal([]byte(ev.data), &p); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(p.Detail, "the watch broke") {
		t.Errorf("error event = %+v", p)
	}
}
