// Package threadview is the Sessions tab: the sessions that have workers, and
// the thread of the one selected, live as it grows. It reaches the services
// only through API.
package threadview

import (
	"context"
	"time"

	tea "charm.land/bubbletea/v2"

	v1 "github.com/tmih06/nightshift/api/v1"
	ghtheme "github.com/tmih06/nightshift/internal/ghdash/tui/theme"
)

// API is what the tab asks of the Nightshift services. *client.Client
// satisfies it, and a test can stand in for it.
type API interface {
	Sessions(ctx context.Context) ([]v1.Session, error)
	FollowThread(ctx context.Context, parent, cursor string, fn func(v1.SessionThread) error) error
}

const (
	listEvery   = 5 * time.Second
	fetchWindow = 30 * time.Second
	wheelLines  = 3
	enterKey    = "enter"
)

// row is one line of the list: a session, or a worker of the one followed.
type row struct {
	parent string
	// worker is empty on the session's own row, which shows what its lead sent.
	worker string
}

// Model is the tab. Its zero state is the default everywhere: hidden, the list
// focused, the thread following its newest line, and tool calls closed.
type Model struct {
	api API
	st  styles

	width, height int
	shown         bool
	// gen counts showings, so a tick from before the tab was hidden is ignored.
	gen int

	sessions []v1.Session
	loaded   bool
	listErr  error
	// listsAsked numbers the list requests, and listsSettled is the newest
	// whose answer counts no more: an older one is stale.
	listsAsked   int
	listsSettled int

	selected row
	listTop  int

	// follow is the stream of selected.parent, while the tab is shown.
	follow *follower
	thread thread

	// inThread: keys scroll the thread rather than move the list.
	inThread bool
	// pinned: the thread stays at top instead of following its newest line.
	pinned bool
	top    int
	// call is the tool call enter opens or closes; empty is the newest.
	call    string
	open    map[string]bool
	allOpen bool

	// lines is the selected thread as drawn, and calls the line each of its
	// tool calls starts on.
	lines []string
	calls []callLine
	// markup remembers the texts already drawn.
	markup markup
}

// thread is what has arrived of one session's thread.
type thread struct {
	parent       string
	participants []v1.ThreadParticipant
	entries      []v1.ThreadEntry
	seen         map[string]bool
	cursor       string
	loaded       bool
	err          error
}

// New returns the tab, which asks nothing of the services until it is shown.
func New(theme ghtheme.Theme, api API) Model {
	return Model{api: api, st: newStyles(theme)}
}

// Messages the tab owns; the root model routes them here and nowhere else.
type (
	sessionsMsg struct {
		asked    int
		sessions []v1.Session
		err      error
	}
	tickMsg struct{ gen int }
	pageMsg struct {
		from *follower
		page v1.SessionThread
		err  error
	}
)

// Owns reports whether the tab handles msg itself.
func Owns(msg tea.Msg) bool {
	switch msg.(type) {
	case sessionsMsg, tickMsg, pageMsg:
		return true
	}
	return false
}

// SetHidden shows or hides the tab. Shown, it lists the sessions and follows
// the selected one; hidden, it stops both.
func (m Model) SetHidden(hidden bool) (Model, tea.Cmd) {
	if m.shown != hidden {
		return m, nil
	}
	m.shown = !hidden
	m.gen++
	if hidden {
		m.stopFollowing()
		return m, nil
	}
	// Answers asked for in an earlier showing are not for this one.
	m.listsSettled = m.listsAsked
	follow := m.followSelected()
	list := m.listSessions()
	return m, tea.Batch(list, m.tick(), follow)
}

func (m *Model) stopFollowing() {
	if m.follow != nil {
		m.follow.cancel()
		m.follow = nil
	}
}

