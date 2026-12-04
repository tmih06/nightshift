package runs

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	v1 "github.com/tmih06/nightshift/api/v1"
	"github.com/tmih06/nightshift/internal/services/cluster"
)

func leadCommand(t *testing.T, dir, program string, args ...string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var cmd *exec.Cmd
	switch program {
	case "git":
		cmd = exec.CommandContext(ctx, "git")
	default:
		cmd = exec.CommandContext(ctx, "sh")
	}
	cmd.Args = append(cmd.Args, args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "HOME="+dir)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%s %v: %v\n%s", program, args, err, out)
	}
	return string(out)
}

func TestWorkerDiffReadsCommittedAndUntrackedWorkWithoutChangingIndex(t *testing.T) {
	dir := t.TempDir()
	git := func(args ...string) string { return leadCommand(t, dir, "git", args...) }
	git("init", "-q")
	git("config", "user.email", "worker@example.com")
	git("config", "user.name", "worker")
	git("commit", "-q", "--allow-empty", "-m", "base")
	base := strings.TrimSpace(git("rev-parse", "HEAD"))
	writeDiffFile(t, dir, "committed.txt", "committed\n")
	git("add", "committed.txt")
	git("commit", "-qm", "worker commit")
	writeDiffFile(t, dir, "untracked.txt", "untracked\n")
	checkLocalDiff(t, dir)
	git("config", "nightshift.base", base)
	checkLocalDiff(t, dir)
	if staged := git("diff", "--cached", "--name-only"); staged != "" {
		t.Errorf("diff staged a file in the worker's index: %q", staged)
	}
}

func checkLocalDiff(t *testing.T, dir string) {
	t.Helper()
	out := leadCommand(t, dir, "sh", "-c", diffScript(dir, true))
	diff := parseDiffOut("worker", out, true)
	if !strings.Contains(diff.Diff, "+committed\n") || !strings.Contains(diff.Diff, "+untracked\n") || !strings.Contains(diff.Stat, "untracked.txt") || diff.Truncated {
		t.Fatalf("unexpected diff: %+v", diff)
	}
}

func writeDiffFile(t *testing.T, dir, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestWorkerWaitDoesNotReturnTheQuestionAlreadyAnswered(t *testing.T) {
	c := newFakeResidentCluster()
	m := newTestController(t, c, "other-replica", &atomic.Int64{})
	old := cluster.Worker{
		Metadata: cluster.WorkerMetadata{Name: "worker", ResourceVersion: "1"},
		Status:   cluster.WorkerStatus{State: v1.RunWaiting, Question: "which branch?"},
	}
	m.syncEntry(old)
	answered := old
	answered.Metadata.ResourceVersion = "2"
	answered.Inbox = []cluster.WorkerInboxMessage{{Seq: 1, Text: "main"}}
	c.store.mu.Lock()
	c.store.workers["worker"] = answered
	c.store.mu.Unlock()
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	workers, err := m.Wait(ctx, []string{"worker"}, false)
	if !errors.Is(err, context.DeadlineExceeded) || len(workers) != 1 || workers[0].Question != "" || workers[0].State != v1.RunWorking {
		t.Fatalf("wait returned the old question: workers = %+v, err = %v", workers, err)
	}
}
