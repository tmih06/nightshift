// Package runs hands tasks to coding agents and reconciles Workers through
// queued, cloning, starting, working, waiting, done, and failed states.
package runs

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"charm.land/log/v2"

	v1 "github.com/tmih06/nightshift/api/v1"
	"github.com/tmih06/nightshift/internal/services/checkout"
	"github.com/tmih06/nightshift/internal/services/cluster"
)

const (
	// setups and looks bound the kubectl processes runs start at once, which
	// the services' memory limit has to hold.
	setups = 3
	looks  = 4

	pollEvery            = 5 * time.Second
	retryEvery           = 10 * time.Second
	defaultLeaseDuration = 15 * time.Second
	defaultLeaseRenew    = 5 * time.Second
	releaseTimeout       = 2 * time.Second

	maxInboxMessages = 100
	maxSeenMessages  = 1000
	maxInboxRetries  = 8
)

var errClosed = errors.New("the server is shutting down")

// record is what a legacy run volume annotation remembers.
type record struct {
	Run    v1.Run `json:"run"`
	Digest string `json:"digest"`
}

// entry tracks one Worker's cached state and change notifications.
type entry struct {
	id      string         // immutable after creation
	worker  cluster.Worker // guarded by Manager.mu
	changed chan struct{}  // closed and replaced on every change; Manager.mu
	inboxCh chan struct{}  // buffered(1); signaled when new inbox messages arrive

	// ctx ends when the run is deleted or the manager closes.
	ctx    context.Context
	cancel context.CancelFunc

	// mu serializes status writes and sandbox creation against deletion.
	mu sync.Mutex
}

// Manager holds runs, runs the Lease-elected Worker controller, and serves the
// runs API over WorkerStore. It owns every goroutine it starts: Close waits.
type Manager struct {
	ops           Ops
	workers       WorkerStore
	lease         LeaseStore
	holder        string
	legacy        bool
	poll          time.Duration
	leaseDuration time.Duration
	leaseRenew    time.Duration

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
	setup  chan struct{}
	look   chan struct{}
	kick   chan struct{}
	reader *statusReader
	// linkHold is how long an idle worker link request is held.
	linkHold    time.Duration
	looks       linkLooks
	kept        keptLooks
	transcripts transcriptStore

	admit     sync.Mutex
	loaded    atomic.Bool
	resumed   atomic.Bool
	isLeader  atomic.Bool
	watchSync atomic.Bool

	mu     sync.Mutex
	runs   map[string]*entry
	active map[string]bool
}

// NewManager returns a Manager acting through ops. Call Resume to start
// background leader election and reconciliation.
func NewManager(ops Ops) *Manager {
	ctx, cancel := context.WithCancel(context.Background())
	legacy := ops.Workers == nil
	workers := ops.Workers
	if legacy {
		workers = newLegacyWorkerStore(ops)
	}
	lease := ops.Lease
	if lease == nil {
		lease = alwaysLeaderLease{}
	}
	holder := ops.HolderID
	if holder == "" {
		holder = defaultHolderID()
	}
	look := make(chan struct{}, looks)
	m := &Manager{
		ops:           ops,
		workers:       workers,
		lease:         lease,
		holder:        holder,
		legacy:        legacy,
		poll:          pollEvery,
		leaseDuration: defaultLeaseDuration,
		leaseRenew:    defaultLeaseRenew,
		ctx:           ctx,
		cancel:        cancel,
		setup:         make(chan struct{}, setups),
		look:          look,
		kick:          make(chan struct{}, 1),
		linkHold:      linkPollLimit,
		runs:          map[string]*entry{},
		active:        map[string]bool{},
	}
	m.reader = newStatusReader(ops.Exec, look, func() time.Duration { return m.poll / 2 })
	return m
}

// Resume starts background reconciliation. In Worker CR mode it runs the
// coordination.k8s.io Lease election loop so only the leader reconciles.
func (m *Manager) Resume() {
	if !m.resumed.CompareAndSwap(false, true) {
		return
	}
	if m.legacy {
		m.wg.Go(m.resumeLegacyLoop)
		return
	}
	m.ensureWatcherSync()
	m.wg.Go(m.leaderLoop)
}

func (m *Manager) resumeLegacyLoop() {
	for {
		err := m.loadLegacy()
		if err == nil || errors.Is(err, errClosed) {
			return
		}
		log.Warn("could not read the runs yet", "err", err)
		if !pause(m.ctx, retryEvery) {
			return
		}
	}
}

func (m *Manager) leaderLoop() {
	for m.ctx.Err() == nil {
		held, err := m.lease.AcquireOrRenew(m.ctx, workerLeaseName, m.holder, m.leaseDuration)
		if err != nil {
			if m.ctx.Err() != nil {
				return
			}
			log.Warn("worker lease check failed", "holder", m.holder, "err", err)
		} else if held {
			m.runAsLeader()
			continue
		}
		if !pause(m.ctx, m.leaseRenew) {
			return
		}
	}
}

