package threadview

import (
	"cmp"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	v1 "github.com/tmih06/nightshift/api/v1"
	ghcontext "github.com/tmih06/nightshift/internal/ghdash/tui/context"
	ghtheme "github.com/tmih06/nightshift/internal/ghdash/tui/theme"
)

const (
	// maxDetail bounds the lines an open tool call shows of its input and of
	// its output.
	maxDetail = 40
	indent    = "  "
	clock     = "15:04:05"
)

type styles struct {
	title, text, soft, faint, ok, warn, bad lipgloss.Style
	// lead, worker, and asks mark whose words a block holds.
	lead, worker, asks, rule lipgloss.Style
	// badge names a speaker, on the color of its block.
	badge lipgloss.Style
	// selected is the highlight's background, which each part of a highlighted
	// line takes for itself.
	selected lipgloss.Style
}

func newStyles(th ghtheme.Theme) styles {
	s := lipgloss.NewStyle()
	return styles{
		title:    s.Foreground(th.PrimaryText).Bold(true),
		text:     s.Foreground(th.PrimaryText),
		soft:     s.Foreground(th.SecondaryText),
		faint:    s.Foreground(th.FaintText),
		ok:       s.Foreground(th.SuccessText),
		warn:     s.Foreground(th.WarningText),
		bad:      s.Foreground(th.ErrorText),
		lead:     s.Foreground(ghcontext.InitStyles(th).Colors.MergedPR),
		worker:   s.Foreground(th.ContributorIconColor),
		asks:     s.Foreground(th.WarningText),
		badge:    s.Foreground(th.InvertedText).Bold(true),
		rule:     s.Foreground(th.PrimaryBorder),
		selected: s.Background(th.SelectedBackground),
	}
}

// clean makes a worker's words safe to draw: no escape sequences or control
// characters of theirs reach the terminal.
func clean(text string) string {
	text = ansi.Strip(strings.ReplaceAll(text, "\r\n", "\n"))
	text = strings.ReplaceAll(text, "\t", "    ")
	return strings.Map(printable, text)
}

// printable drops the characters that steer a terminal rather than show on it.
func printable(r rune) rune {
	switch {
	case r == '\n':
		return r
	case unicode.IsControl(r) || unicode.Is(unicode.Bidi_Control, r):
		return -1
	}
	return r
}

// oneLine is text as it fits on a line.
func oneLine(text string) string {
	return strings.Join(strings.Fields(clean(text)), " ")
}

// callLine is where a tool call is drawn.
type callLine struct {
	id   string
	line int
}

// usage adds up what a turn or a conversation used.
type usage struct {
	input, output, cached int64
	cost                  float64
}

func (u *usage) add(more *v1.ThreadUsage) {
	if more != nil {
		u.input += more.Input
		u.output += more.Output
		u.cached += more.CacheRead
		u.cost += more.CostUSD
	}
}

func (u usage) String() string {
	out := count(u.input) + " in · " + count(u.output) + " out"
	if u.cached > 0 {
		out += " · " + count(u.cached) + " cached"
	}
	if u.cost > 0 {
		out += fmt.Sprintf(" · $%.4f", u.cost)
	}
	return out
}

func count(n int64) string {
	switch {
	case n >= 1_000_000:
		return fmt.Sprintf("%.1fM", float64(n)/1_000_000)
	case n >= 10_000:
		return fmt.Sprintf("%.1fk", float64(n)/1000)
	}
	return strconv.FormatInt(n, 10)
}

// A block is a run of lines that belong together.
type block int

const (
	blockNone block = iota
	// blockHead is a turn's rule or a speaker's name, which nothing parts
	// from what follows it.
	blockHead
	blockText
	blockCall
)

// speaker is whose words the lines being drawn are.
type speaker struct {
	// id is the participant; empty while no one is speaking.
	id string
	// role is the badge, note what follows it.
	role, note string
	style      lipgloss.Style
}

