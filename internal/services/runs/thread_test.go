package runs

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	v1 "github.com/tmih06/nightshift/api/v1"
	"github.com/tmih06/nightshift/internal/services/checkout"
	"github.com/tmih06/nightshift/internal/services/cluster"
)

// threadFixture is the document api/ checks against the schema alone.
const threadFixture = "../../../api/testdata/session-thread.json"

// committed is when the session started.
func committed() time.Time { return time.Date(2026, 1, 2, 3, 5, 0, 0, time.UTC) }

// at is the n-th second of the session.
func at(n int) int64 { return committed().Add(time.Duration(n) * time.Second).UnixMilli() }

func blocks(t *testing.T, text string) string {
	t.Helper()
	raw, err := json.Marshal([]map[string]string{{"type": "text", "text": text}})
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func used(stop string, n int) v1.WorkerEvent {
	return v1.WorkerEvent{ID: "u" + stop, Type: "usage", StopReason: stop, At: at(n), Usage: map[string]any{
		"provider": "fixture", "model": "m", "input_tokens": 120, "output_tokens": 7,
		"cache_read_tokens": 100, "cache_write_tokens": 3, "cost_usd": 0.5,
	}}
}

// twoWorkers is a session of two workers: one that uses a tool and takes a
// follow-up, and one that asks its lead and is answered.
func twoWorkers(t *testing.T) *fakeVolumes {
	t.Helper()
	v := newFakeVolumes(t)
	v.worker("wk-build", "lead-1", "build", cluster.WorkerStatus{State: v1.RunWaiting, CreatedAt: committed()})
	v.worker("wk-review", "lead-1", "review", cluster.WorkerStatus{State: v1.RunDone, CreatedAt: committed().Add(time.Second)})
	v.worker("wk-other", "lead-2", "other", cluster.WorkerStatus{State: v1.RunDone, CreatedAt: committed().Add(time.Minute)})
	v.append("wk-build",
		v1.WorkerEvent{ID: "1", Type: "input", Content: "build it", RequestID: "wk-build", At: at(1)},
		v1.WorkerEvent{ID: "2", Type: "text", Content: "Running the build.", At: at(2)},
		v1.WorkerEvent{ID: "3", Type: "tool_call", Tool: "bash", CallID: "c1", Input: map[string]any{"command": "make"}, At: at(2)},
		used("toolUse", 2),
		v1.WorkerEvent{ID: "4", Type: "tool_result", Tool: "bash", CallID: "c1", Output: blocks(t, "ok\nbuilt"), At: at(3)},
		v1.WorkerEvent{ID: "5", Type: "text", Content: "It builds.", At: at(4)},
		used("stop", 4),
		v1.WorkerEvent{ID: "6", Type: "input", Content: "add tests", RequestID: "wk-build/1", At: at(9)},
		v1.WorkerEvent{ID: "7", Type: "text", Content: "Added.", At: at(10)},
		used("stop", 10),
	)
	v.append("wk-review",
		v1.WorkerEvent{ID: "1", Type: "input", Content: "review it", RequestID: "wk-review", At: at(1)},
		v1.WorkerEvent{ID: "2", Type: "tool_call", Tool: askTool, CallID: "q1", Input: map[string]any{"question": "Which branch?"}, At: at(5)},
		used("toolUse", 5),
		v1.WorkerEvent{ID: "3", Type: "tool_result", Tool: askTool, CallID: "q1", Output: blocks(t, "asked"), At: at(5)},
		v1.WorkerEvent{ID: "4", Type: "input", Content: "main", RequestID: "wk-review/1", At: at(8)},
		v1.WorkerEvent{ID: "5", Type: "text", Content: "Looks right.", At: at(9)},
		used("stop", 9),
	)
	return v
}

// summary is an entry in a few words.
func summary(e v1.ThreadEntry) string {
	parts := []string{e.Kind, e.From}
	if e.To != "" {
		parts = append(parts, "to", e.To)
	}
	for _, s := range []string{e.Text, e.Tool, e.Output} {
		if s != "" {
			parts = append(parts, strings.ReplaceAll(s, "\n", " "))
		}
	}
	return strings.Join(parts, " ")
}

func entriesOf(thread v1.SessionThread, worker string) (lines []string, turns []int) {
	for i := range thread.Entries {
		if e := thread.Entries[i]; e.Thread == worker {
			lines, turns = append(lines, summary(e)), append(turns, e.Turn)
		}
	}
	return lines, turns
}

func TestThreadShowsASessionOfTwoWorkers(t *testing.T) {
	v := twoWorkers(t)
	m := v.manager()
	thread, err := m.Thread(t.Context(), "lead-1", "")
	if err != nil {
		t.Fatal(err)
	}
	people := make([]string, 0, len(thread.Participants))
	for _, p := range thread.Participants {
		people = append(people, p.Role+" "+p.ID+" "+p.Parent)
	}
	if want := []string{"lead lead-1 ", "worker wk-build lead-1", "worker wk-review lead-1"}; !slices.Equal(people, want) {
		t.Errorf("participants = %q", people)
	}
	build, turns := entriesOf(thread, "wk-build")
	if want := []string{
		"turn_start wk-build",
		"message lead-1 to wk-build build it",
		"text wk-build Running the build.",
		"tool_call wk-build bash",
		"usage wk-build",
		"tool_result wk-build bash ok built",
		"text wk-build It builds.",
		"usage wk-build",
		"turn_end wk-build",
		"turn_start wk-build",
		"message lead-1 to wk-build add tests",
		"text wk-build Added.",
		"usage wk-build",
		"turn_end wk-build",
	}; !slices.Equal(build, want) {
		t.Errorf("build thread:\n%s", strings.Join(build, "\n"))
	}
	if want := []int{1, 1, 1, 1, 1, 1, 1, 1, 1, 2, 2, 2, 2, 2}; !slices.Equal(turns, want) {
		t.Errorf("turns = %v", turns)
	}
	review, _ := entriesOf(thread, "wk-review")
	if want := []string{
		"turn_start wk-review",
		"message lead-1 to wk-review review it",
		"question wk-review to lead-1 Which branch? ask_lead",
		"usage wk-review",
		"tool_result wk-review ask_lead asked",
		"turn_end wk-review",
		"turn_start wk-review",
		"answer lead-1 to wk-review main",
		"text wk-review Looks right.",
		"usage wk-review",
		"turn_end wk-review",
	}; !slices.Equal(review, want) {
		t.Errorf("review thread:\n%s", strings.Join(review, "\n"))
	}
	for _, e := range thread.Entries {
		if e.Kind == v1.EntryUsage && (e.Usage == nil || e.Usage.Input != 120 || e.Usage.CacheRead != 100 || e.Usage.CostUSD != 0.5) {
			t.Errorf("usage = %+v", e.Usage)
		}
	}

	// A reader that has it all gets nothing until something is committed.
	again, err := m.Thread(t.Context(), "lead-1", thread.Next)
	if err != nil || len(again.Entries) != 0 || again.Next != thread.Next || again.Truncated {
		t.Errorf("after the end: %+v, %v", again, err)
	}

	got, err := json.MarshalIndent(thread, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	got = append(got, '\n')
	if os.Getenv("NIGHTSHIFT_UPDATE_FIXTURES") != "" {
		if err := os.WriteFile(threadFixture, got, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(threadFixture)
	if err != nil || !bytes.Equal(got, want) {
		t.Errorf("the thread no longer matches %s (NIGHTSHIFT_UPDATE_FIXTURES=1 rewrites it): %v\n%s", threadFixture, err, got)
	}
}

// However a thread is paged, the entries are the same, once each.
func TestThreadPagesWithoutGapsOrRepeats(t *testing.T) {
	v := newFakeVolumes(t)
	var written []v1.WorkerEvent
	for _, id := range []string{"wk-a", "wk-b"} {
		v.worker(id, "lead-1", id, cluster.WorkerStatus{State: v1.RunDone})
		events := append([]v1.WorkerEvent{{ID: "0", Type: "input", Content: "go"}}, textEvents(1, 170)...)
		events = append(events, used("stop", 1))
		_, sent := v.append(id, events...)
		written = append(written, sent...)
	}
	m := v.manager()
	seen := map[string]bool{}
	cursor, pages := "", 0
	for ; pages < 20; pages++ {
		page, err := m.Thread(t.Context(), "lead-1", cursor)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range page.Entries {
			if seen[e.ID] {
				t.Fatalf("entry %s twice", e.ID)
			}
			seen[e.ID] = true
		}
		cursor = page.Next
		if !page.Truncated {
			break
		}
	}
	// Each event is an entry, and each turn has a start and an end.
	if want := len(written) + 4; len(seen) != want || pages == 0 {
		t.Errorf("%d entries over %d pages, want %d", len(seen), pages+1, want)
	}
	var invalid *checkout.InvalidError
	if _, err := m.Thread(t.Context(), "lead-1", "!!"); !errors.As(err, &invalid) {
		t.Errorf("a bad cursor: %v", err)
	}
	empty, err := m.Thread(t.Context(), "nobody", cursor)
	if err != nil || len(empty.Participants) != 1 || len(empty.Entries) != 0 {
		t.Errorf("a parent without workers: %+v, %v", empty, err)
	}
	sessions, err := m.Sessions(t.Context())
	if err != nil || len(sessions) != 1 || sessions[0].Parent != "lead-1" || sessions[0].Workers != 2 || sessions[0].Active != 0 {
		t.Errorf("sessions = %+v, %v", sessions, err)
	}
}

// A worker made again under a deleted one's name is read from its start.
func TestCursorOfAnEarlierWorkerStartsOver(t *testing.T) {
	cursor, err := encodeCursor(map[string]threadCursor{"wk-a": {UID: "uid-old!", Offset: 1 << 20, Turn: 9}})
	if err != nil {
		t.Fatal(err)
	}
	v := newFakeVolumes(t)
	v.worker("wk-a", "lead-1", "a", cluster.WorkerStatus{State: v1.RunDone})
	v.append("wk-a", v1.WorkerEvent{ID: "1", Type: "input", Content: "go"})
	thread, err := v.manager().Thread(t.Context(), "lead-1", cursor)
	if err != nil || len(thread.Entries) != 2 || thread.Entries[0].Turn != 1 {
		t.Errorf("thread = %+v, %v", thread, err)
	}
}

func TestThreadEndsAFailedTurnAtTheNextMessage(t *testing.T) {
	var c threadCursor
	var entries []v1.ThreadEntry
	for i, e := range []v1.WorkerEvent{
		{Type: "input"}, used("error", 1), {Type: "text"}, // retried
		{Type: "input"}, // steering joins the turn
		used("aborted", 2),
		{Type: "input"},
		{Type: "tool_call", Tool: askTool, CallID: "q", Input: map[string]any{"question": " "}},
		{Type: "tool_result", CallID: "q", Output: "plain"},
		{Type: "something_new"},
	} {
		e.Offset = int64(i + 1)
		entries = appendEntries(entries, &c, "w", "lead", e)
	}
	kinds := make([]string, 0, len(entries))
	for i := range entries {
		kinds = append(kinds, entries[i].Kind)
	}
	want := []string{
		"turn_start", "message", "usage", "text", "message", "usage",
		"turn_end", "turn_start", "message", "tool_call", "tool_result",
	}
	if !slices.Equal(kinds, want) || c.Offset != 9 || c.Turn != 3 {
		t.Errorf("kinds = %v, cursor %+v", kinds, c)
	}
}

func TestOutputTextReadsContentBlocks(t *testing.T) {
	long := blocks(t, strings.Repeat("é\"\n", eventsText))
	cut, _ := cutText(long)
	for output, want := range map[string]string{
		blocks(t, "a\nb"): "a\nb",
		`[{"type":"text","text":"a"},{"type":"image"}]`: "a\n[image]",
		"not blocks": "not blocks",
		"[1, 2":      "[1, 2",
	} {
		if got := outputText(output); got != want {
			t.Errorf("outputText(%q) = %q, want %q", output, got, want)
		}
	}
	got := outputText(cut)
	if !strings.HasPrefix(got, "é\"\né") || !strings.HasSuffix(got, eventsCutNote) {
		t.Errorf("a cut result = %.40q ... %q", got, got[max(len(got)-30, 0):])
	}
}
