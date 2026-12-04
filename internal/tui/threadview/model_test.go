package threadview

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	v1 "github.com/tmih06/nightshift/api/v1"
	ghtheme "github.com/tmih06/nightshift/internal/ghdash/tui/theme"
)

// fakeAPI serves the pages a test sends it, one stream at a time.
type fakeAPI struct {
	sessions []v1.Session
	pages    chan v1.SessionThread
	drop     chan error

	mu sync.Mutex
	// followed is each stream's "parent cursor".
	followed []string
}

func newFakeAPI(parents ...string) *fakeAPI {
	f := &fakeAPI{pages: make(chan v1.SessionThread), drop: make(chan error)}
	for _, p := range parents {
		f.sessions = append(f.sessions, v1.Session{Parent: p, Workers: 1, Active: 1})
	}
	return f
}

func (f *fakeAPI) Sessions(context.Context) ([]v1.Session, error) { return f.sessions, nil }

func (f *fakeAPI) FollowThread(ctx context.Context, parent, cursor string, fn func(v1.SessionThread) error) error {
	f.mu.Lock()
	f.followed = append(f.followed, parent+" "+cursor)
	f.mu.Unlock()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-f.drop:
			return err
		case page := <-f.pages:
			if err := fn(page); err != nil {
				return err
			}
		}
	}
}

func (f *fakeAPI) streams() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.followed...)
}

// shown is the tab on a screen of the given size with its sessions listed.
func shown(t *testing.T, f *fakeAPI, width, height int) Model {
	t.Helper()
	m := New(*ghtheme.DefaultTheme, f)
	m, _ = m.Update(tea.WindowSizeMsg{Width: width, Height: height})
	m, _ = m.SetHidden(false)
	m = listed(m, f.sessions)
	t.Cleanup(func() { m.SetHidden(true) })
	return m
}

// listed is m with the newest list request answered.
func listed(m Model, sessions []v1.Session) Model {
	m, _ = m.Update(sessionsMsg{asked: m.listsAsked, sessions: sessions})
	return m
}

// endAtCleanup ends the stream m follows when the test returns: shown only
// knows the one it started.
func endAtCleanup(t *testing.T, m Model) {
	t.Helper()
	last := m.follow
	t.Cleanup(func() {
		m.SetHidden(true)
		select {
		case <-last.done:
		case <-time.After(5 * time.Second):
			t.Error("the stream outlived the test")
		}
	})
}

// deliver has the stream send page and the tab take it in.
func deliver(t *testing.T, m Model, f *fakeAPI, page v1.SessionThread) Model {
	t.Helper()
	next := m.follow.next()
	select {
	case f.pages <- page:
	case <-time.After(5 * time.Second):
		t.Fatal("no stream took the page")
	}
	m, _ = m.Update(next())
	return m
}

func press(m Model, keys ...string) Model {
	for _, k := range keys {
		code, _ := utf8.DecodeRuneInString(k)
		msg := tea.KeyPressMsg{Text: k, Code: code}
		switch k {
		case "enter":
			msg = tea.KeyPressMsg{Code: tea.KeyEnter}
		case "esc":
			msg = tea.KeyPressMsg{Code: tea.KeyEscape}
		case "end":
			msg = tea.KeyPressMsg{Code: tea.KeyEnd}
		}
		m, _ = m.Update(msg)
	}
	return m
}

func screen(m Model) string { return ansi.Strip(m.View()) }

func expect(t *testing.T, m Model, want ...string) {
	t.Helper()
	got := screen(m)
	for _, w := range want {
		if !strings.Contains(got, w) {
			t.Errorf("the screen is missing %q:\n%s", w, got)
		}
	}
}

func refuse(t *testing.T, m Model, unwanted ...string) {
	t.Helper()
	got := screen(m)
	for _, w := range unwanted {
		if strings.Contains(got, w) {
			t.Errorf("the screen shows %q:\n%s", w, got)
		}
	}
}

// made is when the worker was made.
func made() time.Time { return time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC) }

func people(state string) []v1.ThreadParticipant {
	return []v1.ThreadParticipant{
		{ID: "lead-1", Role: v1.RoleLead},
		{ID: "w-1", Role: v1.RoleWorker, Name: "fixer", Parent: "lead-1", State: state, Model: "sonnet", CreatedAt: made()},
	}
}