// page is the thread being drawn.
type page struct {
	m     *Model
	width int
	lines []string
	calls []callLine
	last  block
	by    speaker
}

// bar is the edge down the side of what a speaker said.
func (p *page) bar() string {
	if p.by.id == "" {
		return ""
	}
	return p.by.style.Render("▌ ")
}

// start begins an item, a blank line below the one before. Tool calls stay
// together.
func (p *page) start(kind block) {
	together := kind == blockCall && p.last == blockCall
	if p.last != blockNone && p.last != blockHead && !together {
		p.lines = append(p.lines, strings.TrimRight(p.bar(), " "))
	}
	p.last = kind
}

// speak opens a block under the speaker's name, unless it is the one open.
func (p *page) speak(by speaker, at time.Time) {
	if by.id == p.by.id && by.role == p.by.role && by.note == p.by.note {
		return
	}
	p.hush()
	p.start(blockHead)
	p.by = by
	st := p.m.st
	head := st.badge.Background(by.style.GetForeground()).Render(" "+by.role+" ") + " " + by.style.Bold(true).Render(by.note)
	when := ""
	if !at.IsZero() {
		when = st.faint.Render(at.Local().Format(clock))
	}
	p.lines = append(p.lines, ansi.Truncate(spread(head, when, p.width, lipgloss.NewStyle()), p.width, "…"))
}

// hush ends the open block: what follows is no one's words.
func (p *page) hush() { p.by = speaker{} }

// add puts one line under the open block.
func (p *page) add(style lipgloss.Style, text string) {
	p.lines = append(p.lines, ansi.Truncate(p.bar()+style.Render(text), p.width, "…"))
}

// markdown adds text drawn as Markdown under the open block.
func (p *page) markdown(source string) {
	bar := p.bar()
	for _, line := range p.m.markup.lines(source, max(1, p.width-lipgloss.Width(bar))) {
		p.lines = append(p.lines, ansi.Truncate(bar+line, p.width, "…"))
	}
}

// hang adds styled text under prefix, wrapped to the width, with marker before
// its first line and room for it before the rest.
func (p *page) hang(prefix, marker, styled string) {
	room := max(1, p.width-lipgloss.Width(prefix)-lipgloss.Width(marker))
	// Most lines fit, and wrapping costs far more than measuring.
	if lipgloss.Width(styled) <= room {
		p.lines = append(p.lines, ansi.Truncate(prefix+marker+styled, p.width, "…"))
		return
	}
	blank := strings.Repeat(" ", lipgloss.Width(marker))
	for line := range strings.SplitSeq(lipgloss.Wrap(styled, room, " "), "\n") {
		p.lines = append(p.lines, ansi.Truncate(prefix+marker+line, p.width, "…"))
		marker = blank
	}
}

// detail adds at most maxDetail wrapped lines of text under an open tool call,
// with marker before the first.
func (p *page) detail(gutter, marker string, style lipgloss.Style, text string) {
	start := len(p.lines)
	blank := strings.Repeat(" ", lipgloss.Width(marker))
	for line := range strings.SplitSeq(strings.TrimRight(clean(text), "\n"), "\n") {
		p.hang(gutter, marker, style.Render(line))
		marker = blank
	}
	if over := len(p.lines) - start - maxDetail; over > 0 {
		p.lines = p.lines[:start+maxDetail]
		p.lines = append(p.lines, gutter+p.m.st.faint.Render(fmt.Sprintf("… %d more lines", over)))
	}
}

// rebuild draws the selected thread: the conversation of the selected worker,
// or, on a session's own row, what passed between its lead and the workers.
func (m *Model) rebuild() {
	_, width := m.paneWidths()
	if width == 0 {
		width = m.width // the list has the screen; the thread is drawn unseen
	}
	p := &page{m: m, width: max(1, width-1)}
	switch {
	case m.selected.parent == "" || m.thread.parent != m.selected.parent:
	case m.selected.worker == "":
		p.lead()
	default:
		p.worker(m.selected.worker)
	}
	m.lines, m.calls = p.lines, p.calls
}