func (m *Manager) runAsLeader() {
	leadCtx, leadCancel := context.WithCancel(m.ctx)
	var leadWG sync.WaitGroup
	m.isLeader.Store(true)
	leadWG.Go(func() { m.reconcileLoop(leadCtx, &leadWG) })
	defer func() {
		m.isLeader.Store(false)
		leadCancel()
		leadWG.Wait()
		relCtx, relCancel := context.WithTimeout(context.Background(), releaseTimeout)
		if err := m.lease.Release(relCtx, workerLeaseName, m.holder); err != nil {
			log.Debug("could not release worker controller lease", "err", err)
		}
		relCancel()
		if m.ctx.Err() == nil && m.hasActiveEntries() {
			m.ensureWatcherSync()
		}
	}()
	for pause(m.ctx, m.leaseRenew) {
		held, err := m.lease.AcquireOrRenew(m.ctx, workerLeaseName, m.holder, m.leaseDuration)
		if err != nil {
			if m.ctx.Err() != nil {
				return
			}
			log.Warn("worker lease renew failed", "holder", m.holder, "err", err)
			return
		}
		if !held {
			return
		}
	}
}

func (m *Manager) reconcileLoop(leadCtx context.Context, wg *sync.WaitGroup) {
	for {
		m.reconcileOnce(leadCtx, wg)
		if !waitPollOrInbox(leadCtx, m.poll, m.kick) {
			return
		}
	}
}

func (m *Manager) reconcileOnce(leadCtx context.Context, wg *sync.WaitGroup) {
	before := m.snapshotEntries()
	items, err := m.workers.List(leadCtx)
	if err != nil {
		if leadCtx.Err() == nil {
			log.Warn("could not list workers", "err", err)
		}
		return
	}
	seen := make(map[string]bool, len(items))
	for i := range items {
		seen[items[i].Metadata.Name] = true
		e := m.syncEntry(items[i])
		if shouldReconcile(items[i]) {
			m.scheduleWorker(leadCtx, wg, e)
		}
	}
	m.pruneDeleted(before, seen)
}

func shouldReconcile(w cluster.Worker) bool {
	switch w.Status.State {
	case v1.RunDone, v1.RunFailed:
		return false
	case v1.RunWaiting:
		return w.Spec.Resident && hasUndelivered(w)
	default:
		return true
	}
}

func (m *Manager) scheduleWorker(leadCtx context.Context, wg *sync.WaitGroup, e *entry) {
	id := e.id
	m.mu.Lock()
	if m.active[id] {
		pending := hasUndelivered(e.worker)
		m.mu.Unlock()
		if pending {
			signalChannel(e.inboxCh)
		}
		return
	}
	m.active[id] = true
	m.mu.Unlock()
	wg.Go(func() { m.reconcileWorker(leadCtx, id) })
}

func (m *Manager) releaseActive(id string) {
	m.mu.Lock()
	delete(m.active, id)
	m.mu.Unlock()
}

func (m *Manager) loadLegacy() error {
	if m.loaded.Load() && m.ctx.Err() == nil {
		return nil
	}
	m.admit.Lock()
	defer m.admit.Unlock()
	return m.loadLegacyLocked()
}

func (m *Manager) loadLegacyLocked() error {
	if m.ctx.Err() != nil {
		return errClosed
	}
	if m.loaded.Load() {
		return nil
	}
	items, err := m.workers.List(m.ctx)
	if err != nil {
		return fmt.Errorf("read the runs: %w", err)
	}
	for i := range items {
		e := m.syncEntry(items[i])
		if shouldReconcile(items[i]) {
			m.scheduleWorker(m.ctx, &m.wg, e)
		}
	}
	m.loaded.Store(true)
	return nil
}

// Create starts a run or resident worker. A repeated idempotencyKey or
// (parent, name) pair with the same spec returns the existing run; a different
// spec under the same identity returns ConflictError.
func (m *Manager) Create(req v1.RunRequest) (v1.Run, error) {
	if why := req.Problem(); why != "" {
		return v1.Run{}, &checkout.InvalidError{Reason: why}
	}
	req, err := resolveAgentPool(req)
	if err != nil {
		return v1.Run{}, err
	}
	if m.legacy {
		return m.createLegacy(req)
	}
	return m.createWorker(req)
}

// resolveAgentPool gives a request the pool of the agent it names, and leaves
// the agent out, so asking by agent or by pool is the same request to the
// idempotency check. A resident request that names neither runs on the
// default worker agent.
func resolveAgentPool(req v1.RunRequest) (v1.RunRequest, error) {
	if req.Pool == "" {
		var pool string
		var ok bool
		if req.Resident {
			pool, ok = checkout.WorkerPool(req.Agent)
		} else {
			pool, ok = checkout.AgentPool(req.Agent)
		}
		if !ok {
			return req, &checkout.InvalidError{Reason: fmt.Sprintf(
				"agent %q cannot run this request; workers run on: %s", req.Agent, strings.Join(checkout.WorkerAgents(), ", "))}
		}
		req.Pool = pool
	}
	req.Agent = ""
	return req, nil
}

