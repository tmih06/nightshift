package runs

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"charm.land/log/v2"

	v1 "github.com/tmih06/nightshift/api/v1"
	"github.com/tmih06/nightshift/internal/services/checkout"
	"github.com/tmih06/nightshift/internal/services/cluster"
)

// A resident worker's events file, on its volume, is the one record of its
// conversation. What a replica holds of it is a cache: any page the cache
// cannot answer is read from the volume, so every replica answers alike.
const (
	// eventsText is where the link and these reads cut a long field, alike.
	eventsText    = 16 << 10
	eventsCutNote = " [truncated]"

	// volumeChunk is what one read of a volume takes, and volumeLine the
	// longest event line it will go back for.
	volumeChunk = 1 << 20
	volumeLine  = 16 << 20

	// logBytes and cachedLogs bound the cache.
	logBytes   = 4 << 20
	cachedLogs = 16

	// A volume read that reached the end of the file is not repeated sooner
	// than these.
	liveReread     = time.Second
	finishedReread = 10 * time.Second
)

// transcriptSubject is a run as a transcript read sees it, whether its Worker
// still exists or only its kept volume does.
type transcriptSubject struct {
	run      v1.Run
	uid      string
	sandbox  string
	resident bool
	// deleted: the Worker is gone and the volume was kept. ranInSandbox says
	// whether it had had a sandbox by then.
	deleted      bool
	ranInSandbox bool
	// live: a fresh link reports events up to horizon.
	live    bool
	horizon int64
}

func workerSubject(w cluster.Worker) transcriptSubject {
	return transcriptSubject{
		run:      workerToRun(w),
		uid:      w.Metadata.UID,
		sandbox:  w.Status.Sandbox,
		resident: w.Spec.Resident,
		live:     linkFresh(w) && !isFinishedState(w.Status.State),
		horizon:  w.Status.EventsOffset,
	}
}

// keptWorker is the tombstone on a kept volume: the run as it was when it was
// deleted.
type keptWorker struct {
	Run v1.Run `json:"run"`
	UID string `json:"uid,omitempty"`
	// HadSandbox outlives Run.Sandbox, which a tombstone does not name.
	HadSandbox bool `json:"hadSandbox,omitempty"`
}

func newKeptWorker(w cluster.Worker) keptWorker {
	run := workerToRun(w)
	// The tombstone is an annotation, which has little room.
	run.Output, run.Report, run.Progress, run.DiffStat, run.Question = "", "", nil, "", ""
	run.Sandbox, run.Node = "", ""
	return keptWorker{Run: run, UID: w.Metadata.UID, HadSandbox: w.Status.Sandbox != ""}
}

func (k keptWorker) subject() transcriptSubject {
	return transcriptSubject{
		run: k.Run, uid: k.UID, resident: k.Run.Resident,
		deleted: true, ranInSandbox: k.HadSandbox,
	}
}

func parseKeptWorker(id string, raw []byte) (keptWorker, error) {
	var kept keptWorker
	if err := json.Unmarshal(raw, &kept); err != nil {
		return keptWorker{}, fmt.Errorf("read the tombstone of %s: %w", id, err)
	}
	if kept.Run.ID != id {
		return keptWorker{}, fmt.Errorf("the tombstone on %s names run %q", id, kept.Run.ID)
	}
	return kept, nil
}

// keptLooks shares one list of the kept volumes between requests.
type keptLooks struct {
	mu      sync.Mutex
	at      time.Time
	err     error
	workers map[string]keptWorker
}

// forget makes the next look read the cluster again.
func (k *keptLooks) forget() {
	k.mu.Lock()
	k.at = time.Time{}
	k.mu.Unlock()
}

// keptWorkers is every kept run, as of the last linkLookEvery at most.
func (m *Manager) keptWorkers() (map[string]keptWorker, error) {
	if m.ops.KeptVolumes == nil {
		return nil, nil
	}
	m.kept.mu.Lock()
	defer m.kept.mu.Unlock()
	if time.Since(m.kept.at) < linkLookEvery {
		return m.kept.workers, m.kept.err
	}
	records, err := m.ops.KeptVolumes()
	m.kept.at, m.kept.err = time.Now(), nil
	if err != nil {
		m.kept.err = fmt.Errorf("list the kept volumes: %w", err)
		return nil, m.kept.err
	}
	workers := make(map[string]keptWorker, len(records))
	for id, raw := range records {
		kept, err := parseKeptWorker(id, raw)
		if err != nil {
			log.Warn("ignoring a kept volume", "volume", id, "err", err)
			continue
		}
		workers[id] = kept
	}
	m.kept.workers = workers
	return workers, nil
}