// name is how the thread calls a participant.
func (m *Model) name(id string) string {
	p, ok := m.thread.participant(id)
	switch {
	case ok && p.Name != "":
		return oneLine(p.Name)
	case !ok && id == m.thread.parent:
		return "lead"
	}
	return oneLine(id)
}

// fromLead is the speaker of a message or answer.
func (p *page) fromLead(e *v1.ThreadEntry) speaker {
	note := "to " + p.m.name(e.To)
	if e.Kind == v1.EntryAnswer {
		note = "answers " + p.m.name(e.To)
	}
	return speaker{id: e.From, role: "LEAD", note: note, style: p.m.st.lead}
}

// fromWorker is the speaker of what a worker wrote and did; verb says what it
// is doing, where that is not plain from the thread.
func (p *page) fromWorker(id, verb string, style lipgloss.Style) speaker {
	note := p.m.name(id)
	if verb != "" {
		note += " " + verb
	}
	return speaker{id: id, role: "WORKER", note: note, style: style}
}

// said draws a message to or a question from a worker.
func (p *page) said(e *v1.ThreadEntry) {
	by := p.fromLead(e)
	if e.Kind == v1.EntryQuestion {
		by = p.fromWorker(e.From, "asks the lead", p.m.st.asks)
	}
	p.words(by, e)
}

// words draws an entry's text as part of a speaker's block.
func (p *page) words(by speaker, e *v1.ThreadEntry) {
	p.speak(by, e.At)
	p.start(blockText)
	p.markdown(e.Text)
	p.cut(p.bar(), e)
}

func (p *page) cut(prefix string, e *v1.ThreadEntry) {
	if e.Truncated {
		p.lines = append(p.lines, prefix+p.m.st.faint.Render("(cut short)"))
	}
}

// lead draws what passed between a lead and its workers: what it sent, what
// they asked, and the reply each turn of theirs ended with.
func (p *page) lead() {
	for _, e := range exchange(p.m.thread.entries) {
		if e.Kind == v1.EntryText {
			p.words(p.fromWorker(e.From, "replies", p.m.st.worker), e)
		} else {
			p.said(e)
		}
	}
}

// exchange is the entries a lead saw, in the order they happened. A worker's
// reply is the last text of a turn that ended without a question.
func exchange(entries []v1.ThreadEntry) []*v1.ThreadEntry {
	var out []*v1.ThreadEntry
	reply := map[string]*v1.ThreadEntry{}
	asked := map[string]bool{}
	for i := range entries {
		switch e := &entries[i]; e.Kind {
		case v1.EntryMessage, v1.EntryAnswer:
			out = append(out, e)
		case v1.EntryQuestion:
			out = append(out, e)
			delete(reply, e.Thread)
			asked[e.Thread] = true
		case v1.EntryText:
			// What follows a question in its turn is not a reply either.
			if !asked[e.Thread] {
				reply[e.Thread] = e
			}
		case v1.EntryTurnEnd:
			delete(asked, e.Thread)
			if last, ok := reply[e.Thread]; ok {
				out = append(out, last)
				delete(reply, e.Thread)
			}
		}
	}
	// Each worker's are in order already; time orders them against each other.
	slices.SortStableFunc(out, func(a, b *v1.ThreadEntry) int { return a.At.Compare(b.At) })
	return out
}

// toolCalls is what a worker's thread holds about its tool calls.
type toolCalls struct {
	// results are by call ID, and called says which of those have a call.
	results map[string]*v1.ThreadEntry
	called  map[string]bool
	// marked is the call that enter opens: the one picked, else the newest.
	marked string
}

