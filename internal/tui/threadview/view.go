package threadview

import (
	"fmt"
	"strings"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	v1 "github.com/tmih06/nightshift/api/v1"
)

const (
	// narrow is the width under which one pane shows at a time.
	narrow = 80
	// The list takes a quarter of a wide screen, within these.
	minList, maxList = 30, 40
	divider          = "│ "
	// headerRows are each pane's title and the rule under it.
	headerRows = 2
)

// paneWidths is the width of the list and of the thread; zero hides a pane.
func (m Model) paneWidths() (list, thread int) {
	switch {
	case m.width >= narrow:
		list = min(maxList, max(minList, m.width/4))
		return list, m.width - list - lipgloss.Width(divider)
	case m.inThread:
		return 0, m.width
	}
	return m.width, 0
}

// bodyHeight is the lines between the headings and the key hints.
func (m Model) bodyHeight() int { return max(1, m.height-headerRows-1) }

// View draws the visible lines of both panes.
func (m Model) View() string {
	if m.width <= 0 || m.height <= 0 {
		return ""
	}
	left, right := m.paneWidths()
	rows := m.rows()
	first := m.first()
	var b strings.Builder
	for y := range m.height - 1 {
		if left > 0 {
			b.WriteString(m.listLine(rows, y, left))
		}
		if left > 0 && right > 0 {
			joint := divider
			if y == headerRows-1 {
				joint = "┼─" // the two rules meet
			}
			b.WriteString(m.st.rule.Render(joint))
		}
		if right > 0 {
			b.WriteString(ansi.Truncate(m.threadLine(first, y, right), right, "…"))
		}
		b.WriteByte('\n')
	}
	b.WriteString(ansi.Truncate(m.hints(), m.width, "…"))
	return b.String()
}

// threadLine is line y of the thread pane, whose body starts at line first.
func (m Model) threadLine(first, y, width int) string {
	switch y {
	case 0:
		return m.heading(width)
	case 1:
		return m.subheading(width)
	}
	if at := first + y - headerRows; at < len(m.lines) {
		return m.lines[at]
	}
	if len(m.lines) == 0 {
		note := m.empty()
		// A blank line parts the note from the rule, where there is room.
		gap := min(1, m.bodyHeight()-1)
		if at := y - headerRows - gap; at >= 0 && at < len(note) {
			return "  " + m.st.faint.Render(note[at])
		}
	}
	return ""
}

// empty says why the thread pane has nothing in it.
func (m Model) empty() []string {
	switch {
	case m.thread.err != nil:
		return nil // the heading says it
	case m.selected.parent == "":
		return []string{"Nothing to show yet.", "A session appears once a lead starts resident workers."}
	case !m.thread.loaded:
		return []string{"Loading the thread…"}
	}
	return []string{"Nothing has been said yet."}
}

func pad(s string, width int, fill lipgloss.Style) string {
	s = ansi.Truncate(s, width, "…")
	if gap := width - lipgloss.Width(s); gap > 0 {
		s += fill.Render(strings.Repeat(" ", gap))
	}
	return s
}

// spread puts left and right at the two ends of width cells. Right gives way
// when both do not fit.
func spread(left, right string, width int, fill lipgloss.Style) string {
	gap := width - lipgloss.Width(left) - lipgloss.Width(right)
	if gap < 1 {
		return pad(left, width, fill)
	}
	return left + fill.Render(strings.Repeat(" ", gap)) + right
}

// rule is a line across a pane, with an optional label near its start and note
// at its end; the label gives way to the note. The pane that has the keys draws
// its rule in color.
func (m Model) rule(width int, focused bool, label, note string) string {
	line := m.st.rule
	if focused {
		line = m.st.ok
	}
	head, tail := "", ""
	if label != "" {
		head = line.Render("─ ") + label + " "
	}
	if note != "" {
		tail = " " + note + line.Render(" ─")
	}
	room := max(0, width-lipgloss.Width(tail))
	head = ansi.Truncate(head, room, "…")
	return head + line.Render(strings.Repeat("─", max(0, room-lipgloss.Width(head)))) + tail
}