// subjectOf finds the run named id, live or kept.
func (m *Manager) subjectOf(ctx context.Context, id string) (transcriptSubject, error) {
	w, err := m.lookAtWorker(ctx, id)
	if err == nil {
		return workerSubject(w), nil
	}
	if !cluster.IsNotFound(err) {
		return transcriptSubject{}, err
	}
	kept, err := m.keptWorkers()
	if err != nil {
		return transcriptSubject{}, err
	}
	if k, ok := kept[id]; ok {
		return k.subject(), nil
	}
	return transcriptSubject{}, checkout.ErrNoRun
}

// Transcript is one page of the events a run's worker committed, after the byte
// offset after. A run that is not resident has none.
func (m *Manager) Transcript(ctx context.Context, id string, query v1.TranscriptQuery) (v1.RunTranscript, error) {
	if query.After < 0 || query.After > v1.MaxLinkOffset {
		return v1.RunTranscript{}, &checkout.InvalidError{Reason: "after is not an event offset"}
	}
	if m.legacy {
		if err := m.loadLegacy(); err != nil {
			return v1.RunTranscript{}, err
		}
	}
	subject, err := m.subjectOf(ctx, id)
	if err != nil {
		return v1.RunTranscript{}, err
	}
	if query.Parent != "" && query.Parent != subject.run.Parent {
		return v1.RunTranscript{}, checkout.ErrNoRun
	}
	return m.transcriptPage(ctx, subject, query.After, query.Limit)
}

func (m *Manager) transcriptPage(ctx context.Context, s transcriptSubject, after int64, limit int) (v1.RunTranscript, error) {
	if !s.resident {
		return v1.RunTranscript{Events: []v1.WorkerEvent{}, Next: after}, nil
	}
	if limit <= 0 || limit > v1.MaxTranscriptEvents {
		limit = v1.MaxTranscriptEvents
	}
	l := m.transcripts.log(s.run.ID, s.uid)
	// One reader fills the log at a time; those behind it find it filled.
	select {
	case l.reading <- struct{}{}:
	case <-ctx.Done():
		return v1.RunTranscript{}, fmt.Errorf("wait to read the transcript of %s: %w", s.run.ID, ctx.Err())
	}
	defer func() { <-l.reading }()
	atEnd := false
	for {
		cached := l.answer(after, limit, s, atEnd)
		if cached.ready {
			return cached.page, nil
		}
		if err := sleep(ctx, cached.wait); err != nil {
			return v1.RunTranscript{}, fmt.Errorf("wait to read the transcript of %s: %w", s.run.ID, err)
		}
		events, end, err := m.readEvents(ctx, s, cached.high)
		if err != nil {
			return v1.RunTranscript{}, fmt.Errorf("read the transcript of %s: %w", s.run.ID, err)
		}
		l.read(cached.high, events, end, s)
		atEnd = end
	}
}

func sleep(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("stopped waiting: %w", ctx.Err())
	}
}

// transcriptStore is the cache of events files, by run.
type transcriptStore struct {
	mu   sync.Mutex
	logs map[string]*transcriptLog
}

// transcriptLog holds the events of one run whose offsets lie in (base, high],
// all of them.
type transcriptLog struct {
	uid string
	// reading is held by the one request filling the log from the volume.
	reading chan struct{}

	mu         sync.Mutex
	used       time.Time
	base, high int64
	events     []cachedEvent
	size       int
	// endAt is when a volume read last reached the end of the file, and endFor
	// the run state it was read in.
	endAt  time.Time
	endFor string
}

type cachedEvent struct {
	event v1.WorkerEvent
	size  int
}

