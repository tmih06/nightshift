package v1

import "time"

// ThreadVersion is the version of the session thread document. New fields and
// new entry kinds keep it; a reader ignores what it does not know.
const ThreadVersion = 1

// MaxThreadEvents is the most worker events one thread page is built from.
const MaxThreadEvents = 200

// Participant roles.
const (
	RoleLead   = "lead"
	RoleWorker = "worker"
)

// Thread entry kinds.
const (
	// EntryMessage is a message to a worker: its task or a follow-up.
	EntryMessage = "message"
	// EntryAnswer is a message that answers the worker's question.
	EntryAnswer = "answer"
	// EntryQuestion is a worker asking its lead.
	EntryQuestion = "question"
	// EntryText is what a worker wrote.
	EntryText = "text"
	// EntryToolCall and EntryToolResult share a CallID.
	EntryToolCall   = "tool_call"
	EntryToolResult = "tool_result"
	// EntryTurnStart and EntryTurnEnd bound one turn of a worker.
	EntryTurnStart = "turn_start"
	EntryTurnEnd   = "turn_end"
	// EntryUsage is what one model response cost.
	EntryUsage = "usage"
)

// SessionThread is one page of a session tree: a lead and the workers under
// it, with what passed between them. Participants describe the whole session as
// it stands; Entries are those after the cursor the page was asked from, each
// worker's in the order it committed them.
type SessionThread struct {
	Version      int                 `json:"version"`
	Parent       string              `json:"parent"`
	Participants []ThreadParticipant `json:"participants"`
	Entries      []ThreadEntry       `json:"entries"`
	// Next is the cursor after these entries; pass it as after.
	Next string `json:"next"`
	// Truncated says more entries wait after Next now.
	Truncated bool `json:"truncated"`
}

// ThreadParticipant is one party of a session. Entries name participants by ID:
// a worker's run ID, or the lead's own ID (the session's parent).
type ThreadParticipant struct {
	ID   string `json:"id"`
	Role string `json:"role"`
	// Name is the handle the lead gave the worker.
	Name string `json:"name,omitempty"`
	// Parent is the ID of the participant that leads this one; empty for the
	// root.
	Parent string `json:"parent,omitempty"`
	// State is the worker's run state.
	State string `json:"state,omitempty"`
	Pool  string `json:"pool,omitempty"`
	Model string `json:"model,omitempty"`
	// Deleted marks a worker whose run was deleted and whose volume was kept.
	Deleted bool `json:"deleted,omitempty"`
	// Error says why the run failed.
	Error string `json:"error,omitempty"`
	// Unavailable says why this worker's entries could not be read now.
	Unavailable string `json:"unavailable,omitempty"`
	// CreatedAt is when the worker was made. A reader that holds entries of a
	// worker whose CreatedAt changed, or that is no longer listed, drops them:
	// a new worker of the name uses the same entry IDs, from the start.
	CreatedAt time.Time `json:"createdAt,omitzero"`
}

// ThreadEntry is one thing said or done. Thread is the worker whose
// conversation it belongs to, so a lead's messages to two workers stay apart.
type ThreadEntry struct {
	// ID is unique in the session and the same however the thread is paged.
	// See ThreadParticipant.CreatedAt for a name used again.
	ID     string `json:"id"`
	Thread string `json:"thread"`
	From   string `json:"from"`
	To     string `json:"to,omitempty"`
	Kind   string `json:"kind"`
	// Turn counts the worker's turns from 1.
	Turn int       `json:"turn,omitempty"`
	At   time.Time `json:"at,omitzero"`
	// Text is the words of a message, answer, question, or text entry.
	Text   string         `json:"text,omitempty"`
	CallID string         `json:"callId,omitempty"`
	Tool   string         `json:"tool,omitempty"`
	Input  map[string]any `json:"input,omitempty"`
	// Output is the text of a tool result.
	Output string       `json:"output,omitempty"`
	Usage  *ThreadUsage `json:"usage,omitempty"`
	// Truncated marks content cut to fit.
	Truncated bool `json:"truncated,omitempty"`
}

// ThreadUsage is what one model response used.
type ThreadUsage struct {
	Provider string `json:"provider,omitempty"`
	Model    string `json:"model,omitempty"`
	// Input, Output, CacheRead, and CacheWrite count the response's tokens, as
	// ModelUsage does.
	Input      int64   `json:"input"`
	Output     int64   `json:"output"`
	CacheRead  int64   `json:"cacheRead"`
	CacheWrite int64   `json:"cacheWrite"`
	CostUSD    float64 `json:"costUsd"`
}

// Session is one parent that has workers.
type Session struct {
	Parent  string `json:"parent"`
	Workers int    `json:"workers"`
	// Active counts the workers whose runs have not ended.
	Active    int       `json:"active"`
	CreatedAt time.Time `json:"createdAt,omitzero"`
}

// Sessions lists the sessions, newest first.
type Sessions struct {
	Sessions []Session `json:"sessions"`
}
