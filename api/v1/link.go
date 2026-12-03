package v1

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
)

const (
	// MaxLinkEvents is the most events one link request carries.
	MaxLinkEvents = 256
	// MaxLinkOffset bounds an event offset and an inbox seq.
	MaxLinkOffset = int64(1 << 62)
)

// WorkerEvent is one event a worker committed. Offset is where its line ends in
// the worker's events file, so offsets grow in commit order.
type WorkerEvent struct {
	Offset  int64          `json:"offset"`
	ID      string         `json:"id,omitempty"`
	Type    string         `json:"type,omitempty"`
	CallID  string         `json:"call_id,omitempty"`
	Tool    string         `json:"tool,omitempty"`
	Content string         `json:"content,omitempty"`
	Input   map[string]any `json:"input,omitempty"`
	Output  string         `json:"output,omitempty"`
	Usage   map[string]any `json:"usage,omitempty"`
	// RequestID is on input events: the submission that carried the message,
	// ending in "/<seq>" for an inbox message.
	RequestID string `json:"request_id,omitempty"`
	// StopReason is on usage events: "stop" and "length" end a turn.
	StopReason string `json:"stop_reason,omitempty"`
	// At is when the worker committed the message, in Unix milliseconds.
	At int64 `json:"at,omitempty"`
	// Truncated marks an event whose text, input, or output was cut to fit.
	Truncated bool `json:"truncated,omitempty"`
}

// LinkRequest carries a worker's durable state and events to Nightshift. After
// is the highest inbox seq the worker applied, unrelated to event offsets.
type LinkRequest struct {
	After int64 `json:"after"`
	// From is the events-file byte where the first of Events starts. An older
	// worker sends none.
	From   *int64         `json:"from,omitempty"`
	Events []WorkerEvent  `json:"events"`
	Status map[string]any `json:"status"`
}

// LinkMessage is one inbox message returned to the worker link.
type LinkMessage struct {
	Seq  int64  `json:"seq"`
	ID   string `json:"id,omitempty"`
	Text string `json:"text"`
}

// LinkResponse acknowledges events and delivers new inbox messages.
type LinkResponse struct {
	AckedOffset int64         `json:"ackedOffset"`
	Messages    []LinkMessage `json:"messages"`
	Stop        bool          `json:"stop"`
}

// Problem is why the link request cannot be accepted.
func (r LinkRequest) Problem() string {
	if r.After < 0 || r.After > MaxLinkOffset {
		return "after is not a valid inbox seq"
	}
	if len(r.Events) > MaxLinkEvents {
		return "events must contain at most 256 records"
	}
	var last int64
	for i := range r.Events {
		if offset := r.Events[i].Offset; offset <= last || offset > MaxLinkOffset {
			return "events must have strictly increasing positive offsets"
		}
		last = r.Events[i].Offset
	}
	if r.From != nil && (*r.From < 0 || (len(r.Events) > 0 && *r.From >= r.Events[0].Offset)) {
		return "from must lie before the first event"
	}
	if r.Status == nil {
		return "status is required"
	}
	return ""
}

// LinkPlaceholder is what worker's sandbox sends as its bearer token, and what
// the egress proxy swaps for token. It cannot be guessed from the worker's name,
// so one sandbox cannot speak for another, and it does not reveal the token.
func LinkPlaceholder(worker, token string) string {
	mac := hmac.New(sha256.New, []byte(token))
	// Writing to a hash never fails.
	_, _ = mac.Write([]byte("nightshift-link:" + worker))
	return "nightshift:secret:WORKER_LINK_" + hex.EncodeToString(mac.Sum(nil))
}
