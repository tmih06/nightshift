package runs

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"sync"
	"time"

	v1 "github.com/tmih06/nightshift/api/v1"
	"github.com/tmih06/nightshift/internal/services/checkout"
	"github.com/tmih06/nightshift/internal/services/cluster"
)

const (
	linkPollLimit    = 25 * time.Second
	linkLookEvery    = 500 * time.Millisecond
	linkListLimit    = 5 * time.Second
	linkFreshFor     = 60 * time.Second
	linkWriteRetries = 5
	linkUnanswered   = "the resident worker ended unanswered"
)

func linkFresh(w cluster.Worker) bool {
	return w.Status.LinkSeenAt != nil && time.Since(*w.Status.LinkSeenAt) < linkFreshFor
}

// linkLooks shares one list of the Workers between every held link, so idle
// links cost the API server one read per look however many there are.
type linkLooks struct {
	mu      sync.Mutex
	at      time.Time
	err     error // how the last list ended
	workers map[string]cluster.Worker
}

// forget makes the next look list the Workers again.
func (l *linkLooks) forget() {
	l.mu.Lock()
	l.at = time.Time{}
	l.mu.Unlock()
}

// lookAtWorkers is every Worker as of the last linkLookEvery at most. The map
// is replaced, never changed, so it is safe to read.
func (m *Manager) lookAtWorkers(ctx context.Context) (map[string]cluster.Worker, error) {
	m.looks.mu.Lock()
	defer m.looks.mu.Unlock()
	if time.Since(m.looks.at) >= linkLookEvery {
		m.relist(ctx)
	}
	return m.looks.workers, m.looks.err
}

// relist refreshes looks, which the caller holds.
func (m *Manager) relist(ctx context.Context) {
	// The read is everyone's, so it does not end with this request.
	listCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), linkListLimit)
	defer cancel()
	items, err := m.workers.List(listCtx)
	// Stamped when the read ends: a slow failure still holds off the next.
	m.looks.at, m.looks.err = time.Now(), nil
	if err != nil {
		m.looks.err = fmt.Errorf("list the linked workers: %w", err)
		return
	}
	m.looks.workers = make(map[string]cluster.Worker, len(items))
	for i := range items {
		m.looks.workers[items[i].Metadata.Name] = items[i]
	}
}

// lookAtWorker returns a worker as of the last linkLookEvery at most.
func (m *Manager) lookAtWorker(ctx context.Context, name string) (cluster.Worker, error) {
	m.looks.mu.Lock()
	defer m.looks.mu.Unlock()
	if time.Since(m.looks.at) >= linkLookEvery {
		m.relist(ctx)
	}
	// A failed list is shared too, so that waiting links do not each retry it.
	if m.looks.err != nil {
		return cluster.Worker{}, m.looks.err
	}
	if w, ok := m.looks.workers[name]; ok {
		return w, nil
	}
	w, err := m.workers.Get(ctx, name)
	if err != nil {
		return cluster.Worker{}, fmt.Errorf("read the linked worker: %w", err)
	}
	return w, nil
}

// linkStatus is the durable status a worker reports, which is ompig-slim's
// `durable status` JSON plus what its clone looks like.
type linkStatus struct {
	durableStatusWire
	Branch   string  `json:"branch"`
	DiffStat *string `json:"diffStat"`
}

// Link authenticates one worker, records what it reports, and returns the inbox
// messages it has not applied, holding an idle request until there are some. It
// never execs in the sandbox. The bool is false for a token that is not the
// worker's.
func (m *Manager) Link(ctx context.Context, worker, token string, req v1.LinkRequest) (v1.LinkResponse, bool, error) {
	authorized, err := m.authorizeLink(ctx, worker, token)
	if err != nil || !authorized {
		return v1.LinkResponse{}, authorized, err
	}
	status, err := parseLinkStatus(req.Status)
	if err != nil {
		return v1.LinkResponse{}, true, err
	}
	// Recorded before anything is acknowledged: the worker never resends an
	// event at or below ackedOffset.
	w, err := m.recordLink(ctx, worker, req, status)
	if cluster.IsNotFound(err) {
		return v1.LinkResponse{Messages: []v1.LinkMessage{}, Stop: true}, true, nil
	}
	if err != nil {
		return v1.LinkResponse{}, true, err
	}
	// What was just uploaded saves whoever is reading the transcript a read of
	// the volume.
	m.transcripts.feed(worker, w.Metadata.UID, req.From, req.Events)
	resp, err := m.holdLink(ctx, w, req)
	return resp, true, err
}

func (m *Manager) authorizeLink(ctx context.Context, worker, token string) (bool, error) {
	if m.ops.WorkerLinkToken == nil {
		return false, nil
	}
	expected, err := m.ops.WorkerLinkToken(ctx, worker)
	if cluster.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read worker link token: %w", err)
	}
	return expected != "" && subtle.ConstantTimeCompare([]byte(expected), []byte(token)) == 1, nil
}

func parseLinkStatus(reported map[string]any) (linkStatus, error) {
	var status linkStatus
	raw, err := json.Marshal(reported)
	if err != nil {
		return status, fmt.Errorf("encode worker link status: %w", err)
	}
	if err := json.Unmarshal(raw, &status); err != nil {
		return status, &checkout.InvalidError{Reason: "status is not a durable status: " + err.Error()}
	}
	return status, nil
}

