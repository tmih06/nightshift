package runs

import (
	"context"
	"fmt"
	"reflect"
	"time"

	"charm.land/log/v2"

	v1 "github.com/tmih06/nightshift/api/v1"
	"github.com/tmih06/nightshift/internal/services/checkout"
	"github.com/tmih06/nightshift/internal/services/cluster"
)

const (
	// grace is how long past its timeout an agent has to leave a result.
	grace = 2 * time.Minute

	errTurnTimeout = "the agent left no result in time"
	errSandboxGone = "the sandbox is gone, and the run with it"
)

// task is what setup needs to launch a worker's agent.
type task struct {
	template string
	command  string
	model    string
	prompt   string
	resident bool
	// worker is how the agent hosts a resident worker; zero when not resident.
	worker checkout.Worker
}

// reconcileWorker drives one Worker from its current state until it finishes,
// becomes idle in waiting, or leadership/deletion stops it.
func (m *Manager) reconcileWorker(leadCtx context.Context, id string) {
	defer m.releaseActive(id)
	w, ok := m.fetchWorker(leadCtx, id)
	if !ok {
		return
	}
	e := m.syncEntry(w)
	wctx, cancel := mergeCancel(leadCtx, e.ctx)
	defer cancel()

	switch w.Status.State {
	case v1.RunDone, v1.RunFailed:
		return
	case v1.RunWaiting:
		if !w.Spec.Resident || !hasUndelivered(w) {
			return
		}
		m.watchResident(wctx, e)
		return
	case v1.RunWorking, v1.RunMoving:
		m.watchWorker(wctx, e, w.Spec.Resident)
		return
	default:
		if !m.driveSetup(wctx, e, w) {
			return
		}
		if m.shouldWatchEntry(e) {
			m.watchWorker(wctx, e, w.Spec.Resident)
		}
	}
}

func (m *Manager) shouldWatchEntry(e *entry) bool {
	m.mu.Lock()
	w := e.worker
	m.mu.Unlock()
	return shouldReconcile(w)
}

func (m *Manager) driveSetup(wctx context.Context, e *entry, w cluster.Worker) bool {
	if w.Spec.Prompt == "" {
		m.failUntilRecorded(wctx, e, "the server restarted before the agent started; delete the run and create it again")
		return false
	}
	select {
	case m.setup <- struct{}{}:
	case <-wctx.Done():
		return false
	}
	err := m.startWorker(wctx, e, w)
	<-m.setup
	if err != nil {
		if wctx.Err() == nil && !cluster.IsNotFound(err) {
			m.failUntilRecorded(wctx, e, err.Error())
		}
		return false
	}
	return wctx.Err() == nil
}

func (m *Manager) failUntilRecorded(wctx context.Context, e *entry, why string) {
	for {
		err := m.fail(wctx, e, why)
		if err == nil || wctx.Err() != nil || cluster.IsNotFound(err) {
			return
		}
		if m.entryFinished(e) {
			return
		}
		delay := m.poll
		if cluster.IsConflict(err) {
			delay = min(m.poll, 100*time.Millisecond)
		}
		if !pause(wctx, delay) {
			return
		}
	}
}

// startWorker clones, creates or adopts the sandbox, and launches the agent.
func (m *Manager) startWorker(wctx context.Context, e *entry, w cluster.Worker) error {
	t, err := m.taskForSpec(w.Spec)
	if err != nil {
		return err
	}
	dir := checkout.MountPath(w.Spec.Source.RepoName())
	var pod map[string]any
	if w.Status.Sandbox == "" {
		pod, err = m.prepareClone(wctx, e, w, t.template)
		if err != nil {
			return err
		}
	}
	sandbox, err := m.ensureSandbox(wctx, e, t.template, pod, dir)
	if err != nil || sandbox == "" {
		return err
	}
	if err := m.ops.WaitPod(sandbox, checkout.PodTimeout, nil); err != nil {
		return fmt.Errorf("start the sandbox: %w", err)
	}
	if err := wctx.Err(); err != nil {
		return fmt.Errorf("worker setup cancelled: %w", err)
	}
	if !m.legacy {
		handled, err := m.probeExistingAgent(wctx, e, t, sandbox, dir)
		if err != nil || handled {
			return err
		}
	}
	return m.launchWorker(wctx, e, t, sandbox, dir)
}

