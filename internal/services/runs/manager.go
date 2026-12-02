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
	leadWG.Go(func() { m.reconcileLoop(leadCtx) })
	defer func() {
		m.isLeader.Store(false)
		leadCancel()
		leadWG.Wait()
		relCtx, relCancel := context.WithTimeout(context.Background(), releaseTimeout)
		if err := m.lease.Release(relCtx, workerLeaseName, m.holder); err != nil {
			log.Debug("could not release worker controller lease", "err", err)
		}
		relCancel()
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

func (m *Manager) reconcileLoop(leadCtx context.Context) {
	for {
		m.reconcileOnce(leadCtx)
		if !waitPollOrInbox(leadCtx, m.poll, m.kick) {
			return
		}
	}
}

func (m *Manager) reconcileOnce(leadCtx context.Context) {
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
			m.scheduleWorker(leadCtx, e)
		}
	}
	m.pruneDeleted(seen)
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

func (m *Manager) scheduleWorker(leadCtx context.Context, e *entry) {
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
	m.wg.Go(func() { m.reconcileWorker(leadCtx, id) })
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
			m.scheduleWorker(m.ctx, e)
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
	if m.legacy {
		return m.createLegacy(req)
	}
	return m.createWorker(req)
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
	m.scheduleWorker(m.ctx, e)
	return workerToRun(created), nil
}

func (m *Manager) createWorker(req v1.RunRequest) (v1.Run, error) {
	w, err := newWorkerObject(req)
	if err != nil {
		return v1.Run{}, err
	}
	if _, err := m.taskForSpec(w.Spec); err != nil {
		return v1.Run{}, err
	}
	ctx, cancel := context.WithTimeout(m.ctx, storeTimeout)
	defer cancel()
	created, ok, err := m.workers.Create(ctx, w)
	if err != nil {
		return v1.Run{}, fmt.Errorf("create worker %s: %w", w.Metadata.Name, err)
	}
	if !ok {
		return m.resolveExistingWorker(ctx, w)
	}
	m.syncEntry(created)
	signalChannel(m.kick)
	return workerToRun(created), nil
}

func (m *Manager) resolveExistingWorker(ctx context.Context, want cluster.Worker) (v1.Run, error) {
	existing, err := m.workers.Get(ctx, want.Metadata.Name)
	if err != nil {
		if cluster.IsNotFound(err) {
			return v1.Run{}, &checkout.ConflictError{Reason: "run " + want.Metadata.Name + " is still being deleted; try again"}
		}
		return v1.Run{}, fmt.Errorf("read existing worker %s: %w", want.Metadata.Name, err)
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
		w, err := m.workers.Get(ctx, id)
		if err != nil {
			if cluster.IsNotFound(err) {
				return v1.RunMessage{}, checkout.ErrNoRun
			}
			return v1.RunMessage{}, fmt.Errorf("read worker %s: %w", id, err)
		}
		if err := messageAllowed(w); err != nil {
			return v1.RunMessage{}, err
		}
		if existing, ok := findInboxByID(w.Inbox, req.ID); ok {
			return inboxToRunMessage(existing), nil
		}
		nextMsg, nextInbox := buildNextInbox(w, req)
		updated, err := m.workers.PatchInbox(ctx, id, w.Metadata.ResourceVersion, nextInbox)
		if err != nil {
			if cluster.IsConflict(err) {
				continue
			}
			return v1.RunMessage{}, fmt.Errorf("append message to %s: %w", id, err)
		}
		e := m.syncEntry(updated)
		signalChannel(e.inboxCh)
		signalChannel(m.kick)
		return inboxToRunMessage(nextMsg), nil
	}
	return v1.RunMessage{}, &checkout.ConflictError{Reason: "concurrent inbox updates; retry the message"}
}

func messageAllowed(w cluster.Worker) error {
	if !w.Spec.Resident {
		return &checkout.InvalidError{Reason: "only resident workers accept messages"}
	}
	if w.Status.State == v1.RunDone || w.Status.State == v1.RunFailed {
		return &checkout.ConflictError{Reason: "worker " + w.Metadata.Name + " has already finished"}
	}
	return nil
}

func findInboxByID(inbox []cluster.WorkerInboxMessage, id string) (cluster.WorkerInboxMessage, bool) {
	if id == "" {
		return cluster.WorkerInboxMessage{}, false
	}
	for _, msg := range inbox {
		if msg.ID == id {
			return msg, true
		}
	}
	return cluster.WorkerInboxMessage{}, false
}

func buildNextInbox(w cluster.Worker, req v1.RunMessageRequest) (msg cluster.WorkerInboxMessage, inbox []cluster.WorkerInboxMessage) {
	nextSeq := max(maxInboxSeq(w.Inbox), w.Status.DeliveredSeq) + 1
	msg = cluster.WorkerInboxMessage{
		Seq:       nextSeq,
		ID:        req.ID,
		Text:      req.Text,
		CreatedAt: time.Now().UTC(),
	}
	inbox = make([]cluster.WorkerInboxMessage, 0, len(w.Inbox)+1)
	inbox = append(inbox, w.Inbox...)
	inbox = append(inbox, msg)
	if len(inbox) > maxInboxMessages {
		inbox = inbox[len(inbox)-maxInboxMessages:]
	}
	return msg, inbox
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
			m.pruneDeleted(seen)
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
	return m.ListFiltered(externalRef, "")
}