func (m *Manager) recordLink(ctx context.Context, worker string, req v1.LinkRequest, status linkStatus) (cluster.Worker, error) {
	var err error
	for range linkWriteRetries {
		var w, updated cluster.Worker
		if w, err = m.workers.Get(ctx, worker); err != nil {
			return cluster.Worker{}, fmt.Errorf("read worker %s: %w", worker, err)
		}
		applyLink(&w, req, status, time.Now().UTC())
		updated, err = m.workers.UpdateStatus(ctx, worker, w.Metadata.ResourceVersion, w.Status)
		if err == nil {
			m.syncEntry(updated)
			updated.Inbox = w.Inbox
			return updated, nil
		}
		if !cluster.IsConflict(err) {
			break
		}
	}
	return cluster.Worker{}, fmt.Errorf("record the link of %s: %w", worker, err)
}

func (m *Manager) holdLink(ctx context.Context, w cluster.Worker, req v1.LinkRequest) (v1.LinkResponse, error) {
	hold := time.NewTimer(m.linkHold)
	defer hold.Stop()
	look := time.NewTicker(linkLookEvery)
	defer look.Stop()
	for {
		resp := linkReply(w, req.After)
		if len(resp.Messages) > 0 || len(req.Events) > 0 || resp.Stop {
			return resp, nil
		}
		select {
		case <-ctx.Done():
			return v1.LinkResponse{}, fmt.Errorf("wait for worker link: %w", ctx.Err())
		case <-m.ctx.Done():
			return resp, nil
		case <-hold.C:
			return resp, nil
		case <-look.C:
		}
		var err error
		if w, err = m.lookAtWorker(ctx, w.Metadata.Name); err != nil {
			if cluster.IsNotFound(err) {
				return v1.LinkResponse{AckedOffset: resp.AckedOffset, Messages: []v1.LinkMessage{}, Stop: true}, nil
			}
			return v1.LinkResponse{}, err
		}
	}
}

func linkReply(w cluster.Worker, after int64) v1.LinkResponse {
	messages := []v1.LinkMessage{}
	for _, msg := range w.Inbox {
		if msg.Seq > after {
			messages = append(messages, v1.LinkMessage{Seq: msg.Seq, ID: msg.ID, Text: msg.Text})
		}
	}
	return v1.LinkResponse{AckedOffset: w.Status.EventsOffset, Messages: messages, Stop: isFinishedState(w.Status.State)}
}

func isFinishedState(state string) bool {
	return state == v1.RunDone || state == v1.RunFailed
}

// applyLink folds one link request into w. EventsOffset is the highest event
// offset a link has uploaded; the events themselves stay in the worker's events
// file. The status of a finished worker, or of one whose launch the controller
// has yet to record, is not the link's to change.
func applyLink(w *cluster.Worker, req v1.LinkRequest, status linkStatus, now time.Time) {
	st := &w.Status
	st.LinkSeenAt = &now
	for _, event := range req.Events {
		st.EventsOffset = max(st.EventsOffset, event.Offset)
	}
	if isFinishedState(st.State) || isSetupState(st.State) {
		return
	}
	st.UpdatedAt = now
	waited := st.State == v1.RunWaiting
	if req.After > st.DeliveredSeq {
		st.State, st.DeliveredSeq, st.TurnStartedAt, st.Question = v1.RunWorking, req.After, &now, ""
	}
	if status.Status != "" {
		applyLinkedStatus(w, status)
	}
	// A worker leaving waiting starts a turn, whether or not it has the message
	// that woke it, so the last turn's start never times this one out.
	if waited && st.State == v1.RunWorking {
		st.TurnStartedAt = &now
	}
}

func applyLinkedStatus(w *cluster.Worker, status linkStatus) {
	st := &w.Status
	var reported residentStatus
	applyDurableWire(&reported, status.durableStatusWire)
	reported.branch, reported.diffStat = status.Branch, st.DiffStat
	if status.DiffStat != nil {
		reported.diffStat = *status.DiffStat
	}
	applyResidentFields(st, reported, "")
	switch {
	case reported.status == "unanswered":
		st.State, st.Error = v1.RunFailed, firstString(reported.errMsg, linkUnanswered)
	case reported.waiting && reported.lastSeq >= st.DeliveredSeq && !hasUndelivered(*w):
		st.State = v1.RunWaiting
	default:
		st.State = v1.RunWorking
	}
}

// linkWatch is the controller's look at a worker whose link is up: the link
// reports its status, and only the turn deadline is left to enforce. linked is
// false once the link has gone quiet and the controller must exec again.
func (m *Manager) linkWatch(wctx context.Context, e *entry) (linked, done bool) {
	m.mu.Lock()
	w := e.worker
	m.mu.Unlock()
	if !linkFresh(w) {
		return false, false
	}
	switch {
	case isFinishedState(w.Status.State):
		return true, true
	case w.Status.State == v1.RunWaiting:
		return true, !hasUndelivered(w)
	case time.Now().After(m.turnDeadlineFor(e)):
		return true, m.failOrGone(wctx, e, errTurnTimeout)
	default:
		return true, false
	}
}
