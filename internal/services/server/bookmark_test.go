package server

import (
	"context"
	"fmt"
	"testing"

	v1 "github.com/tmih06/nightshift/api/v1"
)

type bookmarkedRuns struct{ Runs }

func (b bookmarkedRuns) WatchWorkers(ctx context.Context, parent, after string, send func(v1.Run) error) error {
	if err := send(v1.Run{ResourceVersion: "1234"}); err != nil {
		return err
	}
	if err := b.Runs.WatchWorkers(ctx, parent, after, send); err != nil {
		return fmt.Errorf("watch workers: %w", err)
	}
	return nil
}

func TestRunsWatchSendsABookmarkWithoutWorkers(t *testing.T) {
	ts := newTestServer(t, &fake{}, func(c *Config) {
		c.Runs = bookmarkedRuns{Runs: newLeadRuns()}
	})
	stream := openSSE(t, ts.URL, mintTokens(t).lead1, "/v1/runs/watch")
	event := stream.next(t)
	if event.name != "bookmark" || event.id != "1234" || event.data != `"1234"` {
		t.Fatalf("bookmark = %+v", event)
	}
}
