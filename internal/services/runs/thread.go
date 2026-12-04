package runs

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"charm.land/log/v2"

	v1 "github.com/tmih06/nightshift/api/v1"
	"github.com/tmih06/nightshift/internal/services/checkout"
)

// askTool is the worker tool whose call ends a turn with a question.
const askTool = "ask_lead"

// maxCursor bounds a thread cursor, which holds a few words for each worker.
const maxCursor = 64 << 10

// Where a worker's turn stands between two thread pages.
const (
	turnIdle = iota
	turnOpen
	// turnFailed: a response ended in an error, which a retry may follow.
	turnFailed
)

// threadCursor is how far a reader has got with one worker, and what the
// entries after that point depend on. The zero value is the start.
type threadCursor struct {
	// UID tells a worker apart from a later one of the same name.
	UID    string `json:"u,omitempty"`
	Offset int64  `json:"o,omitempty"`
	Turn   int    `json:"t,omitempty"`
	Phase  int    `json:"p,omitempty"`
	// Asked: the turn ended with a question, which the next message answers.
	Asked bool `json:"a,omitempty"`
	// Ask is the call ID of a question whose result is still to come.
	Ask string `json:"c,omitempty"`
}

func decodeCursor(cursor string) (map[string]threadCursor, error) {
	at := map[string]threadCursor{}
	if cursor == "" {
		return at, nil
	}
	invalid := &checkout.InvalidError{Reason: "after is not a thread cursor"}
	if len(cursor) > maxCursor {
		return nil, invalid
	}
	raw, err := base64.RawURLEncoding.DecodeString(cursor)
	if err != nil || json.Unmarshal(raw, &at) != nil || at == nil {
		return nil, invalid
	}
	for _, c := range at {
		if c.Offset < 0 || c.Offset > v1.MaxLinkOffset || c.Turn < 0 {
			return nil, invalid
		}
	}
	return at, nil
}

