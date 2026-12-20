package daemon

import (
	"context"
	"strings"
	"testing"
	"time"

	v1 "github.com/tmih06/nightshift/api/v1"
	"github.com/tmih06/nightshift/internal/services/sandbox"
)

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
	if got := jobs.status(ctx, accounts, boot, nil, true); len(got) != 2 || got[0].State != "unavailable" {
		t.Errorf("without a builder = %+v", got)
	}
	if got := jobs.status(ctx, accounts, boot, build, true); len(got) != 2 || got[0].State != "queued" || got[1].State != "queued" {
		t.Errorf("after enqueue = %+v", got)
	}
	select {
	case id := <-started:
		if id != "alpha" {
			t.Errorf("first build account = %q, want alpha", id)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if got := jobs.status(ctx, accounts, boot, build, true); len(got) != 2 || got[0].State != "building" || got[1].State != "queued" {
		t.Errorf("during first build = %+v", got)
	}
	close(release)
	select {
	case <-jobs.done:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if got := jobs.status(ctx, accounts, boot, build, true); len(got) != 2 || got[0].State != "ready" || got[1].State != "ready" {
		t.Errorf("after completion = %+v", got)
	}
}