func (m *Manager) createLegacy(req v1.RunRequest) (v1.Run, error) {
	m.admit.Lock()
	defer m.admit.Unlock()
	if err := m.loadLegacyLocked(); err != nil {
		return v1.Run{}, err
	}
	w, err := newWorkerObject(req)
	if err != nil {
		return v1.Run{}, err
	}
	if run, found, err := m.existingCached(w); found {
		return run, err
	}
	if _, err := m.taskForSpec(w.Spec); err != nil {
		return v1.Run{}, err
	}
	created, ok, err := m.workers.Create(m.ctx, w)
	if err != nil {
		return v1.Run{}, fmt.Errorf("create run %s: %w", w.Metadata.Name, err)
	}
	if !ok {
		return v1.Run{}, &checkout.ConflictError{Reason: "run " + w.Metadata.Name + " is still being deleted; try again"}
	}
	e := m.syncEntry(created)
	m.scheduleWorker(m.ctx, &m.wg, e)
	return workerToRun(created), nil
}

func (m *Manager) createWorker(req v1.RunRequest) (v1.Run, error) {
	w, err := newWorkerObject(req)
	if err != nil {
		return v1.Run{}, err
	}
	ctx, cancel := context.WithTimeout(m.ctx, storeTimeout)
	defer cancel()
	if hasDeterministicIdentity(req) {
		existing, getErr := m.workers.Get(ctx, w.Metadata.Name)
		if getErr == nil {
			return m.matchExistingWorker(existing, w)
		}
		if !cluster.IsNotFound(getErr) {
			return v1.Run{}, fmt.Errorf("read existing worker %s: %w", w.Metadata.Name, getErr)
		}
		if err := m.refuseKeptName(w.Metadata.Name); err != nil {
			return v1.Run{}, err
		}
	}
	if _, err := m.taskForSpec(w.Spec); err != nil {
		return v1.Run{}, err
	}
	created, ok, err := m.workers.Create(ctx, w)
	if err != nil {
		return v1.Run{}, fmt.Errorf("create worker %s: %w", w.Metadata.Name, err)
	}
	if !ok {
		return m.resolveExistingWorker(ctx, w)
	}
	if hasDeterministicIdentity(req) {
		if err := m.withdrawIfKept(ctx, created.Metadata.Name); err != nil {
			return v1.Run{}, err
		}
	}
	m.syncEntry(created)
	signalChannel(m.kick)
	return workerToRun(created), nil
}

// withdrawIfKept looks again after a Worker was created. Another of its name may
// have been created and deleted keeping the volume since the first look; a
// delete writes the tombstone before its Worker goes, so this look sees it.
func (m *Manager) withdrawIfKept(ctx context.Context, id string) error {
	err := m.refuseKeptName(id)
	if err == nil {
		return nil
	}
	if deleteErr := m.workers.Delete(ctx, id); deleteErr != nil && !cluster.IsNotFound(deleteErr) {
		return errors.Join(err, fmt.Errorf("withdraw worker %s: %w", id, deleteErr))
	}
	return err
}

// refuseKeptName stops a new run from taking the name, and so the volume and
// conversation, of a deleted one whose volume was kept.
func (m *Manager) refuseKeptName(id string) error {
	if m.ops.KeptVolume == nil {
		return nil
	}
	tombstone, err := m.ops.KeptVolume(id)
	if err != nil {
		return fmt.Errorf("look for a kept volume %s: %w", id, err)
	}
	if tombstone != nil {
		return &checkout.ConflictError{Reason: "the volume of a deleted run " + id + " is kept; delete that run without keep first"}
	}
	return nil
}

func hasDeterministicIdentity(req v1.RunRequest) bool {
	return (req.Parent != "" && req.Name != "") || req.IdempotencyKey != ""
}

func (m *Manager) resolveExistingWorker(ctx context.Context, want cluster.Worker) (v1.Run, error) {
	existing, err := m.workers.Get(ctx, want.Metadata.Name)
	if err != nil {
		if cluster.IsNotFound(err) {
			return v1.Run{}, &checkout.ConflictError{Reason: "run " + want.Metadata.Name + " is still being deleted; try again"}
		}
		return v1.Run{}, fmt.Errorf("read existing worker %s: %w", want.Metadata.Name, err)
	}
	return m.matchExistingWorker(existing, want)
}

func (m *Manager) matchExistingWorker(existing, want cluster.Worker) (v1.Run, error) {
	if existing.Spec.Parent != want.Spec.Parent {
		return v1.Run{}, checkout.ErrNoRun
	}
	if existing.Spec.Digest != want.Spec.Digest {
		return v1.Run{}, &checkout.ConflictError{Reason: "this idempotencyKey belongs to a different request"}
	}
	m.syncEntry(existing)
	return workerToRun(existing), nil
}

func (m *Manager) existingCached(want cluster.Worker) (v1.Run, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	e, ok := m.runs[want.Metadata.Name]
	if !ok {
		return v1.Run{}, false, nil
	}
	if e.worker.Spec.Digest != want.Spec.Digest {
		return v1.Run{}, true, &checkout.ConflictError{Reason: "this idempotencyKey belongs to a different request"}
	}
	return workerToRun(e.worker), true, nil
}