// encodeCursor is the same for the same positions: JSON orders a map's keys.
func encodeCursor(at map[string]threadCursor) (string, error) {
	raw, err := json.Marshal(at)
	if err != nil {
		return "", fmt.Errorf("encode the thread cursor: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(raw), nil
}

// sessionWorkers is every run, live or kept, grouped by the parent that leads
// it. Each group is in the order the workers were made.
func (m *Manager) sessionWorkers(ctx context.Context) (map[string][]transcriptSubject, error) {
	if m.legacy {
		if err := m.loadLegacy(); err != nil {
			return nil, err
		}
	}
	live, err := m.lookAtWorkers(ctx)
	if err != nil {
		return nil, err
	}
	kept, err := m.keptWorkers()
	if err != nil {
		return nil, err
	}
	out := map[string][]transcriptSubject{}
	add := func(s transcriptSubject) {
		if s.run.Parent != "" {
			out[s.run.Parent] = append(out[s.run.Parent], s)
		}
	}
	for id := range live {
		add(workerSubject(live[id]))
	}
	for id := range kept {
		// While a delete is under way a run is both; the Worker says more.
		if _, ok := live[id]; !ok {
			add(kept[id].subject())
		}
	}
	for _, workers := range out {
		slices.SortFunc(workers, func(a, b transcriptSubject) int {
			return cmp.Or(a.run.CreatedAt.Compare(b.run.CreatedAt), cmp.Compare(a.run.ID, b.run.ID))
		})
	}
	return out, nil
}

// Sessions lists the parents that have workers, newest first.
func (m *Manager) Sessions(ctx context.Context) ([]v1.Session, error) {
	groups, err := m.sessionWorkers(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]v1.Session, 0, len(groups))
	for parent, workers := range groups {
		s := v1.Session{Parent: parent, Workers: len(workers), CreatedAt: workers[0].run.CreatedAt}
		for i := range workers {
			if !workers[i].deleted && !workers[i].run.Finished() {
				s.Active++
			}
		}
		out = append(out, s)
	}
	slices.SortFunc(out, func(a, b v1.Session) int {
		return cmp.Or(b.CreatedAt.Compare(a.CreatedAt), cmp.Compare(a.Parent, b.Parent))
	})
	return out, nil
}

// Thread is one page of a session's thread: who takes part, and what each
// worker committed after the cursor. A parent that leads no worker has a thread
// of the lead alone.
func (m *Manager) Thread(ctx context.Context, parent, after string) (v1.SessionThread, error) {
	at, err := decodeCursor(after)
	if err != nil {
		return v1.SessionThread{}, err
	}
	groups, err := m.sessionWorkers(ctx)
	if err != nil {
		return v1.SessionThread{}, err
	}
	thread := v1.SessionThread{
		Version:      v1.ThreadVersion,
		Parent:       parent,
		Participants: []v1.ThreadParticipant{{ID: parent, Role: v1.RoleLead}},
		Entries:      []v1.ThreadEntry{},
	}
	next := map[string]threadCursor{}
	budget := v1.MaxThreadEvents
	workers := groups[parent]
	for i := range workers {
		s := &workers[i]
		c := at[s.run.ID]
		if c.UID != shortUID(s.uid) {
			c = threadCursor{UID: shortUID(s.uid)}
		}
		took, err := m.addWorker(ctx, &thread, s, &c, budget)
		if err != nil {
			return v1.SessionThread{}, err
		}
		budget -= took
		if c != (threadCursor{UID: shortUID(s.uid)}) {
			next[s.run.ID] = c
		}
	}
	if thread.Next, err = encodeCursor(next); err != nil {
		return v1.SessionThread{}, err
	}
	return thread, nil
}

// addWorker adds a worker to the thread: who it is and, while the page has room
// for budget events, what it committed after c, which it moves along. It returns
// how many events it took.
func (m *Manager) addWorker(ctx context.Context, thread *v1.SessionThread, s *transcriptSubject, c *threadCursor, budget int) (int, error) {
	p := participant(s)
	var events []v1.WorkerEvent
	if budget <= 0 {
		thread.Truncated = true
	} else {
		page, err := m.transcriptPage(ctx, *s, c.Offset, min(budget, v1.MaxTranscriptEvents))
		switch {
		case err != nil && ctx.Err() != nil:
			return 0, fmt.Errorf("read the thread of %s: %w", thread.Parent, ctx.Err())
		case err != nil:
			// One unreadable volume does not hide the other workers.
			log.Warn("could not read a worker's transcript", "run", s.run.ID, "err", err)
			p.Unavailable = "its transcript cannot be read right now"
		default:
			events = page.Events
			thread.Truncated = thread.Truncated || page.Truncated
		}
	}
	for i := range events {
		thread.Entries = appendEntries(thread.Entries, c, s.run.ID, thread.Parent, events[i])
	}
	thread.Participants = append(thread.Participants, p)
	return len(events), nil
}

func shortUID(uid string) string { return uid[:min(len(uid), 8)] }

func participant(s *transcriptSubject) v1.ThreadParticipant {
	r := &s.run
	return v1.ThreadParticipant{
		ID: r.ID, Role: v1.RoleWorker, Name: r.Name, Parent: r.Parent,
		State: r.State, Pool: r.Pool, Model: r.Model,
		Deleted: s.deleted, Error: r.Error, CreatedAt: r.CreatedAt,
	}
}

// appendEntries turns one committed event of a worker into thread entries,
// moving c past it. It depends on nothing but its arguments, so a thread reads
// the same however it is paged.
func appendEntries(entries []v1.ThreadEntry, c *threadCursor, worker, lead string, e v1.WorkerEvent) []v1.ThreadEntry {
	c.Offset = e.Offset
	w := &entryWriter{entries: entries, c: c, worker: worker, lead: lead, event: &e}
	switch e.Type {
	case "input":
		w.input()
	case "text":
		w.text()
	case "tool_call":
		w.toolCall()
	case "tool_result":
		w.toolResult()
	case "usage":
		w.usage()
	} // any other kind is one this server does not know
	return w.entries
}

// entryWriter writes the entries of one event.
type entryWriter struct {
	entries      []v1.ThreadEntry
	c            *threadCursor
	worker, lead string
	event        *v1.WorkerEvent
}

// entry is a new entry of the event, from the worker. suffix tells apart the
// entries one event makes.
func (w *entryWriter) entry(kind, suffix string) v1.ThreadEntry {
	var at time.Time
	if w.event.At > 0 {
		at = time.UnixMilli(w.event.At).UTC()
	}
	id := w.worker + "@" + strconv.FormatInt(w.event.Offset, 10) + suffix
	return v1.ThreadEntry{ID: id, Thread: w.worker, From: w.worker, Kind: kind, Turn: w.c.Turn, At: at}
}

func (w *entryWriter) add(entry v1.ThreadEntry) { w.entries = append(w.entries, entry) }

// input is a message from the lead, which may open a turn.
func (w *entryWriter) input() {
	c := w.c
	// A turn whose response failed ends when the next message arrives.
	if c.Phase == turnFailed {
		w.add(w.entry(v1.EntryTurnEnd, "/failed"))
		c.Phase = turnIdle
	}
	// Turns count the messages, as Run.turn does.
	c.Turn++
	if c.Phase == turnIdle {
		w.add(w.entry(v1.EntryTurnStart, "/start"))
		c.Phase = turnOpen
	}
	message := w.entry(v1.EntryMessage, "")
	if c.Asked {
		message.Kind = v1.EntryAnswer
	}
	c.Asked, c.Ask = false, ""
	message.From, message.To, message.Text, message.Truncated = w.lead, w.worker, w.event.Content, w.event.Truncated
	w.add(message)
}

func (w *entryWriter) text() {
	w.c.Phase, w.c.Asked = turnOpen, false
	text := w.entry(v1.EntryText, "")
	text.Text, text.Truncated = w.event.Content, w.event.Truncated
	w.add(text)
}

func (w *entryWriter) toolCall() {
	e := w.event
	w.c.Phase, w.c.Asked = turnOpen, false
	if question, ok := e.Input["question"].(string); ok && e.Tool == askTool && strings.TrimSpace(question) != "" {
		w.c.Ask = e.CallID
		asked := w.entry(v1.EntryQuestion, "")
		asked.To, asked.Text, asked.CallID, asked.Tool = w.lead, question, e.CallID, e.Tool
		w.add(asked)
		return
	}
	call := w.entry(v1.EntryToolCall, "")
	call.CallID, call.Tool, call.Input, call.Truncated = e.CallID, e.Tool, e.Input, e.Truncated
	w.add(call)
}

// toolResult ends the turn when it is the result of the worker's question.
func (w *entryWriter) toolResult() {
	e := w.event
	w.c.Phase = turnOpen
	result := w.entry(v1.EntryToolResult, "")
	result.CallID, result.Tool, result.Output, result.Truncated = e.CallID, e.Tool, outputText(e.Output), e.Truncated
	w.add(result)
	if w.c.Ask != "" && e.CallID == w.c.Ask {
		w.c.Ask, w.c.Asked, w.c.Phase = "", true, turnIdle
		w.add(w.entry(v1.EntryTurnEnd, "/end"))
	}
}

// usage closes a response, and the turn with it when the response ended it.
func (w *entryWriter) usage() {
	used := w.entry(v1.EntryUsage, "")
	used.Usage = threadUsage(w.event.Usage)
	w.add(used)
	switch w.event.StopReason {
	case "stop", "length":
		w.c.Phase = turnIdle
		w.add(w.entry(v1.EntryTurnEnd, "/end"))
	case "error", "aborted":
		w.c.Phase = turnFailed
	}
}

func threadUsage(reported map[string]any) *v1.ThreadUsage {
	var wire struct {
		Provider         string  `json:"provider"`
		Model            string  `json:"model"`
		InputTokens      int64   `json:"input_tokens"`
		OutputTokens     int64   `json:"output_tokens"`
		CacheReadTokens  int64   `json:"cache_read_tokens"`
		CacheWriteTokens int64   `json:"cache_write_tokens"`
		CostUSD          float64 `json:"cost_usd"`
	}
	raw, err := json.Marshal(reported)
	if err == nil {
		err = json.Unmarshal(raw, &wire)
	}
	if err != nil {
		log.Debug("a worker reported usage that cannot be read", "err", err)
	}
	return &v1.ThreadUsage{
		Provider: wire.Provider, Model: wire.Model,
		Input: wire.InputTokens, Output: wire.OutputTokens,
		CacheRead: wire.CacheReadTokens, CacheWrite: wire.CacheWriteTokens,
		CostUSD: wire.CostUSD,
	}
}

// outputText is the text of a tool result, which the events file holds as the
// JSON of its content blocks. A result that was cut short is no longer valid
// JSON; what remains of its first block is shown. Anything else is left as is.
func outputText(output string) string {
	if text, ok := blockText(output); ok {
		return text
	}
	cut, wasCut := strings.CutSuffix(output, eventsCutNote)
	if !wasCut {
		return output
	}
	// The cut may fall inside an escape, which is at most six bytes.
	for drop := 0; drop <= 6 && drop < len(cut); drop++ {
		if text, ok := blockText(cut[:len(cut)-drop] + `"}]`); ok {
			return text + eventsCutNote
		}
	}
	return output
}

func blockText(output string) (string, bool) {
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if !strings.HasPrefix(output, "[") || json.Unmarshal([]byte(output), &blocks) != nil {
		return "", false
	}
	var text strings.Builder
	for i, block := range blocks {
		if i > 0 {
			text.WriteByte('\n')
		}
		if block.Type != "text" && block.Type != "" {
			text.WriteString("[" + block.Type + "]")
			continue
		}
		text.WriteString(block.Text)
	}
	return text.String(), true
}