func stateMark(m Model, p v1.ThreadParticipant) (string, lipgloss.Style) {
	switch {
	case p.Deleted:
		return "⊘", m.st.faint
	case p.State == v1.RunFailed:
		return "✗", m.st.bad
	case p.State == v1.RunDone:
		return "✓", m.st.faint
	case p.State == v1.RunWaiting:
		return "○", m.st.warn
	}
	return "●", m.st.ok
}

func stateWord(p v1.ThreadParticipant) string {
	if p.Deleted {
		return "deleted"
	}
	return p.State
}

// listLine is line y of the list pane: its headings, then the rows in view.
func (m Model) listLine(rows []row, y, width int) string {
	plain := lipgloss.NewStyle()
	switch y {
	case 0:
		active := 0
		for _, s := range m.sessions {
			active += s.Active
		}
		note := ""
		if active > 0 {
			note = m.st.ok.Render(fmt.Sprintf("%d active ", active))
		}
		return spread(" "+m.st.title.Render(fmt.Sprintf("Sessions (%d)", len(m.sessions))), note, width, plain)
	case 1:
		// The rows of an earlier answer stay up, so a failed refresh is said here.
		failed := ""
		if m.listErr != nil && len(rows) > 0 {
			failed = m.st.bad.Render("stale: " + oneLine(m.listErr.Error()))
		}
		return m.rule(width, !m.inThread, failed, "")
	}
	if at := m.listTop + y - headerRows; at < len(rows) {
		return m.rowLine(rows, at, width)
	}
	note := ""
	if y == headerRows {
		note = " " + m.listNote()
	}
	return pad(note, width, plain)
}

// rowLine draws one row of the list, highlighted when it is the selected one.
func (m Model) rowLine(rows []row, at, width int) string {
	r := rows[at]
	// Each styled part carries the highlight itself: a style around the whole
	// line would end at the first part's reset.
	paint := func(s lipgloss.Style) lipgloss.Style {
		if r == m.selected {
			return s.Background(m.st.selected.GetBackground())
		}
		return s
	}
	bar := " "
	switch {
	case r == m.selected && !m.inThread:
		bar = paint(m.st.ok).Render("▌")
	case r == m.selected:
		bar = paint(m.st.faint).Render("▌")
	}
	var left, right string
	if r.worker == "" {
		left, right = m.sessionRow(r.parent, width-2, paint)
	} else {
		last := at+1 >= len(rows) || rows[at+1].worker == ""
		left, right = m.workerRow(r.worker, last, width-2, paint)
	}
	fill := paint(m.st.text)
	return bar + spread(left, right+fill.Render(" "), width-1, fill)
}

// listNote says why the list has no rows.
func (m Model) listNote() string {
	switch {
	case m.listErr != nil:
		return m.st.bad.Render(oneLine(m.listErr.Error()))
	case !m.loaded:
		return m.st.faint.Render("Loading…")
	case len(m.sessions) == 0:
		return m.st.faint.Render("No sessions yet.")
	}
	return ""
}

// sessionRow is a session's name, and how many of its workers are active. The
// followed session is open over its workers.
func (m Model) sessionRow(parent string, width int, paint func(lipgloss.Style) lipgloss.Style) (left, right string) {
	for _, s := range m.sessions {
		if s.Parent != parent {
			continue
		}
		arrow := "▸ "
		if parent == m.thread.parent {
			arrow = "▾ "
		}
		count := m.st.faint
		if s.Active > 0 {
			count = m.st.ok
		}
		tail := fmt.Sprintf(" %d/%d", s.Active, s.Workers)
		room := max(0, width-len(tail)-3) // the arrow, and a gap
		left = paint(m.st.faint).Render(arrow) + paint(m.st.title).Render(ansi.Truncate(oneLine(s.Parent), room, "…"))
		right = paint(count).Render(tail)
	}
	return left, right
}