func (p *page) toolCalls(id string) toolCalls {
	calls := toolCalls{results: map[string]*v1.ThreadEntry{}, called: map[string]bool{}}
	for i := range p.m.thread.entries {
		e := &p.m.thread.entries[i]
		if e.Thread != id {
			continue
		}
		switch e.Kind {
		case v1.EntryToolResult:
			calls.results[e.CallID] = e
		case v1.EntryToolCall, v1.EntryQuestion:
			calls.called[e.CallID] = true
		}
	}
	if p.m.inThread {
		calls.marked = p.marked(id, calls.called)
	}
	return calls
}

// marked is the call picked among those drawn for a worker, else the newest. A
// result whose call is missing is drawn as a call of its own.
func (p *page) marked(id string, called map[string]bool) string {
	picked, newest := "", ""
	for i := range p.m.thread.entries {
		e := &p.m.thread.entries[i]
		drawn := e.Kind == v1.EntryToolCall || (e.Kind == v1.EntryToolResult && !called[e.CallID])
		if e.Thread != id || !drawn {
			continue
		}
		newest = e.ID
		if e.ID == p.m.call {
			picked = e.ID
		}
	}
	return cmp.Or(picked, newest)
}

// openTurn is the turn being drawn, if one is, and what it has used.
type openTurn struct {
	n    int
	used usage
}

// worker draws one worker's conversation, turn by turn.
func (p *page) worker(id string) {
	calls := p.toolCalls(id)
	var turn openTurn
	for i := range p.m.thread.entries {
		if e := &p.m.thread.entries[i]; e.Thread == id {
			p.entry(e, calls, &turn)
		}
	}
	p.ending(id, turn.n, turn.used)
}

func (p *page) entry(e *v1.ThreadEntry, calls toolCalls, turn *openTurn) {
	switch e.Kind {
	case v1.EntryTurnStart:
		*turn = openTurn{n: e.Turn}
		p.turnRule(e.Turn)
	case v1.EntryMessage, v1.EntryAnswer, v1.EntryQuestion:
		p.said(e)
	case v1.EntryText:
		p.words(p.fromWorker(e.Thread, "", p.m.st.worker), e)
	case v1.EntryToolCall:
		p.speak(p.fromWorker(e.Thread, "", p.m.st.worker), e.At)
		p.call(e, calls.results[e.CallID], e.ID == calls.marked)
	case v1.EntryToolResult:
		// Drawn with its call; one without is shown by itself.
		if !calls.called[e.CallID] {
			p.speak(p.fromWorker(e.Thread, "", p.m.st.worker), e.At)
			p.call(e, e, e.ID == calls.marked)
		}
	case v1.EntryUsage:
		turn.used.add(e.Usage)
	case v1.EntryTurnEnd:
		p.hush()
		p.add(p.m.st.faint, fmt.Sprintf("└ turn %d done · %s", e.Turn, turn.used))
		p.last = blockText
		*turn = openTurn{}
	}
}

func (p *page) turnRule(turn int) {
	st := p.m.st
	p.hush()
	p.start(blockHead)
	label := fmt.Sprintf("turn %d", turn)
	rest := max(0, p.width-lipgloss.Width("── "+label+" "))
	p.lines = append(p.lines, ansi.Truncate(
		st.rule.Render("── ")+st.soft.Bold(true).Render(label)+st.rule.Render(" "+strings.Repeat("─", rest)), p.width, "…"))
}

// ending says how the worker stands after the last thing it committed.
func (p *page) ending(id string, open int, turn usage) {
	st := p.m.st
	worker, ok := p.m.thread.participant(id)
	if !ok {
		return
	}
	p.hush()
	p.start(blockText)
	if worker.Unavailable != "" {
		p.add(st.warn, "! "+oneLine(worker.Unavailable))
	}
	switch {
	case worker.State == v1.RunFailed:
		p.hang("", st.bad.Render("✗ "), st.bad.Render("failed: "+oneLine(worker.Error)))
	case worker.State == v1.RunDone:
		p.add(st.faint, "✓ finished")
	case open > 0 && !worker.Deleted:
		p.add(st.ok, fmt.Sprintf("● turn %d %s · %s", open, worker.State, turn))
	case worker.State == v1.RunWaiting && !worker.Deleted:
		p.add(st.faint, "○ waiting for a message")
	case !worker.Deleted:
		p.add(st.faint, "● "+worker.State)
	}
	if worker.Deleted {
		p.add(st.faint, "⊘ deleted · its volume is kept")
	}
}