func entry(n int, kind string, with func(*v1.ThreadEntry)) v1.ThreadEntry {
	e := v1.ThreadEntry{ID: fmt.Sprintf("w-1@%d/%s", n, kind), Thread: "w-1", From: "w-1", Kind: kind, Turn: 1}
	if with != nil {
		with(&e)
	}
	return e
}

// liveTurn is a turn that is still running: a tool has not returned.
func liveTurn() v1.SessionThread {
	return v1.SessionThread{
		Version: v1.ThreadVersion, Parent: "lead-1", Participants: people(v1.RunWorking), Next: "c1",
		Entries: []v1.ThreadEntry{
			entry(1, v1.EntryTurnStart, nil),
			entry(1, v1.EntryMessage, func(e *v1.ThreadEntry) { e.From, e.To, e.Text = "lead-1", "w-1", "fix the parser" }),
			entry(2, v1.EntryText, func(e *v1.ThreadEntry) { e.Text = "Reading it first." }),
			entry(3, v1.EntryToolCall, func(e *v1.ThreadEntry) {
				e.CallID, e.Tool, e.Input = "c-1", "bash", map[string]any{"command": "cat parser.go"}
			}),
			entry(4, v1.EntryUsage, func(e *v1.ThreadEntry) {
				e.Usage = &v1.ThreadUsage{Input: 1200, Output: 40, CacheRead: 15000, CostUSD: 0.0125}
			}),
		},
	}
}

// turnEnd is the rest of liveTurn.
func turnEnd() v1.SessionThread {
	return v1.SessionThread{
		Version: v1.ThreadVersion, Parent: "lead-1", Participants: people(v1.RunWaiting), Next: "c2",
		Entries: []v1.ThreadEntry{
			entry(5, v1.EntryToolResult, func(e *v1.ThreadEntry) { e.CallID, e.Tool, e.Output = "c-1", "bash", "package parser" }),
			entry(6, v1.EntryText, func(e *v1.ThreadEntry) { e.Text = "Fixed." }),
			entry(7, v1.EntryTurnEnd, nil),
		},
	}
}

func TestALiveTurnGrowsAsItHappens(t *testing.T) {
	f := newFakeAPI("lead-1")
	m := shown(t, f, 130, 30)
	m = deliver(t, m, f, liveTurn())
	expect(t, m, "Sessions (1)", "lead-1", "● fixer", "working", "LEAD  to fixer", "fix the parser")

	m = press(m, "j")
	expect(t, m, "fixer  ● working", "sonnet", "1 turn · 1200 in · 40 out · 15.0k cached · $0.0125",
		"── turn 1", "Reading it first.", "▸ bash  cat parser.go  …", "● turn 1 working")

	m = deliver(t, m, f, turnEnd())
	expect(t, m, "▸ bash  cat parser.go  ✓", "Fixed.", "└ turn 1 done · 1200 in", "○ waiting for a message")
	refuse(t, m, "● turn 1", "package parser")

	// A page sent twice adds nothing.
	m = deliver(t, m, f, turnEnd())
	if n := strings.Count(screen(m), "Fixed."); n != 1 {
		t.Errorf("a repeated page shows its text %d times", n)
	}
}

func TestToolCallsOpenAndClose(t *testing.T) {
	f := newFakeAPI("lead-1")
	m := shown(t, f, 130, 30)
	m = deliver(t, deliver(t, m, f, liveTurn()), f, turnEnd())
	m = press(m, "j", "enter") // the worker, then into its thread
	m = press(m, "enter")      // the newest call
	expect(t, m, "▾ bash", "command: cat parser.go", "output", "package parser")
	m = press(m, "enter")
	refuse(t, m, "▾ bash", "package parser")
	m = press(m, "o")
	expect(t, m, "▾ bash", "package parser")

	// A click on the call's line closes it again.
	line := m.calls[0].line - m.first() + headerRows
	m, _ = m.Update(tea.MouseClickMsg{X: 60, Y: line, Button: tea.MouseLeft})
	refuse(t, m, "▾ bash")
}

