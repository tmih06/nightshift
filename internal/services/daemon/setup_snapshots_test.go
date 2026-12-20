package daemon

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	v1 "github.com/tmih06/nightshift/api/v1"
	"github.com/tmih06/nightshift/internal/services/sandbox"
)

func TestSnapshotJobsRestoreInterruptedAndReadyStates(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "registry.sqlite")
	digest := strings.Repeat("a", 64)
	registry, err := sandbox.Open(path, nil, "", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := registry.SaveSetupSnapshotJobs(ctx, digest, map[string]v1.SetupSnapshot{
		"alpha": {AccountID: "alpha", State: "building"},
		"beta":  {AccountID: "beta", State: "queued"},
		"gamma": {AccountID: "gamma", State: "ready"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := registry.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := sandbox.Open(path, nil, "", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := reopened.Close(); err != nil {
			t.Error(err)
		}
	})
	var jobs snapshotJobs
	if err := jobs.restore(ctx, reopened, digest); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]string{"alpha": interruptedSnapshot, "beta": interruptedSnapshot, "gamma": "ready"} {
		if got := jobs.states[id].State; got != want {
			t.Errorf("%s restored as %q, want %q", id, got, want)
		}
	}
}

func TestSnapshotJobsReportProgressByAccount(t *testing.T) {
	var jobs snapshotJobs
	accounts := []v1.SandboxAccount{
		{ID: "alpha", Provider: sandbox.InstaBoxKind},
		{ID: "beta", Provider: sandbox.InstaBoxKind},
		{ID: "other", Provider: sandbox.CodespacesKind},
	}
	boot := sandbox.Bootstrap{TunnelOrigin: "https://nightshift.example",
		BundleURL: "https://runtime.example/bundle.tgz", BundleSHA256: strings.Repeat("a", 64)}
	started := make(chan string, 2)
	release := make(chan struct{})
	build := func(ctx context.Context, id string, _ sandbox.Bootstrap) error {
		started <- id
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	defer jobs.close(ctx)
	if got, err := jobs.status(ctx, accounts, boot, nil, true); err != nil || len(got) != 2 || got[0].State != "unavailable" {
		t.Errorf("without a builder = %+v, %v", got, err)
	}
	if got, err := jobs.status(ctx, accounts, boot, build, true); err != nil || len(got) != 2 || got[0].State != "queued" || got[1].State != "queued" {
		t.Errorf("after enqueue = %+v, %v", got, err)
	}
	select {
	case id := <-started:
		if id != "alpha" {
			t.Errorf("first build account = %q, want alpha", id)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if got, err := jobs.status(ctx, accounts, boot, build, true); err != nil || len(got) != 2 || got[0].State != "building" || got[1].State != "queued" {
		t.Errorf("during first build = %+v, %v", got, err)
	}
	close(release)
	select {
	case <-jobs.done:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if got, err := jobs.status(ctx, accounts, boot, build, true); err != nil || len(got) != 2 || got[0].State != "ready" || got[1].State != "ready" {
		t.Errorf("after completion = %+v, %v", got, err)
	}
}
