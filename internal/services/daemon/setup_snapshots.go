package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"os/exec"
	"sync"
	"time"

	v1 "github.com/tmih06/nightshift/api/v1"
	"github.com/tmih06/nightshift/internal/services/cluster"
	"github.com/tmih06/nightshift/internal/services/sandbox"
)

type snapshotJobs struct {
	mu     sync.Mutex
	states map[string]v1.SetupSnapshot
	cancel context.CancelFunc
	done   chan struct{}
	closed bool
	save   func(context.Context, map[string]v1.SetupSnapshot) error
}

const (
	interruptedSnapshot = "interrupted"
	queuedSnapshot      = "queued"
)

func (j *snapshotJobs) restore(ctx context.Context, registry *sandbox.Registry, digest string) error {
	jobs, err := registry.SetupSnapshotJobs(ctx, digest)
	if err != nil {
		return fmt.Errorf("restore snapshot jobs: %w", err)
	}
	j.states = jobs
	j.save = func(ctx context.Context, jobs map[string]v1.SetupSnapshot) error {
		if err := registry.SaveSetupSnapshotJobs(ctx, digest, jobs); err != nil {
			return fmt.Errorf("persist snapshot jobs: %w", err)
		}
		return nil
	}
	for id, item := range jobs {
		if item.State == queuedSnapshot || item.State == "building" {
			jobs[id] = v1.SetupSnapshot{AccountID: id, State: interruptedSnapshot}
		}
	}
	return j.save(ctx, jobs)
}

type snapshotBuild func(context.Context, string, sandbox.Bootstrap) error

func setupSandboxAccounts(ctx context.Context) ([]v1.SandboxAccount, error) {
	accounts, err := (cluster.SandboxAccounts{}).SandboxAccounts(ctx)
	if err != nil {
		return nil, fmt.Errorf("list accounts for snapshots: %w", err)
	}
	return accounts, nil
}

func (j *snapshotJobs) status(ctx context.Context, accounts []v1.SandboxAccount, boot sandbox.Bootstrap, build snapshotBuild, start bool) ([]v1.SetupSnapshot, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	result := []v1.SetupSnapshot{}
	var pending []string
	canQueue := start && j.cancel == nil && !j.closed
	for _, account := range accounts {
		if account.Provider != sandbox.InstaBoxKind {
			continue
		}
		item, exists := j.states[account.ID]
		switch {
		case build == nil || !boot.Configured():
			item = v1.SetupSnapshot{AccountID: account.ID, State: "unavailable", Detail: "Configure a public address and runtime bundle first."}
		case !exists:
			item = v1.SetupSnapshot{AccountID: account.ID, State: "not_started"}
		}
		if canQueue && retryableSnapshot(item.State) {
			item.State, item.Detail = queuedSnapshot, ""
			pending = append(pending, item.AccountID)
		}
		result = append(result, item)
	}
	if len(pending) > 0 {
		if err := j.queue(ctx, result); err != nil {
			return nil, err
		}
		j.launch(context.WithoutCancel(ctx), pending, boot, build)
	}
	return result, nil
}

func retryableSnapshot(state string) bool {
	switch state {
	case "not_started", "failed", interruptedSnapshot:
		return true
	default:
		return false
	}
}

func (j *snapshotJobs) queue(ctx context.Context, items []v1.SetupSnapshot) error {
	states := make(map[string]v1.SetupSnapshot, len(j.states)+len(items))
	maps.Copy(states, j.states)
	for _, item := range items {
		if item.State == queuedSnapshot {
			states[item.AccountID] = item
		}
	}
	if j.save != nil {
		if err := j.save(ctx, states); err != nil {
			return err
		}
	}
	j.states = states
	return nil
}

func (j *snapshotJobs) launch(parent context.Context, ids []string, boot sandbox.Bootstrap, build snapshotBuild) {
	ctx, cancel := context.WithCancel(parent)
	done := make(chan struct{})
	j.cancel, j.done = cancel, done
	go func() {
		defer close(done)
		defer cancel()
		for _, id := range ids {
			if ctx.Err() != nil {
				j.set(parent, id, interruptedSnapshot, "")
				continue
			}
			j.set(parent, id, "building", "")
			attempt, stop := context.WithTimeout(ctx, 30*time.Minute)
			err := build(attempt, id, boot)
			stop()
			switch {
			case ctx.Err() != nil:
				j.set(parent, id, interruptedSnapshot, "")
			case err != nil:
				j.set(parent, id, "failed", "Could not prepare the snapshot. Check the account's free plan, idle capacity, and snapshot quota before retrying.")
			default:
				j.set(parent, id, "ready", "")
			}
		}
		j.mu.Lock()
		j.cancel = nil
		j.mu.Unlock()
	}()
}

func (j *snapshotJobs) set(parent context.Context, id, state, detail string) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.states[id] = v1.SetupSnapshot{AccountID: id, State: state, Detail: detail}
	if j.save != nil {
		ctx, cancel := context.WithTimeout(parent, 5*time.Second)
		defer cancel()
		if err := j.save(ctx, j.states); err != nil {
			slog.Error("persist snapshot state", "account", id, "state", state, "err", err)
		}
	}
}

func (j *snapshotJobs) close(ctx context.Context) {
	j.mu.Lock()
	j.closed = true
	cancel, done := j.cancel, j.done
	j.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if done != nil {
		select {
		case <-done:
		case <-ctx.Done():
		}
	}
}

func buildAccountSnapshot(ctx context.Context, id string, boot sandbox.Bootstrap) error {
	kind, key, err := cluster.SandboxAccountCredential(ctx, id)
	if err != nil || kind != sandbox.InstaBoxKind {
		return v1.ErrInvalidSandboxAccount
	}
	cmd := exec.CommandContext(ctx, "/bin/bash", snapshotBuilderPath)
	cmd.Env = append(cmd.Environ(), "INSTABOX_API_KEY="+key,
		"NIGHTSHIFT_REMOTE_BUNDLE_URL="+boot.BundleURL, "NIGHTSHIFT_REMOTE_BUNDLE_SHA256="+boot.BundleSHA256)
	cmd.WaitDelay = 40 * time.Second
	cmd.Cancel = func() error {
		err := cmd.Process.Signal(os.Interrupt)
		if errors.Is(err, os.ErrProcessDone) {
			return os.ErrProcessDone
		}
		if err != nil {
			return fmt.Errorf("interrupt snapshot builder: %w", err)
		}
		return nil
	}
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("run snapshot builder: %w", err)
	}
	return nil
}