func TestScrollingBackStaysPutWhileTheThreadGrows(t *testing.T) {
	f := newFakeAPI("lead-1")
	m := shown(t, f, 100, 8)
	page := liveTurn()
	for i := range 30 {
		page.Entries = append(page.Entries, entry(100+i, v1.EntryText, func(e *v1.ThreadEntry) { e.Text = fmt.Sprintf("line-%02d", i) }))
	}
	m = press(deliver(t, m, f, page), "j", "enter")
	expect(t, m, "line-29")

	m = press(m, "g")
	expect(t, m, "↑ scrolled · G follows", "── turn 1", "fix the parser")
	m = deliver(t, m, f, turnEnd())
	expect(t, m, "── turn 1")
	refuse(t, m, "Fixed.")

	m = press(m, "G")
	expect(t, m, "Fixed.", "waiting for a message")
	refuse(t, m, "↑ scrolled")

	// The wheel scrolls back too, and scrolling to the end follows again.
	m, _ = m.Update(tea.MouseWheelMsg{X: 60, Y: 3, Button: tea.MouseWheelUp})
	if !m.pinned {
		t.Error("wheel up did not leave the end")
	}
	m, _ = m.Update(tea.MouseWheelMsg{X: 60, Y: 3, Button: tea.MouseWheelDown})
	if m.pinned {
		t.Error("wheel down to the end did not follow it again")
	}
}

func TestADroppedStreamResumesWhereItGotTo(t *testing.T) {
	f := newFakeAPI("lead-1")
	m := shown(t, f, 130, 30)
	m = deliver(t, m, f, liveTurn())

	next := m.follow.next()
	f.drop <- errors.New("connection reset")
	m, _ = m.Update(next())
	expect(t, m, "Lost the stream, retrying: connection reset", "fix the parser")

	m = deliver(t, m, f, turnEnd()) // after retryAfter, a second stream
	refuse(t, m, "Lost the stream")
	if followed := f.streams(); strings.Join(followed, ",") != "lead-1 ,lead-1 c1" {
		t.Errorf("followed %q", followed)
	}
}

func TestLeavingTheTabEndsTheStream(t *testing.T) {
	f := newFakeAPI("lead-1", "lead-2")
	m := shown(t, f, 130, 30)
	m = deliver(t, m, f, liveTurn())
	first := m.follow

	hidden, _ := m.SetHidden(true)
	select {
	case <-first.done:
	case <-time.After(5 * time.Second):
		t.Fatal("the stream outlived the tab")
	}
	// A page of the ended stream changes nothing.
	hidden, _ = hidden.Update(pageMsg{from: first, page: turnEnd()})
	refuse(t, hidden, "Fixed.")

	m, _ = hidden.SetHidden(false)
	m = deliver(t, m, f, turnEnd())
	if followed := f.streams(); followed[len(followed)-1] != "lead-1 c1" {
		t.Errorf("shown again, followed %q", followed)
	}

	// Another session ends this one's stream and starts its own from the top.
	second := m.follow
	m = press(m, "j", "j") // its worker, then the next session
	if m.selected.parent != "lead-2" {
		t.Fatalf("selected %+v", m.selected)
	}
	select {
	case <-second.done:
	case <-time.After(5 * time.Second):
		t.Fatal("the stream outlived its selection")
	}
	endAtCleanup(t, m)
	refuse(t, m, "fix the parser")
	deliver(t, m, f, v1.SessionThread{Parent: "lead-2", Participants: []v1.ThreadParticipant{{ID: "lead-2", Role: v1.RoleLead}}})
	if followed := f.streams(); followed[len(followed)-1] != "lead-2 " {
		t.Errorf("followed %q", followed)
	}
}

func TestANameUsedAgainReplacesTheOldWorkersEntries(t *testing.T) {
	f := newFakeAPI("lead-1")
	m := shown(t, f, 130, 30)
	m = press(deliver(t, m, f, liveTurn()), "j")

	again := liveTurn()
	again.Participants[1].CreatedAt = made().Add(time.Hour)
	again.Entries = []v1.ThreadEntry{
		entry(1, v1.EntryMessage, func(e *v1.ThreadEntry) { e.From, e.To, e.Text = "lead-1", "w-1", "start over" }),
	}
	m = deliver(t, m, f, again)
	expect(t, m, "start over")
	refuse(t, m, "fix the parser")

	// A worker that is gone takes its entries and the selection with it.
	m = deliver(t, m, f, v1.SessionThread{Parent: "lead-1", Participants: people("")[:1]})
	refuse(t, m, "start over", "fixer")
	if m.selected.worker != "" {
		t.Errorf("selected %+v", m.selected)
	}
}