// Message appends a sequenced message to a resident worker's inbox. Repeating
// the same req.ID returns the existing message with its original Seq.
func (m *Manager) Message(id string, req v1.RunMessageRequest) (v1.RunMessage, error) {
	if why := req.Problem(); why != "" {
		return v1.RunMessage{}, &checkout.InvalidError{Reason: why}
	}
	if m.legacy {
		if err := m.loadLegacy(); err != nil {
			return v1.RunMessage{}, err
		}
	}
	ctx, cancel := context.WithTimeout(m.ctx, storeTimeout)
	defer cancel()
	return m.appendMessageWithRetry(ctx, id, req)
}

func (m *Manager) appendMessageWithRetry(ctx context.Context, id string, req v1.RunMessageRequest) (v1.RunMessage, error) {
	for range maxInboxRetries {
		msg, retry, err := m.appendMessageOnce(ctx, id, req)
		if !retry {
			return msg, err
		}
	}
	return v1.RunMessage{}, &checkout.ConflictError{Reason: "concurrent inbox updates; retry the message"}
}

func (m *Manager) appendMessageOnce(ctx context.Context, id string, req v1.RunMessageRequest) (msg v1.RunMessage, retry bool, err error) {
	w, err := m.workers.Get(ctx, id)
	if err != nil {
		if cluster.IsNotFound(err) {
			return v1.RunMessage{}, false, checkout.ErrNoRun
		}
		return v1.RunMessage{}, false, fmt.Errorf("read worker %s: %w", id, err)
	}
	if !w.Spec.Resident {
		return v1.RunMessage{}, false, &checkout.InvalidError{Reason: "only resident workers accept messages"}
	}
	if existing, ok := findExistingMessage(w, req.ID); ok {
		return existing, false, nil
	}
	if w.Status.State == v1.RunDone || w.Status.State == v1.RunFailed {
		return v1.RunMessage{}, false, &checkout.ConflictError{Reason: "worker " + w.Metadata.Name + " has already finished"}
	}
	nextMsg, nextInbox, nextSeen, err := buildNextInbox(w, req)
	if err != nil {
		return v1.RunMessage{}, false, err
	}
	updated, err := m.workers.PatchInbox(ctx, id, w.Metadata.ResourceVersion, nextInbox, nextSeen)
	if err != nil {
		if cluster.IsConflict(err) {
			return v1.RunMessage{}, true, nil
		}
		return v1.RunMessage{}, false, fmt.Errorf("append message to %s: %w", id, err)
	}
	e := m.syncEntry(updated)
	signalChannel(e.inboxCh)
	signalChannel(m.kick)
	return inboxToRunMessage(nextMsg), false, nil
}

func findExistingMessage(w cluster.Worker, id string) (v1.RunMessage, bool) {
	if id == "" {
		return v1.RunMessage{}, false
	}
	for _, msg := range w.Inbox {
		if msg.ID == id {
			return inboxToRunMessage(msg), true
		}
	}
	for _, rcpt := range w.SeenMessages {
		if rcpt.ID == id {
			return v1.RunMessage{Seq: rcpt.Seq, ID: rcpt.ID, CreatedAt: rcpt.CreatedAt}, true
		}
	}
	return v1.RunMessage{}, false
}

func buildNextInbox(w cluster.Worker, req v1.RunMessageRequest) (
	msg cluster.WorkerInboxMessage,
	inbox []cluster.WorkerInboxMessage,
	seen []cluster.WorkerMessageReceipt,
	err error,
) {
	delivered, undelivered := splitInboxByDelivery(w.Inbox, w.Status.DeliveredSeq)
	if len(undelivered) >= maxInboxMessages {
		return cluster.WorkerInboxMessage{}, nil, nil, &checkout.ConflictError{
			Reason: "worker inbox is full; wait for pending messages to be delivered",
		}
	}
	nextSeq := max(maxInboxSeq(w.Inbox), maxSeenSeq(w.SeenMessages), w.Status.DeliveredSeq) + 1
	msg = cluster.WorkerInboxMessage{
		Seq:       nextSeq,
		ID:        req.ID,
		Text:      req.Text,
		CreatedAt: time.Now().UTC(),
	}
	undelivered = append(undelivered, msg)
	delivered, seen = trimDeliveredInbox(delivered, w.SeenMessages, maxInboxMessages-len(undelivered))
	inbox = make([]cluster.WorkerInboxMessage, 0, len(delivered)+len(undelivered))
	inbox = append(inbox, delivered...)
	inbox = append(inbox, undelivered...)
	return msg, inbox, seen, nil
}

func splitInboxByDelivery(inbox []cluster.WorkerInboxMessage, deliveredSeq int64) (delivered, undelivered []cluster.WorkerInboxMessage) {
	for _, m := range inbox {
		if m.Seq <= deliveredSeq {
			delivered = append(delivered, m)
		} else {
			undelivered = append(undelivered, m)
		}
	}
	return delivered, undelivered
}