func (m *Manager) prepareClone(wctx context.Context, e *entry, w cluster.Worker, template string) (map[string]any, error) {
	id, source := w.Metadata.Name, w.Spec.Source
	if w.Status.State != v1.RunCloning {
		err := m.update(wctx, e, func(st *cluster.WorkerStatus) {
			st.State = v1.RunCloning
			st.Branch = branchOf(id, source)
		})
		if cluster.IsNotFound(err) {
			return nil, err
		}
	}
	pod, image, err := m.ops.TemplatePod(template)
	if err != nil {
		return nil, fmt.Errorf("read the template: %w", err)
	}
	if err := wctx.Err(); err != nil {
		return nil, fmt.Errorf("worker clone cancelled: %w", err)
	}
	if err := m.verifyWorkerExists(wctx, id); err != nil {
		return nil, err
	}
	cloned, err := m.ensureVolume(wctx, id, source)
	if err != nil {
		return pod, err
	}
	script := cloneScript(id, source)
	if cloned {
		// A sandbox that already holds the volume was made with what it needs,
		// and a job could not mount the volume beside it on every storage.
		if !w.Spec.Resident || m.findExistingSandbox(id) != "" {
			return pod, nil
		}
		// A volume cloned before resident workers kept their workdesk on it has
		// no state directory, and kubelet would make a missing one as root.
		script = "mkdir -p " + cluster.VolumeStateDir
	}
	if err := m.ops.Clone(id, image, script, checkout.CloneTimeout, nil); err != nil {
		return nil, fmt.Errorf("clone: %w", err)
	}
	return pod, nil
}

func (m *Manager) verifyWorkerExists(ctx context.Context, id string) error {
	if m.legacy {
		return nil
	}
	if _, err := m.workers.Get(ctx, id); err != nil {
		return fmt.Errorf("verify worker %s: %w", id, err)
	}
	return nil
}

func (m *Manager) ensureVolume(wctx context.Context, id string, source v1.RunSource) (cloned bool, err error) {
	if m.legacy {
		return false, nil
	}
	if m.ops.VolumeState != nil {
		exists, alreadyCloned, err := m.ops.VolumeState(id)
		if err != nil {
			return false, fmt.Errorf("check volume %s: %w", id, err)
		}
		if exists {
			// A Worker created as another was deleted keeping its volume must
			// not take over that volume.
			return alreadyCloned, m.refuseKeptName(id)
		}
	}
	if m.ops.CreateRunVolume == nil {
		return false, nil
	}
	created, err := m.ops.CreateRunVolume(id, source.RepoPath(), branchOf(id, source), nil)
	if err != nil {
		return false, fmt.Errorf("create volume %s: %w", id, err)
	}
	if !created {
		return false, nil
	}
	if vErr := m.verifyWorkerExists(wctx, id); cluster.IsNotFound(vErr) {
		m.cleanupOrphanedVolume(id)
		return false, vErr
	}
	return false, nil
}

func (m *Manager) ensureSandbox(wctx context.Context, e *entry, template string, pod map[string]any, dir string) (string, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if wctx.Err() != nil || stopped(e) {
		return "", nil
	}
	id := e.id
	if cur := m.entrySandbox(e); cur != "" {
		return cur, nil
	}
	if err := m.verifyWorkerExists(wctx, id); err != nil {
		if cluster.IsNotFound(err) {
			m.cleanupOrphanedVolume(id)
		}
		return "", err
	}
	if existing := m.findExistingSandbox(id); existing != "" {
		if err := m.recordStartingSandbox(wctx, e, existing); cluster.IsNotFound(err) {
			m.cleanupOrphanedResources(id, existing)
			return "", err
		}
		return existing, nil
	}
	pod, err := m.workerPod(e, template, pod)
	if err != nil {
		return "", err
	}
	name, err := m.ops.CreateSandbox(template, pod, id, dir)
	if err != nil {
		return "", fmt.Errorf("create the sandbox: %w", err)
	}
	if err := m.recordStartingSandbox(wctx, e, name); cluster.IsNotFound(err) {
		m.cleanupOrphanedResources(id, name)
		return "", err
	}
	return name, nil
}

