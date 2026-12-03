package client

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strconv"

	v1 "github.com/tmih06/nightshift/api/v1"
)

// RunTranscript reads one page of the events a run's worker committed. after is
// the Next of the page before; zero starts at the beginning. A limit of zero
// asks for the largest page.
func (c *Client) RunTranscript(ctx context.Context, id string, after int64, limit int) (v1.RunTranscript, error) {
	q := url.Values{"after": {strconv.FormatInt(after, 10)}}
	if limit > 0 {
		q.Set("limit", strconv.Itoa(limit))
	}
	return fetch[v1.RunTranscript](ctx, c, request{method: http.MethodGet, path: "/v1/runs/" + esc(id) + "/transcript", query: q})
}

// Sessions lists the parents that have workers, newest first.
func (c *Client) Sessions(ctx context.Context) ([]v1.Session, error) {
	out, err := fetch[v1.Sessions](ctx, c, request{method: http.MethodGet, path: "/v1/sessions"})
	return out.Sessions, err
}

func threadPath(parent string) string { return "/v1/sessions/" + esc(parent) + "/thread" }

func after(cursor string) url.Values {
	if cursor == "" {
		return nil
	}
	return url.Values{"after": {cursor}}
}

// SessionThread reads one page of a session's thread. cursor is the Next of the
// page before; empty starts at the beginning.
func (c *Client) SessionThread(ctx context.Context, parent, cursor string) (v1.SessionThread, error) {
	return fetch[v1.SessionThread](ctx, c, request{method: http.MethodGet, path: threadPath(parent), query: after(cursor)})
}

// FollowThread calls fn with the thread after cursor and then with what is
// added to it, until ctx ends, fn fails, or the connection drops. It returns
// nil when the server ends the stream; connect again with the last Next.
func (c *Client) FollowThread(ctx context.Context, parent, cursor string, fn func(v1.SessionThread) error) error {
	err := c.stream(ctx, request{method: http.MethodGet, path: threadPath(parent) + "/events", query: after(cursor)}, func(ev event) error {
		var thread v1.SessionThread
		ok, err := decodeEvent(ev, "thread", &thread)
		if err != nil || !ok {
			return err
		}
		return fn(thread)
	})
	if errors.Is(err, errEnd) {
		return nil
	}
	return err
}
