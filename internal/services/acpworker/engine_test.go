package acpworker

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeProfile hosts the scripted agent: the test binary itself.
func fakeProfile(t *testing.T) *Profile {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return &Profile{Name: "fake", Command: []string{exe}, Mode: "bypass", Provider: "fake"}
}

// desk is a worker running against the fake agent.
type desk struct {
	t      *testing.T
	dir    string
	cancel context.CancelFunc
	// finished closes when Run returns, and err is then its result.
	finished chan struct{}
	err      error
	out      *syncBuffer
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func startDesk(t *testing.T, dir string, resume bool) *desk {
	t.Helper()
	t.Setenv(fakeAgentEnv, "1")
	ctx, cancel := context.WithCancel(t.Context())
	d := &desk{t: t, dir: dir, cancel: cancel, finished: make(chan struct{}), out: &syncBuffer{}}
	o := RunOptions{
		StateDir: dir, Agent: "fake", Resume: resume, Stdout: d.out, Stderr: d.out, Profile: fakeProfile(t),
		Job: Job{RequestID: "wk-1", Cwd: t.TempDir(), Model: "m", Prompt: "first", Resident: true},
	}
	go func() { d.err = Run(ctx, o); close(d.finished) }()
	t.Cleanup(func() { cancel(); <-d.finished })
	return d
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.NewTimer(15 * time.Second)
	defer deadline.Stop()
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	for !cond() {
		select {
		case <-deadline.C:
			t.Fatalf("timed out waiting for %s", what)
		case <-tick.C:
		}
	}
}

func (d *desk) state() State {
	store, err := OpenStore(d.dir)
	if err != nil {
		d.t.Fatal(err)
	}
	return store.State()
}

func (d *desk) waitTurn(n int) State {
	d.t.Helper()
	waitFor(d.t, "a finished turn", func() bool { s := d.state(); return s.Turn >= n && s.Waiting })
	return d.state()
}

func (d *desk) say(line string) {
	d.t.Helper()
	f, err := os.OpenFile(filepath.Join(d.dir, controlName), os.O_APPEND|os.O_CREATE|os.O_WRONLY, fileMode)
	if err != nil {
		d.t.Fatal(err)
	}
	defer func() {
		if err := f.Close(); err != nil {
			d.t.Error(err)
		}
	}()
	if _, err := f.WriteString(line + "\n"); err != nil {
		d.t.Fatal(err)
	}
}

func (d *desk) events() []Event {
	d.t.Helper()
	raw, err := readFile(filepath.Join(d.dir, eventsName))
	if err != nil {
		d.t.Fatal(err)
	}
	out := make([]Event, 0, 8)
	for _, line := range bytes.Split(bytes.TrimSpace(raw), []byte{'\n'}) {
		var e Event
		if err := json.Unmarshal(line, &e); err != nil {
			d.t.Fatalf("event line %q: %v", line, err)
		}
		out = append(out, e)
	}
	return out
}

func kinds(events []Event) string {
	out := make([]string, 0, len(events))
	for i := range events {
		out = append(out, events[i].Type)
	}
	return strings.Join(out, " ")
}

func TestATurnIsCommittedAndTheWorkerWaits(t *testing.T) {
	d := startDesk(t, t.TempDir(), false)
	st := d.waitTurn(1)
	if st.Status != "done" || st.Answer != "echo: first" || st.Question != "" || st.SessionID != "s1" {
		t.Errorf("state = %+v", st)
	}
	events := d.events()
	if got := kinds(events); got != "input text usage" {
		t.Fatalf("events = %s", got)
	}
	if events[0].RequestID != "wk-1" || events[0].Content != "first" || events[2].StopReason != "stop" {
		t.Errorf("events = %+v", events)
	}
	if u := events[2].Usage; u["input_tokens"] != float64(10) || u["cache_read_tokens"] != float64(5) || u["provider"] != "fake" {
		t.Errorf("usage = %v", u)
	}
	if !strings.Contains(d.out.String(), `"turn":1`) || !strings.Contains(d.out.String(), `"waiting":true`) {
		t.Errorf("the turn printed no receipt: %q", d.out.String())
	}
}

func TestALeadsMessageStartsTheNextTurnOnceAndInOrder(t *testing.T) {
	d := startDesk(t, t.TempDir(), false)
	d.waitTurn(1)
	d.say(`{"seq":1,"id":"m-1","text":"second"}`)
	d.say(`{"seq":2,"id":"m-2","text":"third"}`)
	d.say(`{"seq":1,"id":"m-1","text":"second"}`) // a replay admits nothing twice
	st := d.waitTurn(3)
	if st.LastSeq != 2 || st.Answer != "echo: third" {
		t.Errorf("state = %+v", st)
	}
	var inputs []string
	for _, e := range d.events() {
		if e.Type == "input" {
			inputs = append(inputs, e.RequestID+"="+e.Content)
		}
	}
	if got := strings.Join(inputs, " "); got != "wk-1=first wk-1/1=second wk-1/2=third" {
		t.Errorf("inputs = %s", got)
	}
}

func TestAToolCallIsRecordedWithItsResult(t *testing.T) {
	d := startDesk(t, t.TempDir(), false)
	d.waitTurn(1)
	d.say(`{"seq":1,"text":"use a tool"}`)
	d.waitTurn(2)
	events := d.events()[3:] // after the first turn
	if got := kinds(events); got != "input text tool_call tool_result text usage" {
		t.Fatalf("events = %s", got)
	}
	call, result := events[2], events[3]
	if call.CallID != "t1" || call.Input["command"] != "echo hi" || result.CallID != "t1" || result.Output != "hi" {
		t.Errorf("call = %+v, result = %+v", call, result)
	}
	if st := d.state(); st.Answer != "it printed hi" {
		t.Errorf("answer = %q", st.Answer)
	}
}

// A question is recorded the way the lead's thread reads it: the call, a
// usage that does not end the turn, and the result that does.
func TestAskingTheLeadEndsTheTurnOnAQuestion(t *testing.T) {
	d := startDesk(t, t.TempDir(), false)
	d.waitTurn(1)
	d.say(`{"seq":1,"text":"please ask"}`)
	st := d.waitTurn(2)
	if st.Question != "which table?" {
		t.Fatalf("state = %+v", st)
	}
	events := d.events()[3:]
	if got := kinds(events); got != "input tool_call text usage tool_result" {
		t.Fatalf("events = %s", got)
	}
	ask := events[1]
	if ask.Tool != "ask_lead" || ask.Input["question"] != "which table?" || ask.CallID == "" {
		t.Errorf("the question call = %+v", ask)
	}
	if events[3].StopReason == "stop" || events[4].CallID != ask.CallID || events[4].Output != "asked" {
		t.Errorf("usage = %+v, result = %+v", events[3], events[4])
	}
	// The next message answers it.
	d.say(`{"seq":2,"text":"the users table"}`)
	if st := d.waitTurn(3); st.Question != "" {
		t.Errorf("the answered question is still reported: %+v", st)
	}
}

func TestProgressIsACheckpointTheReceiptCarries(t *testing.T) {
	d := startDesk(t, t.TempDir(), false)
	d.waitTurn(1)
	d.say(`{"seq":1,"text":"report progress"}`)
	d.waitTurn(2)
	st := d.state()
	if st.Progress == nil || st.Progress.Revision != 1 || st.Progress.CurrentStep != "writing" || st.Progress.NextAction != "test" {
		t.Fatalf("progress = %+v", st.Progress)
	}
	store, err := OpenStore(d.dir)
	if err != nil {
		t.Fatal(err)
	}
	p, ok := store.Receipt()["progress"].(map[string]any)
	if !ok || p["present"] != true || p["checkpoint"] == nil {
		t.Errorf("receipt progress = %v", p)
	}
	// The tools' own calls are the worker's to record, not the agent's.
	for _, e := range d.events() {
		if e.Type == "tool_call" && strings.Contains(e.Tool, "progress") {
			t.Errorf("the agent's view of the tool call was recorded too: %+v", e)
		}
	}
}

func TestAStopEndsTheWorkerAndKeepsItsState(t *testing.T) {
	d := startDesk(t, t.TempDir(), false)
	d.waitTurn(1)
	d.say(`{"stop":true}`)
	select {
	case <-d.finished:
		if d.err != nil {
			t.Errorf("a stop is not an error: %v", d.err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("the worker did not stop")
	}
}

// A replaced pod resumes the same conversation: it loads the agent's session,
// ignores what that replays, and takes up the messages it had not admitted.
func TestAResumedWorkerCarriesOnTheSameConversation(t *testing.T) {
	dir := t.TempDir()
	first := startDesk(t, dir, false)
	first.waitTurn(1)
	first.cancel()
	<-first.finished
	before := len(first.events())
	first.say(`{"seq":1,"text":"while you were away"}`)
	second := startDesk(t, dir, true)
	st := second.waitTurn(2)
	if st.Answer != "echo: while you were away" || st.SessionID != "s1" {
		t.Errorf("state = %+v", st)
	}
	for _, e := range second.events() {
		if strings.Contains(e.Content, "REPLAYED") {
			t.Errorf("the loaded session's replay was recorded: %+v", e)
		}
	}
	if n := len(second.events()); n != before+3 {
		t.Errorf("events went from %d to %d, want 3 more (input, text, usage)", before, n)
	}
}

func TestANewAssignmentIsRefusedInAUsedStateDirectory(t *testing.T) {
	dir := t.TempDir()
	d := startDesk(t, dir, false)
	d.waitTurn(1)
	d.cancel()
	<-d.finished
	err := Run(t.Context(), RunOptions{
		StateDir: dir, Agent: "fake", Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}, Profile: fakeProfile(t),
		Job: Job{RequestID: "another", Cwd: t.TempDir(), Model: "m", Prompt: "other", Resident: true},
	})
	if err == nil || !strings.Contains(err.Error(), "another assignment") {
		t.Errorf("err = %v", err)
	}
}

func TestACrashLeavesNoHalfWrittenEvent(t *testing.T) {
	dir := t.TempDir()
	job := Job{RequestID: "wk-1", Agent: "fake", Cwd: t.TempDir(), Prompt: "x"}
	store, err := OpenStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SetJob(job); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Append(Event{Type: "text", Content: "whole"}); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	f, err := openFile(filepath.Join(dir, eventsName), os.O_APPEND|os.O_WRONLY)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(`{"type":"text","content":"half`); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	again, err := OpenStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := again.Append(Event{Type: "text", Content: "next"}); err != nil {
		t.Fatal(err)
	}
	raw, err := readFile(filepath.Join(dir, eventsName))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "half") || strings.Count(string(raw), "\n") != 2 {
		t.Errorf("events file = %q", raw)
	}
}