// workerPod is the pod a worker runs in: its template's, and for a resident
// worker with the workdesk mounted from the volume, so a lost pod loses nothing.
func (m *Manager) workerPod(e *entry, template string, pod map[string]any) (map[string]any, error) {
	pod, err := m.resolveTemplatePod(template, pod)
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	resident := e.worker.Spec.Resident
	m.mu.Unlock()
	if !resident {
		return pod, nil
	}
	mounted, err := cluster.WithStateMount(pod, workdeskDir)
	if err != nil {
		return nil, fmt.Errorf("mount the workdesk: %w", err)
	}
	return mounted, nil
}

func (m *Manager) findExistingSandbox(id string) string {
	if m.legacy || m.ops.SandboxOn == nil {
		return ""
	}
	existing, err := m.ops.SandboxOn(id)
	if err != nil {
		return ""
	}
	return existing
}

func (m *Manager) resolveTemplatePod(template string, pod map[string]any) (map[string]any, error) {
	if pod != nil {
		return pod, nil
	}
	loaded, _, err := m.ops.TemplatePod(template)
	if err != nil {
		return nil, fmt.Errorf("read the template: %w", err)
	}
	return loaded, nil
}

func (m *Manager) recordStartingSandbox(wctx context.Context, e *entry, name string) error {
	return m.updateLocked(wctx, e, func(st *cluster.WorkerStatus) {
		st.State, st.Sandbox = v1.RunStarting, name
	})
}

func (m *Manager) cleanupOrphanedResources(id, sandbox string) {
	if sandbox != "" && m.ops.DeleteSandbox != nil {
		if err := m.ops.DeleteSandbox(sandbox); err != nil && !cluster.IsNotFound(err) {
			log.Warn("could not clean up sandbox after concurrent delete", "run", id, "sandbox", sandbox, "err", err)
		}
	}
	m.cleanupOrphanedVolume(id)
}

// cleanupOrphanedVolume deletes the volume of a Worker that went away during
// its setup, unless it was deleted keeping the volume.
func (m *Manager) cleanupOrphanedVolume(id string) {
	if m.ops.KeptVolume != nil {
		if tombstone, err := m.ops.KeptVolume(id); err != nil || tombstone != nil {
			if err != nil {
				log.Warn("leaving a volume that may be kept", "run", id, "err", err)
			}
			return
		}
	}
	if m.ops.DeleteVolume != nil {
		if err := m.ops.DeleteVolume(id); err != nil && !cluster.IsNotFound(err) {
			log.Warn("could not clean up volume after concurrent delete", "run", id, "err", err)
		}
	}
}

func (m *Manager) probeExistingAgent(wctx context.Context, e *entry, t task, sandbox, dir string) (bool, error) {
	if t.resident {
		return m.probeExistingResident(wctx, e, t.worker, sandbox, dir)
	}
	return m.probeExistingPlain(wctx, e, sandbox)
}

func (m *Manager) readPlainProbe(sandbox string) (status, bool) {
	out, err := m.ops.Exec(sandbox, nil, "sh", "-c", statusScript)
	if err != nil {
		log.Debug("pre-launch plain probe failed", "sandbox", sandbox, "err", err)
		return status{}, false
	}
	s, err := parseStatus(out)
	if err != nil || s.gone {
		return status{}, false
	}
	return s, true
}

func (m *Manager) probeExistingPlain(wctx context.Context, e *entry, sandbox string) (bool, error) {
	s, ok := m.readPlainProbe(sandbox)
	if !ok {
		return false, nil
	}
	if s.exited {
		err := m.recordLaunched(wctx, e, func(st *cluster.WorkerStatus) {
			st.Sandbox = sandbox
			finishStatus(st, s)
		})
		return true, err
	}
	m.mu.Lock()
	source := e.worker.Spec.Source
	m.mu.Unlock()
	node := m.lookupNode(sandbox)
	now := time.Now().UTC()
	err := m.recordLaunched(wctx, e, func(st *cluster.WorkerStatus) {
		st.State = v1.RunWorking
		st.Sandbox = sandbox
		setStartTimes(st, now)
		st.Branch = branchOf(e.id, source)
		if node != "" {
			st.Node = node
		}
	})
	return true, err
}