// workerRow is a worker's mark and name, hung under its session, and its state.
func (m Model) workerRow(id string, last bool, width int, paint func(lipgloss.Style) lipgloss.Style) (left, right string) {
	p, ok := m.thread.participant(id)
	if !ok {
		return "", ""
	}
	mark, style := stateMark(m, p)
	branch := " ├ "
	if last {
		branch = " └ "
	}
	tail := " " + stateWord(p)
	name := m.st.text
	if p.Deleted {
		name = m.st.faint
	}
	room := max(0, width-lipgloss.Width(tail)-6) // the branch, the mark, and a gap
	left = paint(m.st.rule).Render(branch) + paint(style).Render(mark+" ") +
		paint(name).Render(ansi.Truncate(m.name(p.ID), room, "…"))
	return left, paint(style).Render(tail)
}

// back marks a thread that has the whole of a narrow screen.
func (m Model) back() string {
	if left, _ := m.paneWidths(); left == 0 {
		return m.st.faint.Render("‹ ")
	}
	return ""
}

// heading names what the thread pane shows: a worker, or a session's lead.
func (m Model) heading(width int) string {
	if m.selected.parent == "" {
		return ""
	}
	var left, right string
	if p, ok := m.thread.participant(m.selected.worker); ok {
		mark, style := stateMark(m, p)
		left = m.st.title.Render(m.name(p.ID)) + "  " + style.Render(mark+" "+stateWord(p))
		right = m.st.faint.Render(oneLine(p.Model))
	} else {
		left = m.st.title.Render(oneLine(m.selected.parent)) + m.st.faint.Render("  lead's view")
		if n := len(m.thread.workers()); n > 0 {
			right = m.st.faint.Render(counted(n, "worker"))
		}
	}
	return spread(m.back()+left, right+" ", width, lipgloss.NewStyle())
}

func counted(n int, what string) string {
	if n == 1 {
		return "1 " + what
	}
	return fmt.Sprintf("%d %ss", n, what)
}

// subheading is the rule under the heading: what the thread adds up to, that
// the view is held back from its end, or that the stream is lost.
func (m Model) subheading(width int) string {
	switch {
	case m.thread.err != nil:
		return m.st.bad.Render("Lost the stream, retrying: " + oneLine(m.thread.err.Error()))
	case m.selected.parent == "":
		return m.rule(width, m.inThread, "", "")
	}
	note := ""
	if m.pinned {
		note = m.st.warn.Render("↑ scrolled · G follows")
	}
	return m.rule(width, m.inThread, m.st.faint.Render(m.summary()), note)
}

// summary is the selected worker's turns and usage in a few words.
func (m Model) summary() string {
	if m.selected.worker == "" {
		return "what the lead and its workers said"
	}
	var total usage
	turns := 0
	for i := range m.thread.entries {
		if e := &m.thread.entries[i]; e.Thread == m.selected.worker {
			total.add(e.Usage)
			turns = max(turns, e.Turn)
		}
	}
	return counted(turns, "turn") + " · " + total.String()
}

// hints are the keys that work where the focus is.
func (m Model) hints() string {
	keys := [][2]string{{"j/k", "select"}, {enterKey, "open thread"}, {"r", "refresh"}, {"tab", "next tab"}, {"q", "quit"}}
	if m.inThread {
		keys = [][2]string{
			// The first ones are what a narrow screen has room for.
			{"j/k", "scroll"}, {"esc", "back"}, {"n/p", "tool call"},
			{enterKey, "expand"}, {"o", "all"}, {"g/G", "top/follow"}, {"q", "quit"},
		}
	}
	var b strings.Builder
	b.WriteByte(' ')
	for i, k := range keys {
		if i > 0 {
			b.WriteString(m.st.rule.Render(" • "))
		}
		b.WriteString(m.st.title.Render(k[0]) + " " + m.st.faint.Render(k[1]))
	}
	return b.String()
}