// followSelected makes the stream the selected session's, carrying on where
// its thread got to when that is the one already held.
func (m *Model) followSelected() tea.Cmd {
	parent := m.selected.parent
	if parent == "" || !m.shown {
		return nil
	}
	if m.follow != nil && m.follow.parent == parent {
		return nil
	}
	m.stopFollowing()
	if m.thread.parent != parent {
		m.thread = thread{parent: parent, seen: map[string]bool{}}
		m.markup.drawn = nil
	}
	m.follow = startFollowing(m.api, parent, m.thread.cursor)
	return m.follow.next()
}

func (m *Model) listSessions() tea.Cmd {
	m.listsAsked++
	api, asked := m.api, m.listsAsked
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), fetchWindow)
		defer cancel()
		sessions, err := api.Sessions(ctx)
		return sessionsMsg{asked: asked, sessions: sessions, err: err}
	}
}

func (m Model) tick() tea.Cmd {
	gen := m.gen
	return tea.Tick(listEvery, func(time.Time) tea.Msg { return tickMsg{gen: gen} })
}

// Update handles one message.
func (m Model) Update(msg tea.Msg) (Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		m.rebuild()
		m.keepRowInView()
		return m, nil
	case sessionsMsg:
		return m.onSessions(msg)
	case tickMsg:
		if msg.gen != m.gen || !m.shown {
			return m, nil
		}
		list := m.listSessions()
		return m, tea.Batch(list, m.tick())
	case pageMsg:
		return m.onPage(msg)
	case tea.KeyPressMsg:
		return m.key(msg)
	case tea.MouseMsg:
		return m.mouse(msg)
	}
	return m, nil
}

func (m Model) onSessions(msg sessionsMsg) (Model, tea.Cmd) {
	if !m.shown || msg.asked <= m.listsSettled {
		return m, nil
	}
	m.listsSettled = msg.asked
	m.listErr = msg.err
	if msg.err != nil {
		return m, nil
	}
	m.sessions, m.loaded = msg.sessions, true
	known := false
	for _, s := range m.sessions {
		known = known || s.Parent == m.selected.parent
	}
	if !known {
		next := row{}
		if len(m.sessions) > 0 {
			next.parent = m.sessions[0].Parent
		}
		cmd := m.choose(next)
		return m, cmd
	}
	m.keepRowInView()
	return m, nil
}

func (m Model) onPage(msg pageMsg) (Model, tea.Cmd) {
	// A page of a stream that was dropped is dropped with it.
	if msg.from != m.follow || m.follow == nil {
		return m, nil
	}
	m.thread.err = msg.err
	if msg.err == nil {
		// A worker that took a replaced one's name starts with its calls closed.
		for _, id := range m.thread.add(msg.page) {
			delete(m.open, id)
		}
		m.followWorkers()
	}
	m.rebuild()
	m.keepRowInView()
	cmd := m.follow.next()
	return m, cmd
}

// add takes in a page, and returns the IDs of the entries it replaced.
func (t *thread) add(page v1.SessionThread) (dropped []string) {
	dropped = t.drop(page.Participants)
	t.loaded, t.participants, t.cursor = true, page.Participants, page.Next
	for i := range page.Entries {
		if id := page.Entries[i].ID; !t.seen[id] {
			t.seen[id] = true
			t.entries = append(t.entries, page.Entries[i])
		}
	}
	return dropped
}

// drop forgets the entries of a worker that left the session, or that a new one
// of the same name replaced: the services send that name's from the start. It
// returns the IDs it forgot.
func (t *thread) drop(now []v1.ThreadParticipant) (dropped []string) {
	made := map[string]time.Time{}
	for i := range now {
		if now[i].Role == v1.RoleWorker {
			made[now[i].ID] = now[i].CreatedAt
		}
	}
	gone := map[string]bool{}
	had := t.workers()
	for i := range had {
		if at, ok := made[had[i].ID]; !ok || !at.Equal(had[i].CreatedAt) {
			gone[had[i].ID] = true
		}
	}
	if len(gone) == 0 {
		return nil
	}
	kept := t.entries[:0]
	for i := range t.entries {
		if gone[t.entries[i].Thread] {
			delete(t.seen, t.entries[i].ID)
			dropped = append(dropped, t.entries[i].ID)
			continue
		}
		kept = append(kept, t.entries[i])
	}
	t.entries = kept
	return dropped
}