func (m *Manager) readResidentProbe(worker checkout.Worker, sandbox, dir string) (residentStatus, bool) {
	out, err := m.ops.Exec(sandbox, nil, "sh", "-c", residentStatusScript(worker, dir))
	if err != nil {
		log.Debug("pre-launch resident probe failed", "sandbox", sandbox, "err", err)
		return residentStatus{}, false
	}
	st, err := parseResidentStatus(out)
	if err != nil || st.gone || st.lost {
		return residentStatus{}, false
	}
	return st, true
}

func (m *Manager) probeExistingResident(wctx context.Context, e *entry, worker checkout.Worker, sandbox, dir string) (bool, error) {
	st, ok := m.readResidentProbe(worker, sandbox, dir)
	if !ok {
		return false, nil
	}
	if st.exited {
		err := m.recordLaunched(wctx, e, func(ws *cluster.WorkerStatus) {
			ws.Sandbox = sandbox
			finishStatus(ws, status{exited: true, code: st.code, output: st.output})
		})
		return true, err
	}
	m.mu.Lock()
	w := e.worker
	m.mu.Unlock()
	node := m.lookupNode(sandbox)
	now := time.Now().UTC()
	nextState := v1.RunWorking
	if st.waiting && st.lastSeq >= w.Status.DeliveredSeq && !hasUndelivered(w) {
		nextState = v1.RunWaiting
	}
	err := m.recordLaunched(wctx, e, func(ws *cluster.WorkerStatus) {
		ws.State = nextState
		ws.Sandbox = sandbox
		setStartTimes(ws, now)
		applyResidentFields(ws, st, node)
	})
	return true, err
}

func setStartTimes(st *cluster.WorkerStatus, now time.Time) {
	if st.StartedAt == nil {
		st.StartedAt = &now
	}
	if st.TurnStartedAt == nil {
		st.TurnStartedAt = &now
	}
}

// linkPlaceholder makes sure worker has a link token and returns what its
// sandbox sends in its place. It is empty when there is no token to be had: the
// worker then runs without a link and the controller execs.
func (m *Manager) linkPlaceholder(wctx context.Context, worker string) (string, error) {
	if m.ops.EnsureWorkerLinkToken == nil {
		return "", nil
	}
	ctx, cancel := context.WithTimeout(wctx, storeTimeout)
	defer cancel()
	token, err := m.ops.EnsureWorkerLinkToken(ctx, worker)
	if err != nil {
		if wctx.Err() != nil {
			return "", fmt.Errorf("create the link token: %w", err)
		}
		log.Warn("runs: the worker runs without a link", "worker", worker, "err", err)
		return "", nil
	}
	return v1.LinkPlaceholder(worker, token), nil
}

// agentPlace is where a worker's agent runs, and for how long a turn.
type agentPlace struct {
	sandbox, dir string
	seconds      int
}

// startAgent starts a worker's agent in its sandbox. A resident agent whose
// volume already holds a workdesk resumes it.
func (m *Manager) startAgent(wctx context.Context, id string, t task, at agentPlace) error {
	var script string
	if t.resident {
		placeholder, err := m.linkPlaceholder(wctx, id)
		if err != nil {
			return err
		}
		script = residentAgentScript(residentLaunchSpec{
			worker: t.worker, dir: at.dir, id: id, model: t.model,
			linkURL: linkURLPrefix + id, linkPlaceholder: placeholder,
		})
	} else {
		script = agentScript(t.command, at.dir, at.seconds)
	}
	if _, err := m.ops.Exec(at.sandbox, []byte(t.prompt), launchCommand(script, at.dir)...); err != nil {
		return fmt.Errorf("start the agent: %w", err)
	}
	return nil
}

// relaunch starts the agent again in a sandbox whose pod was replaced: the
// volume still holds its workdesk, so it carries on where it was. It says
// whether there is no more to watch.
func (m *Manager) relaunch(wctx context.Context, e *entry, w cluster.Worker, deadline time.Time) bool {
	t, err := m.taskForSpec(w.Spec)
	if err == nil {
		err = m.startAgent(wctx, e.id, t, agentPlace{
			sandbox: w.Status.Sandbox,
			dir:     checkout.MountPath(w.Spec.Source.RepoName()),
			seconds: w.Spec.TimeoutSeconds,
		})
	}
	if err != nil {
		log.Warn("could not restart a lost agent yet", "run", e.id, "err", err)
		return time.Now().After(deadline) && m.failOrGone(wctx, e, errSandboxGone)
	}
	log.Info("restarted the agent of a replaced pod", "run", e.id, "sandbox", w.Status.Sandbox)
	m.reader.Invalidate(e.id)
	now := time.Now().UTC()
	node := m.lookupNode(w.Status.Sandbox)
	err = m.update(wctx, e, func(st *cluster.WorkerStatus) {
		st.State, st.TurnStartedAt = v1.RunWorking, &now
		if node != "" {
			st.Node = node
		}
	})
	return cluster.IsNotFound(err)
}

