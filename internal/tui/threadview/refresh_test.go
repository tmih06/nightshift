package threadview

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/text"

	v1 "github.com/tmih06/nightshift/api/v1"
)

func TestAnOlderListAnswerChangesNothing(t *testing.T) {
	f := newFakeAPI("lead-1", "lead-2")
	m := shown(t, f, 130, 30)
	m = press(m, "j")
	older := m.listsAsked + 1
	m = press(press(m, "r"), "r")
	m = listed(m, f.sessions)
	chosen := m.selected
	m, _ = m.Update(sessionsMsg{asked: older})
	if m.selected != chosen || len(m.sessions) != 2 {
		t.Errorf("an older answer moved the selection to %+v of %d", m.selected, len(m.sessions))
	}

	// Nor does one asked for before the tab was left and opened again.
	before := m.listsAsked + 1
	m = press(m, "r")
	m, _ = m.SetHidden(true)
	m, _ = m.SetHidden(false)
	endAtCleanup(t, m)
	m, _ = m.Update(sessionsMsg{asked: before})
	if m.selected != chosen || len(m.sessions) != 2 {
		t.Errorf("an earlier showing's answer left %+v of %d", m.selected, len(m.sessions))
	}
}

func TestAFailedRefreshShowsOverTheRowsItLeft(t *testing.T) {
	f := newFakeAPI("lead-1")
	m := shown(t, f, 130, 30)
	m = press(m, "r")
	endAtCleanup(t, m)
	m, _ = m.Update(sessionsMsg{asked: m.listsAsked, err: errors.New("forbidden")})
	expect(t, m, "lead-1", "stale: forbidden")
}

func TestOneBodyRowStillSaysWhatTheThreadIsDoing(t *testing.T) {
	m := shown(t, newFakeAPI("lead-1"), 80, headerRows+2)
	expect(t, m, "Loading the thread…")
}

func TestAReplacedWorkersCallsStartClosed(t *testing.T) {
	f := newFakeAPI("lead-1")
	m := shown(t, f, 130, 30)
	m = press(deliver(t, m, f, liveTurn()), "j", "enter", "enter")
	if len(m.open) != 1 {
		t.Fatalf("open = %v", m.open)
	}
	again := liveTurn()
	again.Participants[1].CreatedAt = made().Add(1)
	m = deliver(t, m, f, again)
	for id, open := range m.open {
		if open {
			t.Errorf("the new worker's call %s inherited being open", id)
		}
	}
}

func TestTheListShowsItsRowsAfterWorkersGo(t *testing.T) {
	f := newFakeAPI("lead-1", "lead-2", "lead-3")
	m := shown(t, f, 130, headerRows+3)
	page := liveTurn()
	for _, id := range []string{"w-2", "w-3", "w-4", "w-5"} {
		page.Participants = append(page.Participants, v1.ThreadParticipant{ID: id, Role: v1.RoleWorker, CreatedAt: made()})
	}
	m = press(deliver(t, m, f, page), "j", "j", "j", "j", "j")
	if m.listTop == 0 {
		t.Fatal("the list never scrolled")
	}
	m = deliver(t, m, f, v1.SessionThread{Parent: "lead-1", Participants: people("")[:1]})
	if at := m.selectedIndex(m.rows()); m.listTop > at {
		t.Errorf("the list starts at row %d, past the selected row %d", m.listTop, at)
	}
}

func TestTextAfterAQuestionIsNotAReply(t *testing.T) {
	got := exchange([]v1.ThreadEntry{
		entry(1, v1.EntryQuestion, nil),
		entry(2, v1.EntryText, func(e *v1.ThreadEntry) { e.Text = "While I wait." }),
		entry(3, v1.EntryTurnEnd, nil),
		entry(4, v1.EntryText, func(e *v1.ThreadEntry) { e.Text = "Done." }),
		entry(5, v1.EntryTurnEnd, nil),
	})
	said := make([]string, 0, len(got))
	for _, e := range got {
		said = append(said, e.Kind+" "+e.Text)
	}
	want := []string{v1.EntryQuestion + " ", v1.EntryText + " Done."}
	if !slices.Equal(said, want) {
		t.Errorf("the lead sees %q, want %q", said, want)
	}
}

func TestEnterOpensTheHighlightedCall(t *testing.T) {
	f := newFakeAPI("lead-1")
	m := shown(t, f, 130, 40)
	said := liveTurn()
	orphan := entry(9, v1.EntryToolResult, func(e *v1.ThreadEntry) { e.CallID, e.Tool, e.Output = "lost", "grep", "hit" })
	said.Entries = append(said.Entries, orphan)
	m = press(deliver(t, m, f, said), "j", "l")
	marked := (&page{m: &m}).toolCalls("w-1").marked
	m = press(m, "enter")
	if marked != orphan.ID || !m.open[marked] {
		t.Errorf("highlighted %q, opened %v", marked, m.open)
	}
}

// Each line of a block of HTML is found at once, so a long paste is not parsed
// again for every one of its lines.
func TestAWholeBlockOfTagsIsFoundInOneParse(t *testing.T) {
	source := []byte(strings.Repeat("<div>x</div>\n", 200))
	tags := htmlTags(source, goldmark.New().Parser().Parse(text.NewReader(source)))
	if len(tags) != 200 {
		t.Errorf("one parse found %d of 200 lines", len(tags))
	}
}

// Code that Markdown would find once a block of tags above it is escaped keeps
// its own text, however it is opened.
func TestCodeAfterABlockOfTagsKeepsItsOwn(t *testing.T) {
	for name, said := range map[string]string{
		"a fence":              "<div>\n<p>one</p>\n```\n<b>code</b>\n```",
		"a fence in a list":    "<div>\n<p>one</p>\n- ```\n  <b>code</b>\n  ```",
		"tildes in a list":     "<div>\n<p>one</p>\n1. ~~~\n   <b>code</b>\n   ~~~",
		"a span over lines":    "<div>\n<p>one</p>\na `\n<b>code</b>\n` b",
		"a span a tag opens":   "<div>\n<p>one</p> `\n<b>code</b>\n` b",
		"a fence in a meaning": "<div>\n<p>one</p>\n: ~~~\n  <b>code</b>\n  ~~~",
	} {
		t.Run(name, func(t *testing.T) {
			m := saying(t, said)
			expect(t, m, "<div>", "<p>one</p>", "<b>code</b>")
			refuse(t, m, "&lt;")
		})
	}
}
