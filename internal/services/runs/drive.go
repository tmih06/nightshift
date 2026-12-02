package runs

import (
	"context"
	"fmt"
	"reflect"
	"time"

	v1 "github.com/tmih06/nightshift/api/v1"
	"github.com/tmih06/nightshift/internal/services/checkout"
	"github.com/tmih06/nightshift/internal/services/cluster"
)

// grace is how long past its timeout an agent has to leave a result.
const grace = 2 * time.Minute

// task is what setup needs to launch a worker's agent.
type task struct {
	template string
	command  string
	model    string
	prompt   string
	resident bool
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
		m.watchWorker(wctx, e, w.Spec.Resident)
	}
}

func (m *Manager) driveSetup(wctx context.Context, e *entry, w cluster.Worker) bool {
	if w.Spec.Prompt == "" {
		m.fail(wctx, e, "the server restarted before the agent started; delete the run and create it again")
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
		if wctx.Err() == nil {
			m.fail(wctx, e, err.Error())
		}
		return false
	}
	return wctx.Err() == nil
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
	return m.launchWorker(wctx, e, t, sandbox, dir)
}

func (m *Manager) prepareClone(wctx context.Context, e *entry, w cluster.Worker, template string) (map[string]any, error) {
	id, source := w.Metadata.Name, w.Spec.Source
	if w.Status.State != v1.RunCloning {
		m.update(wctx, e, func(st *cluster.WorkerStatus) {
			st.State = v1.RunCloning
			st.Branch = branchOf(id, source)
		})
	}
	pod, image, err := m.ops.TemplatePod(template)
	if err != nil {
		return nil, fmt.Errorf("read the template: %w", err)
	}
	if err := wctx.Err(); err != nil {
		return nil, fmt.Errorf("worker clone cancelled: %w", err)
	}
	cloned, err := m.ensureVolume(id, source)
	if err != nil {
		return nil, err
	}
	if cloned {
		return pod, nil
	}
	if err := m.ops.Clone(id, image, cloneScript(id, source), checkout.CloneTimeout, nil); err != nil {
		return nil, fmt.Errorf("clone: %w", err)
	}
	return pod, nil
}

func (m *Manager) ensureVolume(id string, source v1.RunSource) (cloned bool, err error) {
	if m.legacy {
		return false, nil
	}
	if m.ops.VolumeState != nil {
		exists, alreadyCloned, err := m.ops.VolumeState(id)
		if err != nil {
			return false, fmt.Errorf("check volume %s: %w", id, err)
		}
		if exists {
			return alreadyCloned, nil
		}
	}
	if m.ops.CreateRunVolume != nil {
		if _, err := m.ops.CreateRunVolume(id, source.RepoPath(), branchOf(id, source), nil); err != nil {
			return false, fmt.Errorf("create volume %s: %w", id, err)
		}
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
	m.mu.Lock()
	cur := e.worker.Status.Sandbox
	m.mu.Unlock()
	if cur != "" {
		return cur, nil
	}
	if !m.legacy && m.ops.SandboxOn != nil {
		if existing, err := m.ops.SandboxOn(id); err == nil && existing != "" {
			m.updateLocked(wctx, e, func(st *cluster.WorkerStatus) { st.State, st.Sandbox = v1.RunStarting, existing })
			return existing, nil
		}
	}
	if pod == nil {
		var err error
		pod, _, err = m.ops.TemplatePod(template)
		if err != nil {
			return "", fmt.Errorf("read the template: %w", err)
		}
	}
	name, err := m.ops.CreateSandbox(template, pod, id, dir)
	if err != nil {
		return "", fmt.Errorf("create the sandbox: %w", err)
	}
	m.updateLocked(wctx, e, func(st *cluster.WorkerStatus) { st.State, st.Sandbox = v1.RunStarting, name })
	return name, nil
}

func (m *Manager) launchWorker(wctx context.Context, e *entry, t task, sandbox, dir string) error {
	m.mu.Lock()
	id := e.id
	seconds := e.worker.Spec.TimeoutSeconds
	source := e.worker.Spec.Source
	m.mu.Unlock()

	var script string
	if t.resident {
		script = residentAgentScript(dir, id, t.model)
	} else {
		script = agentScript(t.command, dir, seconds)
	}
	if _, err := m.ops.Exec(sandbox, []byte(t.prompt), launchCommand(script, dir)...); err != nil {
		return fmt.Errorf("start the agent: %w", err)
	}
	node := m.lookupNode(sandbox)
	now := time.Now().UTC()
	m.update(wctx, e, func(st *cluster.WorkerStatus) {
		st.State = v1.RunWorking
		st.StartedAt = &now
		st.Branch = branchOf(id, source)
		if node != "" {
			st.Node = node
		}
	})
	return nil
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
			m.fail(wctx, e, "the agent left no result in time")
			return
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
		m.fail(wctx, e, "the sandbox is gone, and the run with it")
	case s.exited:
		m.update(wctx, e, func(st *cluster.WorkerStatus) { finishStatus(st, s) })
	default:
		return false
	}
	return true
}