// log is the cache of a run, made when there is none or when it was of an
// earlier Worker of the same name.
func (s *transcriptStore) log(id, uid string) *transcriptLog {
	s.mu.Lock()
	defer s.mu.Unlock()
	l := s.logs[id]
	if l == nil || l.uid != uid {
		l = &transcriptLog{uid: uid, reading: make(chan struct{}, 1)}
		if s.logs == nil {
			s.logs = map[string]*transcriptLog{}
		}
		s.logs[id] = l
		s.evict(id)
	}
	l.mu.Lock()
	l.used = time.Now()
	l.mu.Unlock()
	return l
}

// evict drops the least recently used logs past the bound, keeping keep. The
// caller holds s.mu.
func (s *transcriptStore) evict(keep string) {
	for len(s.logs) > cachedLogs {
		oldest, at := "", time.Now().Add(time.Hour)
		for id, l := range s.logs {
			l.mu.Lock()
			used := l.used
			l.mu.Unlock()
			if id != keep && used.Before(at) {
				oldest, at = id, used
			}
		}
		delete(s.logs, oldest)
	}
}

func (s *transcriptStore) forget(id string) {
	s.mu.Lock()
	delete(s.logs, id)
	s.mu.Unlock()
}

// feed adds what a link uploaded, which starts at the byte from, to a log
// somebody has read. Events that do not follow on from what the log holds are
// left to the next volume read.
func (s *transcriptStore) feed(id, uid string, from *int64, events []v1.WorkerEvent) {
	if from == nil || len(events) == 0 {
		return
	}
	s.mu.Lock()
	l := s.logs[id]
	s.mu.Unlock()
	if l == nil || l.uid != uid {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if *from < l.base || *from > l.high {
		return
	}
	for i := range events {
		l.add(canonicalEvent(events[i]))
	}
	// Nobody need be reading, so the bound is enforced here too. A reader whose
	// cursor falls behind base reads the volume.
	l.dropOldest(l.high)
}

// add appends an event newer than all the log holds. The caller holds l.mu.
func (l *transcriptLog) add(event v1.WorkerEvent) {
	if event.Offset <= l.high {
		return
	}
	raw, err := json.Marshal(event)
	if err != nil {
		log.Warn("dropping an event that cannot be encoded", "offset", event.Offset, "err", err)
		return
	}
	l.events = append(l.events, cachedEvent{event: event, size: len(raw)})
	l.size += len(raw)
	l.high = event.Offset
}

// trim drops the oldest events past the size bound. Those after keep stay for
// the reader that just asked for them.
func (l *transcriptLog) trim(keep int64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.dropOldest(keep)
}

// dropOldest is trim for a caller that holds l.mu.
func (l *transcriptLog) dropOldest(keep int64) {
	drop := 0
	for l.size > logBytes && drop < len(l.events) && l.events[drop].event.Offset <= keep {
		l.size -= l.events[drop].size
		l.base = l.events[drop].event.Offset
		drop++
	}
	if drop > 0 {
		l.events = append([]cachedEvent(nil), l.events[drop:]...)
	}
}

// cachedAnswer is what the cache says to one request.
type cachedAnswer struct {
	page v1.RunTranscript
	// ready: page is the answer. Otherwise the volume is to be read from high,
	// once wait has passed.
	ready bool
	high  int64
	wait  time.Duration
}

// answer is the page the cache gives and whether it will do: the cache covers
// it, or nothing new is worth a volume read yet. atEnd says a read just reached
// the end of the file.
func (l *transcriptLog) answer(after int64, limit int, s transcriptSubject, atEnd bool) cachedAnswer {
	page, full, beyond, high := l.page(after, limit, s)
	if beyond || atEnd || (s.live && (full || high >= s.horizon)) {
		page.Truncated = beyond || (s.live && full && page.Next < s.horizon)
		l.trim(after)
		return cachedAnswer{page: page, ready: true}
	}
	wait, done := l.due(s)
	return cachedAnswer{page: page, ready: done, high: high, wait: wait}
}

// page is the cached events after after, as many as one page takes and, for a
// live run, none past what its link reported. full says the page took all it
// may, beyond that the cache holds more for the next, and high how far the
// cache reaches. A cache that does not cover after starts over from it.
func (l *transcriptLog) page(after int64, limit int, s transcriptSubject) (page v1.RunTranscript, full, beyond bool, high int64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if after < l.base || after > l.high {
		l.base, l.high, l.events, l.size, l.endAt = after, after, nil, 0, time.Time{}
	}
	page = v1.RunTranscript{Events: []v1.WorkerEvent{}, Next: after}
	size := 0
	for i := range l.events {
		c := &l.events[i]
		switch {
		case c.event.Offset <= after:
			continue
		case s.live && c.event.Offset > s.horizon:
			return page, full, false, l.high
		case full || len(page.Events) == limit || (len(page.Events) > 0 && size+c.size > v1.MaxTranscriptBytes):
			return page, true, true, l.high
		}
		page.Events = append(page.Events, c.event)
		page.Next = c.event.Offset
		size += c.size
		full = len(page.Events) == limit
	}
	return page, full, false, l.high
}

// due is how long to wait before reading the volume again. done says the cache
// is the answer: nothing can have been added that is worth a read yet.
func (l *transcriptLog) due(s transcriptSubject) (wait time.Duration, done bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.endAt.IsZero() || l.endFor != subjectEnd(s) {
		return 0, false
	}
	switch {
	case s.deleted:
		return 0, true // nothing writes a volume no sandbox mounts
	case s.run.Finished():
		return 0, time.Since(l.endAt) < finishedReread
	}
	return liveReread - time.Since(l.endAt), false
}

func subjectEnd(s transcriptSubject) string {
	if s.deleted {
		return "deleted"
	}
	return s.run.State + " " + s.sandbox
}

// read adds what a volume read from the offset from found.
func (l *transcriptLog) read(from int64, events []v1.WorkerEvent, end bool, s transcriptSubject) {
	l.mu.Lock()
	defer l.mu.Unlock()
	// A link may have fed the log meanwhile; add skips what it already has.
	if from >= l.base && from <= l.high {
		for i := range events {
			l.add(events[i])
		}
	}
	if end {
		l.endAt, l.endFor = time.Now(), subjectEnd(s)
	}
}

// canonicalEvent is an event as every replica serves it, whether the link or a
// volume read brought it: long fields cut where the link cuts them.
func canonicalEvent(e v1.WorkerEvent) v1.WorkerEvent {
	var cut bool
	e.Content, cut = cutText(e.Content)
	e.Truncated = e.Truncated || cut
	e.Output, cut = cutText(e.Output)
	e.Truncated = e.Truncated || cut
	if len(e.Input) > 0 {
		if raw, err := json.Marshal(e.Input); err != nil || len(raw) > eventsText {
			e.Input, e.Truncated = nil, true
		}
	}
	return e
}

// cutText cuts a long field. Cutting twice changes nothing, so a field the link
// already cut stays as it is.
func cutText(text string) (string, bool) {
	if len(text) <= eventsText {
		return text, false
	}
	if len(text) <= eventsText+len(eventsCutNote) && strings.HasSuffix(text, eventsCutNote) {
		return text, true
	}
	return strings.ToValidUTF8(text[:eventsText], "") + eventsCutNote, true
}

// parseEvents reads the whole lines of chunk, which starts at the byte at of an
// events file. With skip, chunk starts one byte early or mid-line, and what
// comes before the first newline is dropped.
func parseEvents(chunk []byte, at int64, skip bool) []v1.WorkerEvent {
	events := []v1.WorkerEvent{}
	for len(chunk) > 0 {
		end := bytes.IndexByte(chunk, '\n')
		if end < 0 {
			break // still being written, or past this chunk
		}
		line := chunk[:end]
		chunk, at = chunk[end+1:], at+int64(end)+1
		if skip {
			skip = false
			continue
		}
		var event v1.WorkerEvent
		if err := json.Unmarshal(line, &event); err != nil {
			continue // as the link does
		}
		event.Offset = at
		events = append(events, canonicalEvent(event))
	}
	return events
}

// eventsScript prints up to limit bytes of the first events file found in dirs,
// from the 1-based byte start.
func eventsScript(start int64, limit int, dirs ...string) string {
	// One command reads the range, so its status is the read's: a pipeline
	// would report only its last command's. fullblock keeps a short read from
	// passing for the end of the file.
	return fmt.Sprintf(`for d in %s; do
  f="$d/events.jsonl"
  if [ -f "$f" ]; then
    exec dd if="$f" bs=65536 iflag=fullblock,skip_bytes,count_bytes skip=%d count=%d status=none
  fi
done`, strings.Join(dirs, " "), start-1, limit)
}

// readEvents reads whole events after the offset after from the run's volume.
// end says the file holds no more.
func (m *Manager) readEvents(ctx context.Context, s transcriptSubject, after int64) (events []v1.WorkerEvent, end bool, err error) {
	// One byte early, so that the line before shows after is a line's end.
	start, at := max(after, 1), max(after-1, 0)
	for limit := volumeChunk; ; limit *= 4 {
		chunk, err := m.readVolume(ctx, s, start, limit)
		if err != nil {
			return nil, false, err
		}
		events = parseEvents(chunk, at, after > 0)
		end = len(chunk) < limit
		if len(events) > 0 || end || limit >= volumeLine {
			if len(events) == 0 && !end {
				return nil, false, errors.New("an event is too long to read")
			}
			return events, end, nil
		}
	}
}

// readVolume reads the events file through the worker's own sandbox, or, once
// that is gone or the run is over and its sandbox does not answer, through a
// reader Job that mounts the volume.
func (m *Manager) readVolume(ctx context.Context, s transcriptSubject, start int64, limit int) ([]byte, error) {
	// A worker that never had a sandbox has written nothing, and its volume is
	// the clone's and then the sandbox's to mount.
	if s.sandbox == "" && !s.ranInSandbox {
		return nil, nil
	}
	select {
	case m.look <- struct{}{}:
	case <-ctx.Done():
		return nil, fmt.Errorf("wait for a read slot: %w", ctx.Err())
	}
	defer func() { <-m.look }()
	if s.sandbox != "" {
		out, err := m.readSandbox(s, start, limit)
		if err == nil || !m.readerMayMount(s) {
			return out, err
		}
	}
	pod, err := m.transcriptReader(ctx, s)
	if err != nil {
		return nil, err
	}
	out, err := m.ops.Exec(pod, nil, "sh", "-c", eventsScript(start, limit, cluster.ReaderStateDir))
	if err != nil {
		return nil, fmt.Errorf("read through the transcript reader: %w", err)
	}
	return out, nil
}

func (m *Manager) readSandbox(s transcriptSubject, start int64, limit int) ([]byte, error) {
	script := eventsScript(start, limit, `"$HOME/`+workdeskSubdir+`"`, `"$HOME/.nightshift/`+workdeskSubdir+`"`)
	out, err := m.ops.Exec(s.sandbox, nil, "sh", "-c", script)
	if err != nil {
		return nil, fmt.Errorf("read through the sandbox: %w", err)
	}
	return out, nil
}

// readerMayMount says whether a reader may mount a volume whose sandbox did not
// answer. A running worker's volume stays its sandbox's: another pod holding it
// could keep a restarted sandbox from starting.
func (m *Manager) readerMayMount(s transcriptSubject) bool {
	if s.run.Finished() {
		return true
	}
	on, err := m.ops.SandboxOn(s.run.ID)
	return err == nil && on == ""
}

func (m *Manager) transcriptReader(ctx context.Context, s transcriptSubject) (string, error) {
	if m.ops.TranscriptReader == nil || m.ops.VolumeState == nil {
		return "", errors.New("the sandbox is gone, and this server cannot read its volume without one")
	}
	exists, _, err := m.ops.VolumeState(s.run.ID)
	if err != nil {
		return "", fmt.Errorf("find the volume: %w", err)
	}
	if !exists {
		return "", errors.New("the volume is gone, and the transcript with it")
	}
	template, err := m.ops.PoolTemplate(s.run.Pool)
	if err != nil {
		return "", fmt.Errorf("pool %s: %w", s.run.Pool, err)
	}
	_, image, err := m.ops.TemplatePod(template)
	if err != nil {
		return "", fmt.Errorf("read the template: %w", err)
	}
	pod, err := m.ops.TranscriptReader(ctx, s.run.ID, image)
	if err != nil {
		return "", fmt.Errorf("start a transcript reader: %w", err)
	}
	return pod, nil
}
