package acpworker

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	v1 "github.com/tmih06/nightshift/api/v1"
)

// controller is a fake nightshiftd link endpoint. It holds a request that has
// nothing new, as the real one does, for a short while.
type controller struct {
	mu       sync.Mutex
	requests []v1.LinkRequest
	tokens   []string
	acked    int64
	inbox    []v1.LinkMessage
	stop     bool
	reject   bool
}

func (c *controller) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var req v1.LinkRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	c.mu.Lock()
	c.requests = append(c.requests, req)
	c.tokens = append(c.tokens, r.Header.Get("Authorization"))
	if c.reject {
		c.mu.Unlock()
		http.Error(w, "no", http.StatusUnauthorized)
		return
	}
	if n := len(req.Events); n > 0 {
		c.acked = req.Events[n-1].Offset
	}
	resp := v1.LinkResponse{AckedOffset: c.acked, Messages: []v1.LinkMessage{}, Stop: c.stop}
	for _, m := range c.inbox {
		if m.Seq > req.After {
			resp.Messages = append(resp.Messages, m)
		}
	}
	c.mu.Unlock()
	if len(resp.Messages) == 0 && len(req.Events) == 0 && !resp.Stop {
		select { // hold, until the link abandons the request
		case <-r.Context().Done():
			return
		case <-time.After(300 * time.Millisecond):
		}
	}
	if err := json.NewEncoder(w).Encode(resp); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

func (c *controller) seen(f func(v1.LinkRequest) bool) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	for i := range c.requests {
		if f(c.requests[i]) {
			return true
		}
	}
	return false
}

func startLink(t *testing.T, dir string, c *controller) (done chan error) {
	t.Helper()
	srv := httptest.NewServer(c)
	t.Cleanup(srv.Close)
	tokenFile := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenFile, []byte("placeholder-token\n"), fileMode); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	done = make(chan error, 1)
	go func() {
		done <- RunLink(ctx, LinkOptions{StateDir: dir, URL: srv.URL, TokenFile: tokenFile, Stderr: io.Discard})
	}()
	return done
}

func conversation(t *testing.T) (dir string, store *Store) {
	t.Helper()
	dir = t.TempDir()
	store, err := OpenStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SetJob(Job{RequestID: "wk-1", Agent: "fake", Cwd: t.TempDir(), Prompt: "p", Resident: true}); err != nil {
		t.Fatal(err)
	}
	return dir, store
}

func TestTheLinkSendsEventsFromWhereTheControllerHasThem(t *testing.T) {
	dir, store := conversation(t)
	first, err := store.Append(Event{Type: "input", Content: "p", RequestID: "wk-1"})
	if err != nil {
		t.Fatal(err)
	}
	second, err := store.Append(Event{Type: "text", Content: "hello"})
	if err != nil {
		t.Fatal(err)
	}
	c := &controller{acked: first} // it already has the first event
	startLink(t, dir, c)
	waitFor(t, "the second event to reach the controller", func() bool {
		return c.seen(func(r v1.LinkRequest) bool { return len(r.Events) == 1 && r.Events[0].Offset == second })
	})
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, r := range c.requests {
		for _, e := range r.Events {
			if e.Offset <= first {
				t.Errorf("an event the controller had was sent again: %+v", e)
			}
		}
		if len(r.Events) > 0 && (r.From == nil || *r.From != first) {
			t.Errorf("from = %v, want %d", r.From, first)
		}
		if r.Status["request_id"] != "wk-1" || r.Status["status"] != "pending" {
			t.Errorf("status = %v", r.Status)
		}
	}
	if c.tokens[0] != "Bearer placeholder-token" {
		t.Errorf("authorization = %q", c.tokens[0])
	}
}

func TestTheLinkSendsNothingBeforeTheControllerSaysWhatItHas(t *testing.T) {
	dir, store := conversation(t)
	if _, err := store.Append(Event{Type: "text", Content: "x"}); err != nil {
		t.Fatal(err)
	}
	c := &controller{}
	startLink(t, dir, c)
	waitFor(t, "a first request", func() bool { return c.seen(func(v1.LinkRequest) bool { return true }) })
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.requests[0].Events) != 0 || c.requests[0].From != nil {
		t.Errorf("the first request sent events it could not know were wanted: %+v", c.requests[0])
	}
}

func TestTheLinkWritesMessagesToTheControlFileBeforeCountingThem(t *testing.T) {
	dir, _ := conversation(t)
	c := &controller{inbox: []v1.LinkMessage{{Seq: 1, ID: "m-1", Text: "first"}, {Seq: 2, ID: "m-2", Text: "second"}}}
	startLink(t, dir, c)
	waitFor(t, "a request that counts both messages", func() bool {
		return c.seen(func(r v1.LinkRequest) bool { return r.After == 2 })
	})
	raw, err := readFile(filepath.Join(dir, controlName))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != 2 || !strings.Contains(lines[0], `"seq":1`) || !strings.Contains(lines[1], `"text":"second"`) {
		t.Errorf("control file = %q", raw)
	}
}

func TestTheLinkTakesUpAfterTheLastMessageItWrote(t *testing.T) {
	dir, _ := conversation(t)
	if err := os.WriteFile(filepath.Join(dir, controlName), []byte("{\"seq\":4,\"text\":\"old\"}\n"), fileMode); err != nil {
		t.Fatal(err)
	}
	c := &controller{}
	startLink(t, dir, c)
	waitFor(t, "a first request", func() bool { return c.seen(func(v1.LinkRequest) bool { return true }) })
	if !c.seen(func(r v1.LinkRequest) bool { return r.After == 4 }) {
		t.Errorf("a restarted link did not read its place back from the control file: %+v", c.requests)
	}
}

func TestAStopFromTheControllerReachesTheWorkerAndEndsTheLink(t *testing.T) {
	dir, _ := conversation(t)
	c := &controller{stop: true}
	done := startLink(t, dir, c)
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("a stop is not an error: %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("the link did not end")
	}
	raw, err := readFile(filepath.Join(dir, controlName))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(raw), `"stop":true`) != 1 {
		t.Errorf("control file = %q, want one stop", raw)
	}
}

func TestATokenTheControllerRefusesEndsTheLinkWithAnError(t *testing.T) {
	dir, _ := conversation(t)
	c := &controller{reject: true}
	done := startLink(t, dir, c)
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "token") {
			t.Errorf("err = %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("the link kept going on a refused token")
	}
}

func TestAnEventTooLongToSendIsCutAndSaysSo(t *testing.T) {
	dir, store := conversation(t)
	big := strings.Repeat("x", maxEventLine+10)
	end, err := store.Append(Event{Type: "tool_result", CallID: "c", Output: big})
	if err != nil {
		t.Fatal(err)
	}
	events, from, last := readEvents(filepath.Join(dir, eventsName), 0)
	if len(events) != 1 || from != 0 || last != end {
		t.Fatalf("events = %d, from = %d, last = %d, want 1, 0, %d", len(events), from, last, end)
	}
	if !events[0].Truncated || len(events[0].Output) > cutText || events[0].Input != nil {
		t.Errorf("the long event was not cut: truncated=%v output=%d", events[0].Truncated, len(events[0].Output))
	}
}