func trimDeliveredInbox(
	delivered []cluster.WorkerInboxMessage,
	existingSeen []cluster.WorkerMessageReceipt,
	keep int,
) ([]cluster.WorkerInboxMessage, []cluster.WorkerMessageReceipt) {
	seen := append([]cluster.WorkerMessageReceipt(nil), existingSeen...)
	if len(delivered) > keep {
		drop := len(delivered) - keep
		for _, old := range delivered[:drop] {
			if old.ID != "" {
				seen = append(seen, cluster.WorkerMessageReceipt{
					ID:        old.ID,
					Seq:       old.Seq,
					CreatedAt: old.CreatedAt,
				})
			}
		}
		delivered = delivered[drop:]
	}
	if len(seen) > maxSeenMessages {
		seen = seen[len(seen)-maxSeenMessages:]
	}
	return delivered, seen
}

func maxSeenSeq(seen []cluster.WorkerMessageReceipt) int64 {
	var best int64
	for _, rcpt := range seen {
		if rcpt.Seq > best {
			best = rcpt.Seq
		}
	}
	return best
}

// Watch returns the run's current state and a channel that closes when it changes.
func (m *Manager) Watch(id string) (v1.Run, <-chan struct{}, error) {
	if m.legacy {
		if err := m.loadLegacy(); err != nil {
			return v1.Run{}, nil, err
		}
		m.mu.Lock()
		defer m.mu.Unlock()
		e, ok := m.runs[id]
		if !ok {
			return v1.Run{}, nil, checkout.ErrNoRun
		}
		return workerToRun(e.worker), e.changed, nil
	}
	ctx, cancel := context.WithTimeout(m.ctx, storeTimeout)
	defer cancel()
	w, err := m.workers.Get(ctx, id)
	if err != nil {
		if cluster.IsNotFound(err) {
			return v1.Run{}, nil, checkout.ErrNoRun
		}
		return v1.Run{}, nil, fmt.Errorf("read worker %s: %w", id, err)
	}
	e := m.syncEntry(w)
	m.mu.Lock()
	run, ch := workerToRun(e.worker), e.changed
	m.mu.Unlock()
	if !m.isLeader.Load() {
		m.ensureWatcherSync()
	}
	return run, ch, nil
}

func (m *Manager) ensureWatcherSync() {
	if !m.watchSync.CompareAndSwap(false, true) {
		return
	}
	m.wg.Go(func() {
		defer m.watchSync.Store(false)
		for pause(m.ctx, m.poll) {
			if m.isLeader.Load() || !m.hasActiveEntries() {
				continue
			}
			before := m.snapshotEntries()
			ctx, cancel := context.WithTimeout(m.ctx, storeTimeout)
			items, err := m.workers.List(ctx)
			cancel()
			if err != nil {
				continue
			}
			seen := make(map[string]bool, len(items))
			for i := range items {
				seen[items[i].Metadata.Name] = true
				m.syncEntry(items[i])
			}
			m.pruneDeleted(before, seen)
		}
	})
}

func (m *Manager) hasActiveEntries() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, e := range m.runs {
		if !workerToRun(e.worker).Finished() {
			return true
		}
	}
	return false
}

// List returns every run, newest first, without output. Non-empty externalRef
// keeps only runs carrying that reference.
func (m *Manager) List(externalRef string) ([]v1.Run, error) {
	if m.legacy {
		if err := m.loadLegacy(); err != nil {
			return nil, err
		}
		m.mu.Lock()
		items := make([]cluster.Worker, 0, len(m.runs))
		for _, e := range m.runs {
			items = append(items, e.worker)
		}
		m.mu.Unlock()
		return filterAndSortRuns(items, externalRef), nil
	}
	ctx, cancel := context.WithTimeout(m.ctx, storeTimeout)
	defer cancel()
	items, err := m.workers.List(ctx)
	if err != nil {
		return nil, fmt.Errorf("list workers: %w", err)
	}
	return filterAndSortRuns(items, externalRef), nil
}

func filterAndSortRuns(items []cluster.Worker, externalRef string) []v1.Run {
	out := make([]v1.Run, 0, len(items))
	for i := range items {
		r := workerToRun(items[i])
		if externalRef != "" && r.ExternalRef != externalRef {
			continue
		}
		r.Output = ""
		out = append(out, r)
	}
	slices.SortFunc(out, func(a, b v1.Run) int {
		return cmp.Or(b.CreatedAt.Compare(a.CreatedAt), cmp.Compare(a.ID, b.ID))
	})
	return out
}