func TestHowFinishedWorkersRead(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*v1.ThreadParticipant)
		want   []string
	}{
		{"done", func(p *v1.ThreadParticipant) { p.State = v1.RunDone }, []string{"✓ fixer", "✓ finished"}},
		{"failed", func(p *v1.ThreadParticipant) { p.State, p.Error = v1.RunFailed, "no model" }, []string{"✗ failed: no model"}},
		{"deleted", func(p *v1.ThreadParticipant) { p.Deleted = true }, []string{"⊘ fixer", "deleted · its volume is kept"}},
		{"unreadable", func(p *v1.ThreadParticipant) { p.Unavailable = "its transcript cannot be read right now" }, []string{"! its transcript cannot be read"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeAPI("lead-1")
			m := shown(t, f, 130, 30)
			page := liveTurn()
			tc.change(&page.Participants[1])
			m = press(deliver(t, m, f, page), "j")
			expect(t, m, tc.want...)
		})
	}
}

func TestWhatAWorkerWritesCannotDriveTheTerminal(t *testing.T) {
	f := newFakeAPI("lead-1")
	m := shown(t, f, 130, 30)
	page := liveTurn()
	hostile := "a\x1b[2Jb\x1b]0;title\x07c\rd\u202ee\x08f"
	page.Entries[2].Text = hostile
	page.Entries[3].Input = map[string]any{"command": hostile + "\ng"}
	m = press(deliver(t, m, f, page), "j", "o")
	raw := m.View()
	for _, bad := range []string{"\x1b[2J", "\x1b]0;", "\x07", "\r", "\u202e", "\x08"} {
		if strings.Contains(raw, bad) {
			t.Errorf("%q reached the screen", bad)
		}
	}
	expect(t, m, "abcdef")
}

func TestTheScreenFitsItsSize(t *testing.T) {
	for _, size := range [][2]int{{130, 30}, {80, 12}, {50, 10}, {20, 4}} {
		f := newFakeAPI("lead-1")
		m := shown(t, f, size[0], size[1])
		page := liveTurn()
		page.Entries[2].Text = strings.Repeat("wide 世界 ", 60)
		m = deliver(t, m, f, page)
		for _, keys := range [][]string{nil, {"j"}, {"enter", "o"}, {"esc"}} {
			m = press(m, keys...)
			rows := strings.Split(m.View(), "\n")
			if len(rows) != size[1] {
				t.Errorf("%v after %v: %d rows", size, keys, len(rows))
			}
			for _, row := range rows {
				if w := ansi.StringWidth(row); w > size[0] {
					t.Errorf("%v after %v: a row is %d wide: %q", size, keys, w, ansi.Strip(row))
				}
			}
		}
	}
}

// saying is liveTurn with the worker's text changed.
func saying(t *testing.T, text string) Model {
	t.Helper()
	f := newFakeAPI("lead-1")
	m := shown(t, f, 130, 40)
	page := liveTurn()
	page.Entries[2].Text = text
	return press(deliver(t, m, f, page), "j")
}

func TestAgentTextIsDrawnAsMarkdown(t *testing.T) {
	m := saying(t, "## Plan\n- read `parser.go`\n- **then** fix it\n\n```go\nflush()\n```\n"+
		"| file | lines |\n|---|---|\n| parser.go | 80 |\n\nfirst line\nsecond line")
	expect(t, m, "Plan", "• read", "• then fix it", "flush()", "│ lines", "──┼──", "│ 80", "first line", "second line")
	refuse(t, m, "## Plan", "**then**", "```", "|---|", "first line second")
}

func TestMarkdownHidesNothingAnAgentWrote(t *testing.T) {
	m := saying(t, "Use Vec<String> or <name> here.\n\n<div>boxed</div>\n\n<!-- aside -->\n\n"+
		"see [the guide](https://example.com/g)\n\n`a<b>`")
	expect(t, m, "Use Vec<String> or <name> here.", "<div>boxed</div>", "<!-- aside -->",
		"the guide https://example.com/g", "a<b>")
	// A link is never made one the terminal follows under other words.
	if strings.Contains(m.View(), "\x1b]8;") {
		t.Error("the thread holds a terminal hyperlink")
	}
}

// Glamour turns a character reference into the character it names, so a worker
// could write an escape sequence without sending one.
func TestMarkdownCannotMakeEscapeSequences(t *testing.T) {
	m := saying(t, "a&#27;[8mb&#x1b;]0;title&#7;c&#x202e;d&rlm;e &#27 `&#27;[2J` [x](http://h/&#27;[2J)\n\n"+
		"| &#27;[2J |\n|---|\n| &#x9b;2J |")
	view := m.View()
	for _, bad := range []string{"\x1b[8m", "\x1b]", "\x1b[2J", "\x07", "\u202e", "\u200f", "\u009b"} {
		if strings.Contains(view, bad) {
			t.Errorf("the view holds %q", bad)
		}
	}
}