func (m *Manager) launchWorker(wctx context.Context, e *entry, t task, sandbox, dir string) error {
	m.mu.Lock()
	id := e.id
	seconds := e.worker.Spec.TimeoutSeconds
	source := e.worker.Spec.Source
	m.mu.Unlock()

	if err := m.startAgent(wctx, id, t, agentPlace{sandbox: sandbox, dir: dir, seconds: seconds}); err != nil {
		return err
	}
	node := m.lookupNode(sandbox)
	now := time.Now().UTC()
	err := m.recordLaunched(wctx, e, func(st *cluster.WorkerStatus) {
		st.State = v1.RunWorking
		st.Sandbox = sandbox
		st.StartedAt = &now
		st.TurnStartedAt = &now
		st.Branch = branchOf(id, source)
		if node != "" {
			st.Node = node
		}
	})
	if cluster.IsNotFound(err) {
		m.cleanupOrphanedResources(id, sandbox)
	}
	return err
}

func (m *Manager) recordLaunched(wctx context.Context, e *entry, change func(*cluster.WorkerStatus)) error {
	err := m.update(wctx, e, change)
	if err == nil || !cluster.IsConflict(err) {
		return err
	}
	if !isSetupState(m.entryState(e)) {
		return nil
	}
	return m.update(wctx, e, change)
}

func isSetupState(state string) bool {
	return state == "" || state == v1.RunQueued || state == v1.RunCloning || state == v1.RunStarting
}

func (m *Manager) entrySandbox(e *entry) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return e.worker.Status.Sandbox
}

func (m *Manager) entryState(e *entry) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return e.worker.Status.State
}

func (m *Manager) entryFinished(e *entry) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return workerToRun(e.worker).Finished()
}

func (m *Manager) entryDeliveredSeq(e *entry) int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return e.worker.Status.DeliveredSeq
}

func (m *Manager) lookupNode(sandbox string) string {
	if m.ops.PodNode == nil || sandbox == "" {
		return ""
	}
	node, err := m.ops.PodNode(sandbox)
	if err != nil {
		return ""
	}
	return node
}

func (m *Manager) watchWorker(wctx context.Context, e *entry, resident bool) {
	if resident {
		m.watchResident(wctx, e)
		return
	}
	m.watchPlain(wctx, e)
}

func (m *Manager) watchPlain(wctx context.Context, e *entry) {
	m.mu.Lock()
	w := e.worker
	m.mu.Unlock()
	started := w.Status.CreatedAt
	if w.Status.StartedAt != nil {
		started = *w.Status.StartedAt
	}
	deadline := started.Add(time.Duration(w.Spec.TimeoutSeconds)*time.Second + grace)
	for pause(wctx, m.poll) {
		select {
		case m.look <- struct{}{}:
		case <-wctx.Done():
			return
		}
		ended := m.lookAtPlain(wctx, e, w.Metadata.Name, w.Status.Sandbox)
		<-m.look
		if ended {
			return
		}
		if time.Now().After(deadline) {
			if m.failOrGone(wctx, e, errTurnTimeout) {
				return
			}
		}
	}
}

func (m *Manager) lookAtPlain(wctx context.Context, e *entry, id, sandbox string) bool {
	var s status
	out, err := m.ops.Exec(sandbox, nil, "sh", "-c", statusScript)
	if err == nil {
		s, err = parseStatus(out)
	}
	if err != nil {
		if on, lookErr := m.ops.SandboxOn(id); lookErr != nil || on != "" {
			return false
		}
		s = status{gone: true}
	}
	switch {
	case s.gone:
		return m.failOrGone(wctx, e, errSandboxGone)
	case s.exited:
		err := m.update(wctx, e, func(st *cluster.WorkerStatus) { finishStatus(st, s) })
		return err == nil || cluster.IsNotFound(err)
	default:
		return false
	}
}