// Delete stops a run and destroys its sandbox and Worker resource, and its
// volume unless keep. A kept volume goes on answering for the run's transcript
// until the run is deleted without keep.
func (m *Manager) Delete(id string, keep bool) error {
	if m.legacy {
		if err := m.loadLegacy(); err != nil {
			return err
		}
	}
	if keep && (m.legacy || m.ops.KeepVolume == nil) {
		return &checkout.InvalidError{Reason: "this server cannot keep a run's volume"}
	}
	e, err := m.entryForDelete(id)
	if errors.Is(err, checkout.ErrNoRun) {
		return m.deleteKept(id, keep)
	}
	if err != nil {
		return err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if keep {
		if err := m.keepVolume(id); err != nil {
			return err
		}
	}
	if err := m.destroyResources(id, keep); err != nil {
		return err
	}
	e.cancel()
	m.reader.Forget(id)
	m.mu.Lock()
	if m.runs[id] == e {
		delete(m.runs, id)
		close(e.changed)
	}
	m.mu.Unlock()
	m.looks.forget()
	m.kept.forget()
	return nil
}

// keepVolume writes the tombstone on a run's volume, before anything of the run
// goes, so that a delete that stops half way can be asked again.
func (m *Manager) keepVolume(id string) error {
	ctx, cancel := context.WithTimeout(m.ctx, storeTimeout)
	defer cancel()
	w, err := m.workers.Get(ctx, id)
	if cluster.IsNotFound(err) && m.isKept(id) {
		return nil // another delete kept it first
	}
	if err != nil {
		return fmt.Errorf("read worker %s: %w", id, err)
	}
	tombstone, err := json.Marshal(newKeptWorker(w))
	if err != nil {
		return fmt.Errorf("record the run: %w", err)
	}
	if err := m.ops.KeepVolume(id, tombstone); err != nil {
		if cluster.IsNotFound(err) {
			return &checkout.ConflictError{Reason: "run " + id + " has no volume to keep yet"}
		}
		return fmt.Errorf("keep the volume of %s: %w", id, err)
	}
	return nil
}

// isKept says whether a run's volume carries a tombstone.
func (m *Manager) isKept(id string) bool {
	tombstone, err := m.ops.KeptVolume(id)
	if err != nil {
		log.Warn("could not look for a kept volume", "run", id, "err", err)
	}
	return len(tombstone) > 0
}

// deleteKept deletes what is left of an already deleted run.
func (m *Manager) deleteKept(id string, keep bool) error {
	if m.ops.KeptVolume == nil {
		return checkout.ErrNoRun
	}
	tombstone, err := m.ops.KeptVolume(id)
	if err != nil {
		return fmt.Errorf("look for a kept volume %s: %w", id, err)
	}
	if tombstone == nil {
		return checkout.ErrNoRun
	}
	if keep {
		return nil
	}
	if err := m.destroyVolume(id); err != nil {
		return err
	}
	m.kept.forget()
	return nil
}

// destroyVolume deletes a run's volume, and first the reader that may hold it.
func (m *Manager) destroyVolume(id string) error {
	if m.ops.DeleteTranscriptReader != nil {
		if err := m.ops.DeleteTranscriptReader(id); err != nil && !cluster.IsNotFound(err) {
			return fmt.Errorf("delete the transcript reader of %s: %w", id, err)
		}
	}
	if err := m.ops.DeleteVolume(id); err != nil && !cluster.IsNotFound(err) {
		return fmt.Errorf("delete the volume of %s: %w", id, err)
	}
	m.transcripts.forget(id)
	return nil
}

func (m *Manager) entryForDelete(id string) (*entry, error) {
	m.mu.Lock()
	e, ok := m.runs[id]
	m.mu.Unlock()
	if ok {
		return e, nil
	}
	if m.legacy {
		return nil, checkout.ErrNoRun
	}
	ctx, cancel := context.WithTimeout(m.ctx, storeTimeout)
	defer cancel()
	w, err := m.workers.Get(ctx, id)
	if err != nil {
		if cluster.IsNotFound(err) {
			return nil, checkout.ErrNoRun
		}
		return nil, fmt.Errorf("read worker %s: %w", id, err)
	}
	return m.syncEntry(w), nil
}

func (m *Manager) destroyResources(id string, keep bool) error {
	sandbox, err := m.ops.SandboxOn(id)
	if err != nil {
		return fmt.Errorf("find the sandbox of %s: %w", id, err)
	}
	if sandbox != "" {
		if err := m.ops.DeleteSandbox(sandbox); err != nil {
			return fmt.Errorf("delete the sandbox of %s: %w", id, err)
		}
	}
	if !keep {
		if err := m.destroyVolume(id); err != nil {
			return err
		}
	}
	ctx, cancel := context.WithTimeout(m.ctx, storeTimeout)
	defer cancel()
	// The token goes first: a retry starts from the Worker.
	if m.ops.DeleteLinkToken != nil {
		if err := m.ops.DeleteLinkToken(ctx, id); err != nil && !cluster.IsNotFound(err) {
			return fmt.Errorf("delete worker link token %s: %w", id, err)
		}
	}
	if err := m.workers.Delete(ctx, id); err != nil && !cluster.IsNotFound(err) {
		return fmt.Errorf("delete worker %s: %w", id, err)
	}
	return nil
}

func (m *Manager) taskForSpec(spec cluster.WorkerSpec) (task, error) {
	template, err := m.ops.PoolTemplate(spec.Pool)
	if err != nil {
		return task{}, fmt.Errorf("pool %s: %w", spec.Pool, err)
	}
	if spec.Resident {
		worker, model, err := residentLaunch(spec.Pool, template, spec.Model)
		if err != nil {
			return task{}, err
		}
		return task{template: template, model: model, prompt: spec.Prompt, resident: true, worker: worker}, nil
	}
	command, ok := checkout.TaskCommand(checkout.ForPool(spec.Pool, template, "").Command, spec.Model)
	if !ok {
		return task{}, &checkout.InvalidError{Reason: "pool " + spec.Pool + " has no coding agent that can run a task"}
	}
	return task{template: template, command: command, prompt: spec.Prompt}, nil
}

func (m *Manager) fetchWorker(ctx context.Context, id string) (cluster.Worker, bool) {
	w, err := m.workers.Get(ctx, id)
	if err != nil {
		return cluster.Worker{}, false
	}
	return w, true
}

func (m *Manager) syncEntry(w cluster.Worker) *entry {
	m.mu.Lock()
	defer m.mu.Unlock()
	e, ok := m.runs[w.Metadata.Name]
	if !ok {
		ctx, cancel := context.WithCancel(m.ctx)
		e = &entry{
			id:      w.Metadata.Name,
			worker:  w,
			changed: make(chan struct{}),
			inboxCh: make(chan struct{}, 1),
			ctx:     ctx,
			cancel:  cancel,
		}
		m.runs[w.Metadata.Name] = e
		return e
	}
	if isOlderVersion(e.worker.Metadata.ResourceVersion, w.Metadata.ResourceVersion) {
		return e
	}
	if workerStateChanged(e.worker, w) {
		e.worker = w
		close(e.changed)
		e.changed = make(chan struct{})
	} else {
		e.worker = w
	}
	return e
}

func isOlderVersion(have, candidate string) bool {
	if have == "" || candidate == "" {
		return false
	}
	h, errH := strconv.ParseUint(have, 10, 64)
	c, errC := strconv.ParseUint(candidate, 10, 64)
	return errH == nil && errC == nil && c < h
}

func workerStateChanged(old, cur cluster.Worker) bool {
	if old.Metadata.ResourceVersion != "" && cur.Metadata.ResourceVersion != "" {
		return old.Metadata.ResourceVersion != cur.Metadata.ResourceVersion
	}
	return !reflect.DeepEqual(old.Status, cur.Status) || len(old.Inbox) != len(cur.Inbox)
}

func (m *Manager) snapshotEntries() map[string]*entry {
	m.mu.Lock()
	defer m.mu.Unlock()
	snap := make(map[string]*entry, len(m.runs))
	maps.Copy(snap, m.runs)
	return snap
}

func (m *Manager) pruneDeleted(before map[string]*entry, seen map[string]bool) {
	var pruned []string
	m.mu.Lock()
	for id, orig := range before {
		if seen[id] {
			continue
		}
		cur, ok := m.runs[id]
		if !ok || cur != orig {
			continue
		}
		cur.cancel()
		delete(m.runs, id)
		close(cur.changed)
		pruned = append(pruned, id)
	}
	m.mu.Unlock()
	for _, id := range pruned {
		m.reader.Forget(id)
	}
}

func (m *Manager) update(ctx context.Context, e *entry, change func(*cluster.WorkerStatus)) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	return m.updateLocked(ctx, e, change)
}