func TestEachSpeakerIsNamedOverWhatTheySaid(t *testing.T) {
	f := newFakeAPI("lead-1")
	m := shown(t, f, 130, 40)
	m = deliver(t, m, f, liveTurn())
	// A turn still running has no reply to show the lead.
	refuse(t, m, "Reading it first.")

	m = press(m, "j")
	got := screen(m)
	if n := strings.Count(got, " WORKER  fixer"); n != 1 {
		t.Errorf("the worker's text and call are under %d names:\n%s", n, got)
	}
	// Its words and its call are both down the side of its block.
	expect(t, m, " LEAD  to fixer", "▌ fix the parser", "▌ Reading it first.", "▌ ▸ bash")

	m = press(deliver(t, m, f, turnEnd()), "esc", "k")
	expect(t, m, " LEAD  to fixer", " WORKER  fixer replies", "▌ Fixed.")
	refuse(t, m, "Reading it first.")
}

func TestAQuestionIsNotAlsoAReply(t *testing.T) {
	entries := []v1.ThreadEntry{
		entry(1, v1.EntryText, func(e *v1.ThreadEntry) { e.Text = "Let me ask." }),
		entry(2, v1.EntryQuestion, nil),
		entry(3, v1.EntryTurnEnd, nil),
	}
	got := exchange(entries)
	if len(got) != 1 || got[0].Kind != v1.EntryQuestion {
		t.Errorf("the lead sees %d entries, want only the question", len(got))
	}
}

func TestAnOpenCallNamesEachArgument(t *testing.T) {
	f := newFakeAPI("lead-1")
	m := shown(t, f, 130, 30)
	page := liveTurn()
	page.Entries[3].Tool = "edit"
	page.Entries[3].Input = map[string]any{"new": "flush()\nreturn out", "path": "parser.go"}
	m = press(deliver(t, m, f, page), "j", "o")
	got := screen(m)
	path, next := strings.Index(got, "│ path: parser.go"), strings.Index(got, "│ new:")
	if path < 0 || next < path {
		t.Errorf("the path is not listed first:\n%s", got)
	}
	expect(t, m, "│   flush()", "│   return out")
}

func TestLongNamesLeaveTheCountsAndStates(t *testing.T) {
	long := strings.Repeat("very-long-name-", 6)
	for _, width := range []int{50, 80, 130} {
		f := newFakeAPI(long)
		m := shown(t, f, width, 12)
		page := liveTurn()
		page.Parent, page.Participants[1].Name = long, long
		m = deliver(t, m, f, page)
		expect(t, m, "1/1", " working")
	}
}

func TestBeingScrolledBackShowsBesideALongSummary(t *testing.T) {
	f := newFakeAPI("lead-1")
	m := shown(t, f, 84, 8)
	m = press(deliver(t, m, f, liveTurn()), "j", "enter", "g")
	expect(t, m, "↑ scrolled · G follows")
}

func TestTheSelectedRowIsHighlightedToTheEnd(t *testing.T) {
	f := newFakeAPI("lead-1")
	m := shown(t, f, 130, 30)
	m = press(deliver(t, m, f, liveTurn()), "j")
	list, _ := m.paneWidths()
	highlight := sgr(m.st.selected)
	row := ansi.Cut(strings.Split(m.View(), "\n")[headerRows+1], 0, list)
	// Every part resets the style, so each has to bring the highlight back.
	for _, part := range strings.SplitAfter(row, "\x1b[m") {
		if ansi.StringWidth(part) > 0 && !strings.Contains(part, highlight) {
			t.Errorf("%q is not highlighted in %q", ansi.Strip(part), ansi.Strip(row))
		}
	}
}

// sgr is what style writes into an escape sequence for its colors.
func sgr(style lipgloss.Style) string {
	written, _, _ := strings.Cut(strings.TrimPrefix(style.Render("x"), "\x1b["), "m")
	return written
}

// The theme's faint border is all but the background of a dark terminal, which
// made the turn rules and the pane divider unreadable.
func TestNothingIsDrawnInTheInvisibleBorderColor(t *testing.T) {
	f := newFakeAPI("lead-1")
	m := shown(t, f, 130, 30)
	m = press(deliver(t, m, f, liveTurn()), "j", "o")
	faint := sgr(lipgloss.NewStyle().Foreground(ghtheme.DefaultTheme.FaintBorder))
	if strings.Contains(m.View(), faint) {
		t.Error("something is drawn in the faint border color")
	}
}