func (m *Manager) watchResident(wctx context.Context, e *entry) {
	turnDeadline := m.turnDeadlineFor(e)
	if delivered, ok := m.deliverPendingInbox(wctx, e); !ok {
		return
	} else if delivered {
		turnDeadline = m.freshTurnDeadline(e)
	}

	for {
		if !waitPollOrInbox(wctx, m.poll, e.inboxCh) {
			return
		}
		if delivered, ok := m.deliverPendingInbox(wctx, e); !ok {
			return
		} else if delivered {
			turnDeadline = m.freshTurnDeadline(e)
		}
		done, err := m.pollResidentOnce(wctx, e, turnDeadline)
		if err != nil || done {
			return
		}
	}
}

func (m *Manager) deliverPendingInbox(wctx context.Context, e *entry) (delivered, ok bool) {
	id := e.id
	w, found := m.fetchWorker(wctx, id)
	if !found {
		return false, false
	}
	e = m.syncEntry(w)
	pending := undeliveredMessages(w)
	if len(pending) == 0 {
		return false, true
	}
	payload, err := encodeControlMessages(pending)
	if err != nil {
		m.fail(wctx, e, err.Error())
		return false, false
	}
	if _, err := m.ops.Exec(w.Status.Sandbox, payload, "sh", "-c", deliverScript); err != nil {
		if on, lookErr := m.ops.SandboxOn(id); lookErr == nil && on == "" {
			m.fail(wctx, e, "the sandbox is gone, and the run with it")
			return false, false
		}
		return false, true
	}
	lastSeq := pending[len(pending)-1].Seq
	m.reader.Invalidate(id)
	m.update(wctx, e, func(st *cluster.WorkerStatus) {
		st.State = v1.RunWorking
		st.DeliveredSeq = lastSeq
		st.Question = ""
	})
	return true, true
}

func (m *Manager) pollResidentOnce(wctx context.Context, e *entry, deadline time.Time) (done bool, err error) {
	m.mu.Lock()
	w := e.worker
	m.mu.Unlock()
	id := w.Metadata.Name
	dir := checkout.MountPath(w.Spec.Source.RepoName())
	st, readErr := m.reader.Read(wctx, id, w.Status.Sandbox, dir)
	if readErr != nil {
		if ctxErr := wctx.Err(); ctxErr != nil {
			return true, fmt.Errorf("poll cancelled: %w", ctxErr)
		}
		if on, lookErr := m.ops.SandboxOn(id); lookErr == nil && on == "" {
			m.fail(wctx, e, "the sandbox is gone, and the run with it")
			return true, nil
		}
		return false, nil
	}
	return m.applyResidentStatus(wctx, e, w, st, deadline), nil
}

func (m *Manager) applyResidentStatus(wctx context.Context, e *entry, w cluster.Worker, st residentStatus, deadline time.Time) bool {
	if st.gone {
		m.fail(wctx, e, "the sandbox is gone, and the run with it")
		return true
	}
	if st.exited {
		m.update(wctx, e, func(ws *cluster.WorkerStatus) {
			finishStatus(ws, status{exited: true, code: st.code, output: st.output})
		})
		return true
	}
	if st.status == "unanswered" {
		why := st.errMsg
		if why == "" {
			why = "the resident worker ended unanswered"
		}
		m.fail(wctx, e, why)
		return true
	}
	node := m.resolveNode(w.Status.Node, w.Status.Sandbox)
	if st.waiting && st.lastSeq >= w.Status.DeliveredSeq {
		if fresh, ok := m.fetchWorker(wctx, w.Metadata.Name); ok && hasUndelivered(fresh) {
			m.syncEntry(fresh)
			return false
		}
		m.update(wctx, e, func(ws *cluster.WorkerStatus) {
			ws.State = v1.RunWaiting
			applyResidentFields(ws, st, node)
		})
		return true
	}
	if residentFieldsChanged(w.Status, st, node) {
		m.update(wctx, e, func(ws *cluster.WorkerStatus) { applyResidentFields(ws, st, node) })
	}
	if time.Now().After(deadline) {
		m.fail(wctx, e, "the agent left no result in time")
		return true
	}
	return false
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
	if st.eventsOffset > ws.EventsOffset {
		ws.EventsOffset = st.eventsOffset
	}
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
	if st.eventsOffset > cur.EventsOffset {
		return true
	}
	return st.progress != nil && !reflect.DeepEqual(cur.Progress, st.progress)
}

func (m *Manager) turnDeadlineFor(e *entry) time.Time {
	m.mu.Lock()
	defer m.mu.Unlock()
	started := e.worker.Status.UpdatedAt
	if started.IsZero() && e.worker.Status.StartedAt != nil {
		started = *e.worker.Status.StartedAt
	}
	if started.IsZero() {
		started = time.Now().UTC()
	}
	return started.Add(time.Duration(e.worker.Spec.TimeoutSeconds)*time.Second + grace)
}

func (m *Manager) freshTurnDeadline(e *entry) time.Time {
	m.mu.Lock()
	seconds := e.worker.Spec.TimeoutSeconds
	m.mu.Unlock()
	return time.Now().UTC().Add(time.Duration(seconds)*time.Second + grace)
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