func (m *Manager) updateLocked(ctx context.Context, e *entry, change func(*cluster.WorkerStatus)) error {
	if err := e.ctx.Err(); err != nil {
		return fmt.Errorf("worker %s stopped: %w", e.id, err)
	}
	m.mu.Lock()
	st := e.worker.Status
	rv := e.worker.Metadata.ResourceVersion
	m.mu.Unlock()

	change(&st)
	st.UpdatedAt = time.Now().UTC()

	writeCtx, cancel := context.WithTimeout(ctx, storeTimeout)
	defer cancel()
	updated, err := m.workers.UpdateStatus(writeCtx, e.id, rv, st)
	if err != nil {
		log.Warn("could not record worker status", "run", e.id, "state", st.State, "err", err)
		if cluster.IsConflict(err) {
			if fresh, getErr := m.workers.Get(writeCtx, e.id); getErr == nil {
				m.syncEntry(fresh)
			}
		}
		return fmt.Errorf("update worker %s status: %w", e.id, err)
	}
	return m.commitUpdatedWorker(e, updated, st)
}

func (m *Manager) commitUpdatedWorker(e *entry, updated cluster.Worker, st cluster.WorkerStatus) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := e.ctx.Err(); err != nil {
		return fmt.Errorf("worker %s stopped: %w", e.id, err)
	}
	if updated.Metadata.Name != "" {
		if isOlderVersion(e.worker.Metadata.ResourceVersion, updated.Metadata.ResourceVersion) {
			return nil
		}
		e.worker = updated
	} else {
		e.worker.Status = st
	}
	close(e.changed)
	e.changed = make(chan struct{})
	return nil
}

func (m *Manager) fail(ctx context.Context, e *entry, why string) error {
	return m.update(ctx, e, func(st *cluster.WorkerStatus) { st.State, st.Error = v1.RunFailed, why })
}

// Close stops leader election, driving, and watching, and waits until ctx ends.
func (m *Manager) Close(ctx context.Context) {
	m.cancel()
	m.mu.Lock()
	for _, e := range m.runs {
		close(e.changed)
		e.changed = make(chan struct{})
	}
	m.mu.Unlock()
	done := make(chan struct{})
	go func() { m.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-ctx.Done():
	}
}