// ListFiltered returns runs filtered by externalRef and parent, newest first,
// without output.
func (m *Manager) ListFiltered(externalRef, parent string) ([]v1.Run, error) {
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
		return filterAndSortRuns(items, externalRef, parent), nil
	}
	ctx, cancel := context.WithTimeout(m.ctx, storeTimeout)
	defer cancel()
	items, err := m.workers.List(ctx)
	if err != nil {
		return nil, fmt.Errorf("list workers: %w", err)
	}
	return filterAndSortRuns(items, externalRef, parent), nil
}

func filterAndSortRuns(items []cluster.Worker, externalRef, parent string) []v1.Run {
	out := make([]v1.Run, 0, len(items))
	for i := range items {
		r := workerToRun(items[i])
		if externalRef != "" && r.ExternalRef != externalRef {
			continue
		}
		if parent != "" && r.Parent != parent {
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

// Delete stops a run and destroys its sandbox, volume, and Worker resource.
func (m *Manager) Delete(id string) error {
	if m.legacy {
		if err := m.loadLegacy(); err != nil {
			return err
		}
	}
	e, err := m.entryForDelete(id)
	if err != nil {
		return err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if err := m.destroyResources(id); err != nil {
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

func (m *Manager) destroyResources(id string) error {
	sandbox, err := m.ops.SandboxOn(id)
	if err != nil {
		return fmt.Errorf("find the sandbox of %s: %w", id, err)
	}
	if sandbox != "" {
		if err := m.ops.DeleteSandbox(sandbox); err != nil {
			return fmt.Errorf("delete the sandbox of %s: %w", id, err)
		}
	}
	if err := m.ops.DeleteVolume(id); err != nil && !cluster.IsNotFound(err) {
		return fmt.Errorf("delete the volume of %s: %w", id, err)
	}
	ctx, cancel := context.WithTimeout(m.ctx, storeTimeout)
	defer cancel()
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
		model, err := residentLaunchModel(spec.Pool, template, spec.Model)
		if err != nil {
			return task{}, err
		}
		return task{template: template, model: model, prompt: spec.Prompt, resident: true}, nil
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

func (m *Manager) pruneDeleted(seen map[string]bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for id, e := range m.runs {
		if !seen[id] {
			e.cancel()
			delete(m.runs, id)
			close(e.changed)
		}
	}
}

func (m *Manager) update(ctx context.Context, e *entry, change func(*cluster.WorkerStatus)) {
	e.mu.Lock()
	defer e.mu.Unlock()
	m.updateLocked(ctx, e, change)
}

func (m *Manager) updateLocked(ctx context.Context, e *entry, change func(*cluster.WorkerStatus)) {
	if e.ctx.Err() != nil {
		return
	}
	m.mu.Lock()
	st := e.worker.Status
	m.mu.Unlock()

	change(&st)
	st.UpdatedAt = time.Now().UTC()

	writeCtx, cancel := context.WithTimeout(ctx, storeTimeout)
	defer cancel()
	updated, err := m.workers.UpdateStatus(writeCtx, e.id, st)
	if err != nil {
		log.Warn("could not record worker status", "run", e.id, "state", st.State, "err", err)
	}

	m.mu.Lock()
	if e.ctx.Err() != nil {
		m.mu.Unlock()
		return
	}
	if err == nil && updated.Metadata.Name != "" && !isOlderVersion(e.worker.Metadata.ResourceVersion, updated.Metadata.ResourceVersion) {
		e.worker = updated
	} else {
		e.worker.Status = st
	}
	close(e.changed)
	e.changed = make(chan struct{})
	m.mu.Unlock()
}

func (m *Manager) fail(ctx context.Context, e *entry, why string) {
	m.update(ctx, e, func(st *cluster.WorkerStatus) { st.State, st.Error = v1.RunFailed, why })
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
			TimeoutSeconds: cmp.Or(req.TimeoutSeconds, v1.DefaultRunSeconds),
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
	return v1.Run{
		ID:             w.Metadata.Name,
		State:          state,
		Source:         w.Spec.Source,
		Pool:           w.Spec.Pool,
		Model:          w.Spec.Model,
		ExternalRef:    w.Spec.ExternalRef,
		TimeoutSeconds: w.Spec.TimeoutSeconds,
		Sandbox:        w.Status.Sandbox,
		ExitCode:       w.Status.ExitCode,
		Output:         w.Status.Output,
		Error:          w.Status.Error,
		CreatedAt:      w.Status.CreatedAt,
		UpdatedAt:      w.Status.UpdatedAt,
		StartedAt:      w.Status.StartedAt,
		Parent:         w.Spec.Parent,
		Name:           w.Spec.Name,
		Resident:       w.Spec.Resident,
		Turn:           w.Status.Turn,
		Question:       w.Status.Question,
		Report:         w.Status.Report,
		Progress:       w.Status.Progress,
		Branch:         w.Status.Branch,
		DiffStat:       w.Status.DiffStat,
		Node:           w.Status.Node,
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
