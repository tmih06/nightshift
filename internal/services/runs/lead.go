package runs

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strconv"
	"strings"

	v1 "github.com/tmih06/nightshift/api/v1"
	"github.com/tmih06/nightshift/internal/services/checkout"
	"github.com/tmih06/nightshift/internal/services/cluster"
)

const (
	diffStatCap = 16 << 10

	markerStat  = "---STAT---"
	markerPatch = "---PATCH---"
	markerEnd   = "---END---"
)

// workerForRead is the worker behind a run ID for a one-shot read, from the
// store in Worker CR mode and from the loaded entries in legacy mode.
func (m *Manager) workerForRead(ctx context.Context, id string) (cluster.Worker, error) {
	if m.legacy {
		if err := m.loadLegacy(); err != nil {
			return cluster.Worker{}, err
		}
		m.mu.Lock()
		defer m.mu.Unlock()
		e, ok := m.runs[id]
		if !ok {
			return cluster.Worker{}, checkout.ErrNoRun
		}
		return e.worker, nil
	}
	ctx, cancel := context.WithTimeout(ctx, storeTimeout)
	defer cancel()
	w, err := m.workers.Get(ctx, id)
	if err != nil {
		if cluster.IsNotFound(err) {
			return cluster.Worker{}, checkout.ErrNoRun
		}
		return cluster.Worker{}, fmt.Errorf("read worker %s: %w", id, err)
	}
	m.syncEntry(w)
	return w, nil
}

// diffScript reads the diff of the clone in dir against the worker's recorded
// base through a temporary index, so untracked and unstaged files count without
// touching the worker's own index. The stat and patch sections are bounded in
// the shell, each cut with one slack byte that tells them apart from an exact
// fit. A sandbox without the clone yet prints nothing.
func diffScript(dir string, patch bool) string {
	lines := []string{
		"cd " + checkout.Quote(dir) + " 2>/dev/null || exit 0",
		`set -e`,
		`base=$(git config nightshift.base || git reflog show --format=%H HEAD | tail -n 1)`,
		`base=$(git rev-parse --verify --end-of-options "$base^{commit}")`,
		`idx=$(mktemp)`,
		`rm "$idx"`,
		`trap 'rm -f "$idx"' EXIT`,
		`export GIT_INDEX_FILE="$idx"`,
		`git read-tree HEAD`,
		`git add -A`,
		"printf '%s\\n' '" + markerStat + "'",
		`git diff --cached --no-ext-diff --no-textconv --stat "$base" -- | head -c ` + strconv.Itoa(diffStatCap+1),
		"printf '\\n%s\\n' '" + markerPatch + "'",
	}
	if patch {
		lines = append(lines,
			`git diff --cached --no-ext-diff --no-textconv "$base" -- | head -c `+strconv.Itoa(v1.MaxDiffBytes+1),
			"printf '\\n%s\\n' '"+markerEnd+"'",
		)
	} else {
		lines = append(lines, "printf '%s\\n' '"+markerEnd+"'")
	}
	return strings.Join(lines, "\n")
}

// Diff is the worker's git diff against the base its branch started from:
// committed and uncommitted changes, including untracked files. Stat is always
// there; the patch is there unless stat is true, bounded to v1.MaxDiffBytes
// with Truncated marking the cut. A worker without a sandbox or clone yet has
// an empty diff.
func (m *Manager) Diff(id string, stat bool) (v1.RunDiff, error) {
	w, err := m.workerForRead(m.ctx, id)
	if err != nil {
		return v1.RunDiff{}, err
	}
	empty := v1.RunDiff{Branch: w.Status.Branch}
	if w.Status.Sandbox == "" || m.ops.Exec == nil {
		return empty, nil
	}
	dir := checkout.MountPath(w.Spec.Source.RepoName())
	out, err := m.ops.Exec(w.Status.Sandbox, nil, "sh", "-c", diffScript(dir, !stat))
	if err != nil {
		return empty, fmt.Errorf("read the diff of %s: %w", id, err)
	}
	return parseDiffOut(w.Status.Branch, string(out), !stat), nil
}

func parseDiffOut(branch, out string, patch bool) v1.RunDiff {
	diff := v1.RunDiff{Branch: branch}
	statSection, rest, _ := strings.Cut(out, markerPatch+"\n")
	diff.Stat = strings.TrimRight(strings.TrimPrefix(statSection, markerStat+"\n"), "\n")
	if len(diff.Stat) > diffStatCap {
		diff.Stat = strings.ToValidUTF8(diff.Stat[:diffStatCap], "")
		diff.Truncated = true
	}
	if !patch {
		return diff
	}
	patchSection := strings.TrimSuffix(rest, "\n"+markerEnd+"\n")
	if len(patchSection) > v1.MaxDiffBytes {
		patchSection = strings.ToValidUTF8(patchSection[:v1.MaxDiffBytes], "")
		diff.Truncated = true
	}
	diff.Diff = patchSection
	return diff
}