func newWorkerObject(req v1.RunRequest) (cluster.Worker, error) {
	id, err := deriveWorkerID(req)
	if err != nil {
		return cluster.Worker{}, err
	}
	req.TimeoutSeconds = cmp.Or(req.TimeoutSeconds, v1.DefaultRunSeconds)
	raw, err := json.Marshal(req)
	if err != nil {
		return cluster.Worker{}, fmt.Errorf("record the request: %w", err)
	}
	digest := sha256.Sum256(raw)
	now := time.Now().UTC()
	return cluster.Worker{
		Metadata: cluster.WorkerMetadata{Name: id},
		Spec: cluster.WorkerSpec{
			Parent:         req.Parent,
			Name:           req.Name,
			Source:         req.Source,
			Prompt:         req.Prompt,
			Pool:           req.Pool,
			Model:          req.Model,
			ExternalRef:    req.ExternalRef,
			IdempotencyKey: req.IdempotencyKey,
			TimeoutSeconds: req.TimeoutSeconds,
			Resident:       req.Resident,
			Digest:         hex.EncodeToString(digest[:]),
		},
		Status: cluster.WorkerStatus{
			State:     v1.RunQueued,
			CreatedAt: now,
			UpdatedAt: now,
		},
	}, nil
}

func deriveWorkerID(req v1.RunRequest) (string, error) {
	if req.Parent != "" && req.Name != "" {
		return workerName(req.Parent, req.Name), nil
	}
	var sum [8]byte
	if req.IdempotencyKey != "" {
		full := sha256.Sum256([]byte(req.IdempotencyKey))
		copy(sum[:], full[:])
	} else if _, err := rand.Read(sum[:]); err != nil {
		return "", fmt.Errorf("generate run id: %w", err)
	}
	return "run-" + hex.EncodeToString(sum[:]), nil
}

// workerName builds a deterministic DNS-1123 name <= 63 chars from parent and name.
func workerName(parent, name string) string {
	sum := sha256.Sum256([]byte(parent + "\x00" + name))
	suffix := "-" + hex.EncodeToString(sum[:4])
	label := v1.DNSLabel(parent + "-" + name)
	if label == "" {
		label = "worker"
	}
	prefix := "wk-" + label
	maxPrefix := 63 - len(suffix)
	if len(prefix) > maxPrefix {
		prefix = strings.TrimRight(prefix[:maxPrefix], "-")
	}
	return prefix + suffix
}

func workerToRun(w cluster.Worker) v1.Run {
	state := w.Status.State
	if state == "" {
		state = v1.RunQueued
	}
	if state == v1.RunWaiting && hasUndelivered(w) {
		state = v1.RunWorking
	}
	var question string
	if state == v1.RunWaiting {
		question = w.Status.Question
	}
	return v1.Run{
		ID:              w.Metadata.Name,
		State:           state,
		Source:          w.Spec.Source,
		Pool:            w.Spec.Pool,
		Model:           w.Spec.Model,
		ExternalRef:     w.Spec.ExternalRef,
		TimeoutSeconds:  w.Spec.TimeoutSeconds,
		Sandbox:         w.Status.Sandbox,
		ExitCode:        w.Status.ExitCode,
		Output:          w.Status.Output,
		Error:           w.Status.Error,
		CreatedAt:       w.Status.CreatedAt,
		UpdatedAt:       w.Status.UpdatedAt,
		StartedAt:       w.Status.StartedAt,
		Parent:          w.Spec.Parent,
		Name:            w.Spec.Name,
		Resident:        w.Spec.Resident,
		Turn:            w.Status.Turn,
		Question:        question,
		Report:          w.Status.Report,
		Progress:        w.Status.Progress,
		Branch:          w.Status.Branch,
		DiffStat:        w.Status.DiffStat,
		Node:            w.Status.Node,
		ResourceVersion: w.Metadata.ResourceVersion,
		UID:             w.Metadata.UID,
	}
}

func inboxToRunMessage(msg cluster.WorkerInboxMessage) v1.RunMessage {
	return v1.RunMessage{
		Seq:       msg.Seq,
		ID:        msg.ID,
		Text:      msg.Text,
		CreatedAt: msg.CreatedAt,
	}
}

func maxInboxSeq(inbox []cluster.WorkerInboxMessage) int64 {
	var best int64
	for _, msg := range inbox {
		if msg.Seq > best {
			best = msg.Seq
		}
	}
	return best
}

func hasUndelivered(w cluster.Worker) bool {
	return maxInboxSeq(w.Inbox) > w.Status.DeliveredSeq
}

func undeliveredMessages(w cluster.Worker) []cluster.WorkerInboxMessage {
	var out []cluster.WorkerInboxMessage
	for _, msg := range w.Inbox {
		if msg.Seq > w.Status.DeliveredSeq {
			out = append(out, msg)
		}
	}
	return out
}

func signalChannel(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

// pause waits d, and says whether ctx is still live.
func pause(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}
