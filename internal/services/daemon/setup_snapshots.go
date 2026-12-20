package daemon

import (
	"context"
	"errors"
	"fmt"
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
}

type snapshotBuild func(context.Context, string, sandbox.Bootstrap) error

func setupSandboxAccounts(ctx context.Context) ([]v1.SandboxAccount, error) {
	accounts, err := (cluster.SandboxAccounts{}).SandboxAccounts(ctx)
	if err != nil {
		return nil, fmt.Errorf("list accounts for snapshots: %w", err)
	}
	return accounts, nil
}

func (j *snapshotJobs) status(ctx context.Context, accounts []v1.SandboxAccount, boot sandbox.Bootstrap, build snapshotBuild, start bool) []v1.SetupSnapshot {
	j.mu.Lock()
	defer j.mu.Unlock()
	result := []v1.SetupSnapshot{}
	var pending []string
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
		if start && j.cancel == nil && !j.closed && (item.State == "not_started" || item.State == "failed") {
			item.State, item.Detail = "queued", ""
			pending = append(pending, item.AccountID)
		}
		result = append(result, item)
	}
	if len(pending) > 0 {
		j.launch(ctx, result, pending, boot, build)
	}
	return result
}

func (j *snapshotJobs) launch(parent context.Context, items []v1.SetupSnapshot, ids []string, boot sandbox.Bootstrap, build snapshotBuild) {
	if j.states == nil {
		j.states = make(map[string]v1.SetupSnapshot)
	}
	for _, item := range items {
		j.states[item.AccountID] = item
	}
	ctx, cancel := context.WithCancel(parent)
	done := make(chan struct{})
	j.cancel, j.done = cancel, done
	go func() {
		defer close(done)
		defer cancel()
		for _, id := range ids {
			if ctx.Err() != nil {
				break
			}
			j.set(id, "building", "")
			attempt, stop := context.WithTimeout(ctx, 30*time.Minute)
			err := build(attempt, id, boot)
			stop()
			if err != nil {
				j.set(id, "failed", "Could not prepare the snapshot. Check the account's free plan, idle capacity, and snapshot quota before retrying.")
			} else {
				j.set(id, "ready", "")
			}
		}
		j.mu.Lock()
		j.cancel = nil
		j.mu.Unlock()
	}()
}

func (j *snapshotJobs) set(id, state, detail string) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.states[id] = v1.SetupSnapshot{AccountID: id, State: state, Detail: detail}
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