// followWorkers keeps the selection on a row that is still there.
func (m *Model) followWorkers() {
	if m.selected.worker == "" {
		return
	}
	if _, ok := m.thread.participant(m.selected.worker); !ok {
		m.selected.worker, m.pinned, m.call = "", false, ""
	}
}

// participant is the session's worker of that ID.
func (t *thread) participant(id string) (v1.ThreadParticipant, bool) {
	for i := range t.participants {
		if t.participants[i].Role == v1.RoleWorker && t.participants[i].ID == id {
			return t.participants[i], true
		}
	}
	return v1.ThreadParticipant{}, false
}

// workers are the followed session's, in the thread's order.
func (t *thread) workers() []v1.ThreadParticipant {
	var out []v1.ThreadParticipant
	for i := range t.participants {
		if t.participants[i].Role == v1.RoleWorker {
			out = append(out, t.participants[i])
		}
	}
	return out
}

// rows is the list: every session, with the workers of the followed one.
func (m Model) rows() []row {
	var rows []row
	for _, s := range m.sessions {
		rows = append(rows, row{parent: s.Parent})
		if s.Parent != m.thread.parent {
			continue
		}
		workers := m.thread.workers()
		for i := range workers {
			rows = append(rows, row{parent: s.Parent, worker: workers[i].ID})
		}
	}
	return rows
}

func (m Model) selectedIndex(rows []row) int {
	for i := range rows {
		if rows[i] == m.selected {
			return i
		}
	}
	return 0
}

// choose selects r, following its session, from the end of its thread.
func (m *Model) choose(r row) tea.Cmd {
	if r == m.selected {
		return nil
	}
	m.selected = r
	m.pinned, m.top, m.call = false, 0, ""
	cmd := m.followSelected()
	if r.parent == "" {
		m.stopFollowing()
		m.thread = thread{}
	}
	m.rebuild()
	m.keepRowInView()
	return cmd
}

func (m *Model) move(delta int) tea.Cmd {
	rows := m.rows()
	if len(rows) == 0 {
		return nil
	}
	at := max(0, min(len(rows)-1, m.selectedIndex(rows)+delta))
	return m.choose(rows[at])
}

func (m *Model) keepRowInView() {
	rows := m.rows()
	height := m.bodyHeight()
	at := m.selectedIndex(rows)
	m.listTop = max(0, min(m.listTop, at, len(rows)-height))
	if at >= m.listTop+height {
		m.listTop = at - height + 1
	}
}

// first is the first thread line in view.
func (m Model) first() int {
	last := max(0, len(m.lines)-m.bodyHeight())
	if !m.pinned {
		return last
	}
	return max(0, min(m.top, last))
}

// scroll moves the thread by delta lines. Reaching the end follows it again.
func (m *Model) scroll(delta int) {
	m.scrollTo(m.first() + delta)
}

func (m *Model) scrollTo(line int) {
	last := max(0, len(m.lines)-m.bodyHeight())
	m.top = max(0, min(line, last))
	m.pinned = m.top < last
}

func (m Model) key(msg tea.KeyPressMsg) (Model, tea.Cmd) {
	switch k := msg.String(); k {
	case "q", "ctrl+c":
		m.stopFollowing()
		return m, tea.Quit
	case "r":
		m.stopFollowing()
		follow := m.followSelected()
		list := m.listSessions()
		return m, tea.Batch(list, follow)
	case "pgdown", "ctrl+d":
		m.scroll(m.bodyHeight() / 2)
	case "pgup", "ctrl+u":
		m.scroll(-m.bodyHeight() / 2)
	case "g", "home":
		m.scrollTo(0)
	case "G", "end":
		m.pinned = false
	case "o":
		m.allOpen, m.open = !m.allOpen, nil
		m.rebuild()
	default:
		if m.inThread {
			m.threadKey(k)
			return m, nil
		}
		cmd := m.listKey(k)
		return m, cmd
	}
	return m, nil
}