func (m *Manager) failOrGone(wctx context.Context, e *entry, why string) bool {
	err := m.fail(wctx, e, why)
	return err == nil || cluster.IsNotFound(err)
}

func (m *Manager) watchResident(wctx context.Context, e *entry) {
	if !m.deliverPendingInbox(wctx, e) {
		return
	}
	for waitPollOrInbox(wctx, m.poll, e.inboxCh) {
		if !m.deliverPendingInbox(wctx, e) {
			return
		}
		linked, done := m.linkWatch(wctx, e)
		if !linked {
			var err error
			done, err = m.pollResidentOnce(wctx, e, m.turnDeadlineFor(e))
			done = done || err != nil
		}
		if done {
			return
		}
	}
}

// deliverPendingInbox hands a quiet-linked worker its new messages. It is false
// when there is no longer a worker to watch.
func (m *Manager) deliverPendingInbox(wctx context.Context, e *entry) (ok bool) {
	id := e.id
	w, found := m.fetchWorker(wctx, id)
	if found && linkFresh(w) {
		m.syncEntry(w)
		return true
	}
	if !found {
		return false
	}
	e = m.syncEntry(w)
	pending := undeliveredMessages(w)
	if len(pending) == 0 {
		return true
	}
	payload, err := encodeControlMessages(pending)
	if err != nil {
		m.failUntilRecorded(wctx, e, err.Error())
		return false
	}
	if _, err := m.ops.Exec(w.Status.Sandbox, payload, "sh", "-c", deliverScript); err != nil {
		if on, lookErr := m.ops.SandboxOn(id); lookErr == nil && on == "" {
			m.failUntilRecorded(wctx, e, errSandboxGone)
			return false
		}
		return true
	}
	lastSeq := pending[len(pending)-1].Seq
	m.reader.Invalidate(id)
	return m.recordDeliveredInbox(wctx, e, lastSeq)
}

func (m *Manager) recordDeliveredInbox(wctx context.Context, e *entry, lastSeq int64) (ok bool) {
	now := time.Now().UTC()
	apply := func(st *cluster.WorkerStatus) {
		st.State = v1.RunWorking
		st.DeliveredSeq = lastSeq
		st.TurnStartedAt = &now
		st.Question = ""
	}
	err := m.update(wctx, e, apply)
	if err == nil {
		return true
	}
	if cluster.IsNotFound(err) {
		return false
	}
	if cluster.IsConflict(err) && !m.entryFinished(e) && m.entryDeliveredSeq(e) < lastSeq {
		if retryErr := m.update(wctx, e, apply); retryErr == nil {
			return true
		} else if cluster.IsNotFound(retryErr) {
			return false
		}
	}
	return true
}

func (m *Manager) pollResidentOnce(wctx context.Context, e *entry, deadline time.Time) (done bool, err error) {
	m.mu.Lock()
	w := e.worker
	m.mu.Unlock()
	id := w.Metadata.Name
	dir := checkout.MountPath(w.Spec.Source.RepoName())
	worker, known := checkout.WorkerForPool(w.Spec.Pool)
	if !known {
		return m.failOrGone(wctx, e, "pool "+w.Spec.Pool+" has no agent that runs as a resident worker"), nil
	}
	st, readErr := m.reader.Read(wctx, worker, id, w.Status.Sandbox, dir)
	if readErr != nil {
		if ctxErr := wctx.Err(); ctxErr != nil {
			return true, fmt.Errorf("poll cancelled: %w", ctxErr)
		}
		if on, lookErr := m.ops.SandboxOn(id); lookErr == nil && on == "" {
			return m.failOrGone(wctx, e, errSandboxGone), nil
		}
		if time.Now().After(deadline) {
			return m.failOrGone(wctx, e, errTurnTimeout), nil
		}
		return false, nil
	}
	return m.applyResidentStatus(wctx, e, w, st, deadline), nil
}