// call draws a tool call, closed to one line or open with what went in and
// came out.
func (p *page) call(e, result *v1.ThreadEntry, marked bool) {
	p.start(blockCall)
	p.calls = append(p.calls, callLine{id: e.ID, line: len(p.lines)})
	p.lines = append(p.lines, p.callHead(e, result != nil, marked))
	if !p.m.isOpen(e.ID) {
		return
	}
	gutter := p.bar() + indent + p.m.st.rule.Render("│ ")
	for _, key := range inputKeys(e.Input) {
		p.argument(gutter, key, value(e.Input[key]))
	}
	if result == nil {
		return
	}
	p.lines = append(p.lines, gutter+p.m.st.faint.Bold(true).Render("output"))
	p.detail(gutter, "", p.m.st.soft, result.Output)
	p.cut(gutter, result)
}

// argument draws one argument of a call: beside its name, or, when it has lines
// of its own, indented under it.
func (p *page) argument(gutter, key, text string) {
	name := p.m.st.faint.Render(oneLine(key) + ": ")
	if !strings.Contains(strings.TrimRight(text, "\n"), "\n") {
		p.detail(gutter, name, p.m.st.soft, text)
		return
	}
	p.lines = append(p.lines, ansi.Truncate(gutter+name, p.width, "…"))
	p.detail(gutter+indent, "", p.m.st.soft, text)
}

// callHead is a call's one line; the marked one is highlighted across the pane.
func (p *page) callHead(e *v1.ThreadEntry, returned, marked bool) string {
	st := p.m.st
	paint := func(s lipgloss.Style) lipgloss.Style {
		if marked {
			return s.Background(st.selected.GetBackground())
		}
		return s
	}
	arrow := "▸ "
	if p.m.isOpen(e.ID) {
		arrow = "▾ "
	}
	state, mark := st.warn, "  …"
	if returned {
		state, mark = st.ok, "  ✓"
	}
	tool := oneLine(e.Tool)
	arguments := ""
	if summary := inputSummary(e.Input); summary != "" {
		arguments = "  " + summary
	}
	room := max(0, p.width-lipgloss.Width(p.bar()+arrow+tool)-lipgloss.Width(mark))
	line := p.bar() + paint(st.faint).Render(arrow) + paint(st.soft.Bold(true)).Render(tool) +
		paint(st.soft).Render(ansi.Truncate(arguments, room, "…")) + paint(state).Render(mark)
	if marked {
		return pad(line, p.width, paint(st.text))
	}
	return ansi.Truncate(line, p.width, "…")
}

// value is one argument of a tool call as text.
func value(v any) string {
	if text, ok := v.(string); ok {
		return text
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprint(v)
	}
	return string(raw)
}

// telling are the arguments that say most about a call, the most first.
func telling() []string { return []string{"command", "path", "file_path", "pattern", "query", "url"} }

// inputKeys are a call's arguments as they are listed: the telling ones, then
// the rest by name.
func inputKeys(input map[string]any) []string {
	keys := make([]string, 0, len(input))
	first := telling()
	for _, key := range first {
		if _, ok := input[key]; ok {
			keys = append(keys, key)
		}
	}
	for _, key := range slices.Sorted(maps.Keys(input)) {
		if !slices.Contains(first, key) {
			keys = append(keys, key)
		}
	}
	return keys
}

// inputSummary is the argument that says most about a call, on one line.
func inputSummary(input map[string]any) string {
	keys := inputKeys(input)
	switch {
	case len(keys) == 0:
		return ""
	case slices.Contains(telling(), keys[0]):
		return oneLine(value(input[keys[0]]))
	}
	return oneLine(keys[0] + ": " + value(input[keys[0]]))
}
