package acpworker

import (
	"bytes"
	"context"
	"encoding/json"
	"strconv"
	"sync"
	"time"
)

// message is one thing the lead said, from the control file.
type message struct {
	RequestID string
	Text      string
	Seq       int64
	// End is where the line ends in the control file.
	End int64
}

// inbox follows the control file: the lead's messages in order, and its stop.
// Lines already admitted, by the state's last seq and offset, are skipped.
type inbox struct {
	path    string
	prefix  string
	lastSeq int64
	lastEnd int64

	mu       sync.Mutex
	queue    []message
	stopped  bool
	wake     chan struct{}
	stopSeen chan struct{}
}

const inboxPoll = 250 * time.Millisecond

func newInbox(path, requestID string, st State) *inbox {
	return &inbox{
		path: path, prefix: requestID, lastSeq: st.LastSeq, lastEnd: st.LastOffset,
		wake: make(chan struct{}, 1), stopSeen: make(chan struct{}),
	}
}

// follow reads the file until the context ends. It owns the inbox's writes.
func (b *inbox) follow(ctx context.Context) {
	var offset int64
	tick := time.NewTicker(inboxPoll)
	defer tick.Stop()
	for {
		offset = b.readFrom(offset)
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// readFrom takes the whole lines after offset and returns where they end.
func (b *inbox) readFrom(offset int64) int64 {
	data, offset, err := readTail(b.path, offset, 4<<20)
	if err != nil {
		return offset
	}
	for len(data) > 0 {
		nl := bytes.IndexByte(data, '\n')
		if nl < 0 {
			break
		}
		b.take(bytes.TrimSpace(data[:nl]), offset, offset+int64(nl)+1)
		offset += int64(nl) + 1
		data = data[nl+1:]
	}
	return offset
}

func (b *inbox) take(line []byte, start, end int64) {
	if len(line) == 0 {
		return
	}
	var wire struct {
		Seq     int64  `json:"seq"`
		Text    string `json:"text"`
		Content string `json:"content"`
		Stop    bool   `json:"stop"`
	}
	if json.Unmarshal(line, &wire) != nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if wire.Stop {
		if !b.stopped {
			b.stopped = true
			close(b.stopSeen)
		}
		b.signal()
		return
	}
	text := wire.Text
	if text == "" {
		text = wire.Content
	}
	id := b.prefix + "/offset-" + strconv.FormatInt(start, 10)
	switch {
	case wire.Seq > 0:
		if wire.Seq <= b.lastSeq {
			return
		}
		b.lastSeq = wire.Seq
		id = b.prefix + "/" + strconv.FormatInt(wire.Seq, 10)
	case end <= b.lastEnd:
		return
	default:
		b.lastEnd = end
	}
	b.queue = append(b.queue, message{RequestID: id, Text: text, Seq: wire.Seq, End: end})
	b.signal()
}

func (b *inbox) signal() {
	select {
	case b.wake <- struct{}{}:
	default:
	}
}

// next waits for the lead's next message. It reports false once the lead has
// said stop, or the context ends.
func (b *inbox) next(ctx context.Context) (message, bool) {
	for {
		b.mu.Lock()
		if b.stopped {
			b.mu.Unlock()
			return message{}, false
		}
		if len(b.queue) > 0 {
			m := b.queue[0]
			b.queue = b.queue[1:]
			b.mu.Unlock()
			return m, true
		}
		b.mu.Unlock()
		select {
		case <-ctx.Done():
			return message{}, false
		case <-b.wake:
		}
	}
}