func (m *Model) listKey(k string) tea.Cmd {
	switch k {
	case "j", "down":
		return m.move(1)
	case "k", "up":
		return m.move(-1)
	case "l", "right", enterKey:
		m.focus(m.selected.parent != "")
	}
	return nil
}

func (m *Model) threadKey(k string) {
	switch k {
	case "j", "down":
		m.scroll(1)
	case "k", "up":
		m.scroll(-1)
	case "h", "left", "esc", "backspace":
		m.focus(false)
	case "n", "J":
		m.pickCall(1)
	case "p", "K":
		m.pickCall(-1)
	case enterKey, "space":
		if at := m.callIndex(); at >= 0 {
			m.toggle(m.calls[at].id)
		}
	}
}

// focus gives the keys to the thread or to the list. On a narrow screen it also
// chooses the pane shown.
func (m *Model) focus(inThread bool) {
	m.inThread = inThread
	m.rebuild()
}

// callIndex is the selected tool call, the newest when none was picked.
func (m Model) callIndex() int {
	for i := range m.calls {
		if m.calls[i].id == m.call {
			return i
		}
	}
	return len(m.calls) - 1
}

// pickCall selects the tool call delta from the selected one and brings it into
// view.
func (m *Model) pickCall(delta int) {
	if len(m.calls) == 0 {
		return
	}
	at := len(m.calls) - 1
	if m.call != "" {
		at = max(0, min(len(m.calls)-1, m.callIndex()+delta))
	} else if delta < 0 {
		at = max(0, at+delta)
	}
	m.call = m.calls[at].id
	m.rebuild()
	line, first := m.calls[at].line, m.first()
	if line < first || line >= first+m.bodyHeight() {
		m.scrollTo(line - m.bodyHeight()/3)
	}
}

// toggle opens or closes a tool call, leaving the view where it is.
func (m *Model) toggle(id string) {
	first := m.first()
	if m.open == nil {
		m.open = map[string]bool{}
	}
	m.open[id] = !m.open[id]
	m.call = id
	m.pinned, m.top = true, first
	m.rebuild()
	m.scrollTo(m.top)
}

func (m Model) isOpen(id string) bool { return m.open[id] != m.allOpen }

func (m Model) mouse(msg tea.MouseMsg) (Model, tea.Cmd) {
	at := msg.Mouse()
	left, right := m.paneWidths()
	overList := left > 0 && (right == 0 || at.X < left)
	switch ev := msg.(type) {
	case tea.MouseWheelMsg:
		cmd := m.wheel(ev.Button, overList)
		return m, cmd
	case tea.MouseClickMsg:
		// Each pane has its headings above its body.
		if line := at.Y - headerRows; ev.Button == tea.MouseLeft && line >= 0 && line < m.bodyHeight() {
			cmd := m.click(line, overList)
			return m, cmd
		}
	}
	return m, nil
}

// wheel moves the selection over the list, and scrolls over the thread.
func (m *Model) wheel(button tea.MouseButton, overList bool) tea.Cmd {
	delta := 0
	switch button {
	case tea.MouseWheelUp:
		delta = -1
	case tea.MouseWheelDown:
		delta = 1
	default:
		return nil
	}
	if overList {
		return m.move(delta)
	}
	m.scroll(delta * wheelLines)
	return nil
}

// click selects the row, or opens or closes the tool call, on a body line.
func (m *Model) click(line int, overList bool) tea.Cmd {
	m.focus(!overList)
	if overList {
		if rows := m.rows(); m.listTop+line < len(rows) {
			return m.choose(rows[m.listTop+line])
		}
		return nil
	}
	at := m.first() + line
	for i := range m.calls {
		if m.calls[i].line == at {
			m.toggle(m.calls[i].id)
			break
		}
	}
	return nil
}
