package client

import (
	"context"
	"net/http"
	"net/url"
	"strconv"

	v1 "github.com/tmih06/nightshift/api/v1"
)

// CreateRun hands a task to a coding agent. With an idempotency key that was
// used before, it returns the run made then.
func (c *Client) CreateRun(ctx context.Context, req v1.RunRequest) (v1.Run, error) {
	return fetch[v1.Run](ctx, c, request{method: http.MethodPost, path: "/v1/runs", body: req})
}

// GetRun is where a run stands, with the end of the agent's output.
func (c *Client) GetRun(ctx context.Context, id string) (v1.Run, error) {
	return fetch[v1.Run](ctx, c, request{method: http.MethodGet, path: "/v1/runs/" + esc(id)})
}

// Runs lists runs, newest first; a non-empty externalRef keeps only that one's.
func (c *Client) Runs(ctx context.Context, externalRef string) ([]v1.Run, error) {
	var q url.Values
	if externalRef != "" {
		q = url.Values{"externalRef": {externalRef}}
	}
	out, err := fetch[v1.Runs](ctx, c, request{method: http.MethodGet, path: "/v1/runs", query: q})
	return out.Runs, err
}

// WorkerRuns lists the workers of one parent, newest first.
func (c *Client) WorkerRuns(ctx context.Context, parent string) ([]v1.Run, error) {
	var q url.Values
	if parent != "" {
		q = url.Values{"parent": {parent}}
	}
	out, err := fetch[v1.Runs](ctx, c, request{method: http.MethodGet, path: "/v1/runs", query: q})
	return out.Runs, err
}

// DeleteRun stops a run, and destroys its sandbox and the work on its volume.
func (c *Client) DeleteRun(ctx context.Context, id string) error {
	return c.StopRun(ctx, id, false)
}

// StopRun stops a run and destroys its sandbox. keep leaves its volume and
// the work on it behind.
func (c *Client) StopRun(ctx context.Context, id string, keep bool) error {
	q := url.Values{"keep": {strconv.FormatBool(keep)}}
	return c.json(ctx, request{method: http.MethodDelete, path: "/v1/runs/" + esc(id), query: q}, nil)
}

// FollowRun calls fn with the run now and each time it changes, and returns
// once it has finished.
func (c *Client) FollowRun(ctx context.Context, id string, fn func(v1.Run) error) error {
	return follow(ctx, c, followed[v1.Run]{path: "/v1/runs/" + esc(id) + "/events", event: "run", last: v1.Run.Finished}, fn)
}

// MessageRun appends a message to a resident worker run's inbox.
func (c *Client) MessageRun(ctx context.Context, id string, req v1.RunMessageRequest) (v1.RunMessage, error) {
	return fetch[v1.RunMessage](ctx, c, request{method: http.MethodPost, path: "/v1/runs/" + esc(id) + "/messages", body: req})
}

// RunTranscript reads one bounded page of a worker's committed events. after
// is the previous page's next; zero starts at the beginning.
func (c *Client) RunTranscript(ctx context.Context, id string, after int64, limit int) (v1.RunTranscript, error) {
	q := url.Values{
		"after": {strconv.FormatInt(after, 10)},
		"limit": {strconv.Itoa(limit)},
	}
	return fetch[v1.RunTranscript](ctx, c, request{method: http.MethodGet, path: "/v1/runs/" + esc(id) + "/transcript", query: q})
}

// RunDiff reads a worker's bounded diff. stat leaves out the patch.
func (c *Client) RunDiff(ctx context.Context, id string, stat bool) (v1.RunDiff, error) {
	q := url.Values{"stat": {strconv.FormatBool(stat)}}
	return fetch[v1.RunDiff](ctx, c, request{method: http.MethodGet, path: "/v1/runs/" + esc(id) + "/diff", query: q})
}

// WatchRuns calls fn with worker changes for parent, opening with a snapshot
// of every one of them when after is empty. after resumes from the
// resourceVersion of the last event the caller received, with no snapshot. A
// removed worker arrives as a run with Deleted set. It returns nil when the
// server ends the stream, so a long-lived caller connects again.
func (c *Client) WatchRuns(ctx context.Context, parent, after string, fn func(v1.Run) error) error {
	q := url.Values{}
	if parent != "" {
		q.Set("parent", parent)
	}
	if after != "" {
		q.Set("after", after)
	}
	return c.stream(ctx, request{method: http.MethodGet, path: "/v1/runs/watch", query: q}, func(ev event) error {
		var run v1.Run
		ok, err := decodeEvent(ev, "run", &run)
		if err != nil || !ok {
			return err
		}
		if run.ResourceVersion == "" {
			run.ResourceVersion = ev.id
		}
		return fn(run)
	})
}