// settleStates are the states a wait returns on: the worker reported and is
// idle, it is moving nodes, or it ended.
func settled(state string) bool {
	switch state {
	case v1.RunWaiting, v1.RunMoving, v1.RunDone, v1.RunFailed:
		return true
	}
	return false
}

// Wait blocks until any or all of the named workers are waiting, moving, done,
// or failed. On timeout it returns their current state with the context error.
func (m *Manager) Wait(ctx context.Context, ids []string, all bool) ([]v1.Run, error) {
	if len(ids) == 0 {
		return nil, &checkout.InvalidError{Reason: "no workers named"}
	}
	ids = dedupeIDs(ids)
	if err := m.loadWaitEntries(ctx, ids); err != nil {
		return nil, err
	}
	for {
		runs, channels, err := m.waitSnapshot(ids)
		if err != nil || waitMet(runs, all) {
			return runs, err
		}
		if !waitForWorkerChange(ctx, channels) {
			runs, _, err := m.waitSnapshot(ids)
			if err != nil || waitMet(runs, all) {
				return runs, err
			}
			return runs, fmt.Errorf("wait for workers: %w", ctx.Err())
		}
	}
}

func (m *Manager) loadWaitEntries(ctx context.Context, ids []string) error {
	if m.legacy {
		return m.loadLegacy()
	}
	listCtx, cancel := context.WithTimeout(ctx, storeTimeout)
	defer cancel()
	items, err := m.workers.List(listCtx)
	if err != nil {
		return fmt.Errorf("read workers before waiting: %w", err)
	}
	workers := make(map[string]int, len(items))
	for i := range items {
		workers[items[i].Metadata.Name] = i
	}
	for _, id := range ids {
		i, ok := workers[id]
		if !ok {
			return checkout.ErrNoRun
		}
		m.syncEntry(items[i])
	}
	return nil
}

func waitForWorkerChange(ctx context.Context, channels []chan struct{}) bool {
	cases := make([]reflect.SelectCase, 1, len(channels)+1)
	cases[0] = reflect.SelectCase{Dir: reflect.SelectRecv, Chan: reflect.ValueOf(ctx.Done())}
	for _, ch := range channels {
		cases = append(cases, reflect.SelectCase{Dir: reflect.SelectRecv, Chan: reflect.ValueOf(ch)})
	}
	chosen, _, _ := reflect.Select(cases)
	return chosen != 0
}

func dedupeIDs(ids []string) []string {
	out := ids[:0:0]
	seen := map[string]bool{}
	for _, id := range ids {
		if !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}

// waitSnapshot captures each worker's run and change channel in one lock, so a
// change that lands between the check and the wait still closes the channel
// the wait sleeps on.
func (m *Manager) waitSnapshot(ids []string) (runs []v1.Run, channels []chan struct{}, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	runs = make([]v1.Run, 0, len(ids))
	channels = make([]chan struct{}, 0, len(ids))
	for _, id := range ids {
		e, ok := m.runs[id]
		if !ok {
			return runs, channels, checkout.ErrNoRun
		}
		runs = append(runs, workerToRun(e.worker))
		channels = append(channels, e.changed)
	}
	return runs, channels, nil
}

func waitMet(runs []v1.Run, all bool) bool {
	for i := range runs {
		if settled(runs[i].State) != all {
			return !all
		}
	}
	return all
}

type workerChanges interface {
	WatchWorkerChanges(context.Context, string, func(cluster.WorkerChange) error) error
}

func (m *Manager) WatchWorkers(ctx context.Context, parent, after string, send func(v1.Run) error) error {
	store, ok := m.workers.(workerChanges)
	if !ok {
		return errors.New("worker watches require a Kubernetes Worker store")
	}
	if err := store.WatchWorkerChanges(ctx, after, func(change cluster.WorkerChange) error {
		if change.Bookmark != "" {
			return send(v1.Run{ResourceVersion: change.Bookmark})
		}
		if parent != "" && parent != change.Worker.Spec.Parent {
			return nil
		}
		run := workerToRun(change.Worker)
		run.Output = ""
		run.Deleted = change.Deleted
		return send(run)
	}); err != nil {
		return fmt.Errorf("watch workers: %w", err)
	}
	return nil
}