func (m *Manager) applyResidentStatus(wctx context.Context, e *entry, w cluster.Worker, st residentStatus, deadline time.Time) bool {
	if st.gone {
		return m.failOrGone(wctx, e, errSandboxGone)
	}
	if st.lost {
		return m.relaunch(wctx, e, w, deadline)
	}
	if st.exited {
		err := m.update(wctx, e, func(ws *cluster.WorkerStatus) {
			finishStatus(ws, status{exited: true, code: st.code, output: st.output})
		})
		return err == nil || cluster.IsNotFound(err)
	}
	if st.status == "unanswered" {
		why := st.errMsg
		if why == "" {
			why = "the resident worker ended unanswered"
		}
		return m.failOrGone(wctx, e, why)
	}
	node := m.resolveNode(w.Status.Node, w.Status.Sandbox)
	if st.waiting && st.lastSeq >= w.Status.DeliveredSeq {
		return m.applyResidentWaiting(wctx, e, st, node, deadline)
	}
	if residentFieldsChanged(w.Status, st, node) {
		if err := m.update(wctx, e, func(ws *cluster.WorkerStatus) { applyResidentFields(ws, st, node) }); cluster.IsNotFound(err) {
			return true
		}
	}
	if time.Now().After(deadline) {
		return m.failOrGone(wctx, e, errTurnTimeout)
	}
	return false
}

func (m *Manager) applyResidentWaiting(
	wctx context.Context,
	e *entry,
	st residentStatus,
	node string,
	deadline time.Time,
) bool {
	if fresh, ok := m.fetchWorker(wctx, e.id); ok && hasUndelivered(fresh) {
		m.syncEntry(fresh)
		if time.Now().After(deadline) {
			return m.failOrGone(wctx, e, errTurnTimeout)
		}
		return false
	}
	err := m.update(wctx, e, func(ws *cluster.WorkerStatus) {
		ws.State = v1.RunWaiting
		applyResidentFields(ws, st, node)
	})
	return err == nil || cluster.IsNotFound(err)
}

func (m *Manager) resolveNode(current, sandbox string) string {
	if current != "" {
		return current
	}
	return m.lookupNode(sandbox)
}

func applyResidentFields(ws *cluster.WorkerStatus, st residentStatus, node string) {
	if st.turn > 0 {
		ws.Turn = st.turn
	}
	ws.Question = st.question
	if st.report != "" {
		ws.Report = st.report
	}
	if st.progress != nil {
		ws.Progress = st.progress
	}
	if st.branch != "" {
		ws.Branch = st.branch
	}
	ws.DiffStat = st.diffStat
	if node != "" {
		ws.Node = node
	}
}

func residentFieldsChanged(cur cluster.WorkerStatus, st residentStatus, node string) bool {
	if st.turn > 0 && st.turn != cur.Turn {
		return true
	}
	if st.branch != "" && st.branch != cur.Branch {
		return true
	}
	if st.diffStat != cur.DiffStat || (node != "" && node != cur.Node) {
		return true
	}
	return st.progress != nil && !reflect.DeepEqual(cur.Progress, st.progress)
}

func (m *Manager) turnDeadlineFor(e *entry) time.Time {
	m.mu.Lock()
	defer m.mu.Unlock()
	var started time.Time
	switch {
	case e.worker.Status.TurnStartedAt != nil:
		started = *e.worker.Status.TurnStartedAt
	case e.worker.Status.StartedAt != nil:
		started = *e.worker.Status.StartedAt
	case !e.worker.Status.CreatedAt.IsZero():
		started = e.worker.Status.CreatedAt
	default:
		started = time.Now().UTC()
	}
	return started.Add(time.Duration(e.worker.Spec.TimeoutSeconds)*time.Second + grace)
}

func waitPollOrInbox(ctx context.Context, d time.Duration, inboxCh <-chan struct{}) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-inboxCh:
		return true
	case <-ctx.Done():
		return false
	}
}

func mergeCancel(a, b context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(a)
	stop := context.AfterFunc(b, cancel)
	return ctx, func() {
		stop()
		cancel()
	}
}

func stopped(e *entry) bool { return e.ctx.Err() != nil }

func finishStatus(st *cluster.WorkerStatus, s status) {
	code := s.code
	st.State, st.ExitCode, st.Output = v1.RunDone, &code, s.output
	switch code {
	case 0:
	case 124:
		st.State, st.Error = v1.RunFailed, "the agent ran out of time"
	default:
		st.State, st.Error = v1.RunFailed, fmt.Sprintf("the agent exited with status %d", code)
	}
}
