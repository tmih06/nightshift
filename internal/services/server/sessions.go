package server

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"charm.land/log/v2"

	v1 "github.com/tmih06/nightshift/api/v1"
)

// threadLookEvery is how often a followed thread is looked at once it has
// nothing more to send.
const threadLookEvery = time.Second

func (s *Server) sessionRoutes() []route {
	return []route{
		{method: http.MethodGet, pattern: "/v1/runs/{id}/transcript", handle: s.runTranscript},
		{method: http.MethodGet, pattern: "/v1/sessions", handle: s.listSessions},
		{method: http.MethodGet, pattern: "/v1/sessions/{parent}/thread", handle: s.sessionThread},
		{method: http.MethodGet, pattern: "/v1/sessions/{parent}/thread/events", handle: s.watchThread},
	}
}

func (s *Server) runTranscript(w http.ResponseWriter, r *http.Request) error {
	sessions, err := need(s.cfg.Sessions, "transcripts")
	if err != nil {
		return err
	}
	var after int64
	if raw := r.URL.Query().Get("after"); raw != "" {
		if after, err = strconv.ParseInt(raw, 10, 64); err != nil || after < 0 {
			return invalid("after must be a byte offset")
		}
	}
	limit, err := intParam(r, "limit", v1.MaxTranscriptEvents, 1, v1.MaxTranscriptEvents)
	if err != nil {
		return err
	}
	page, err := sessions.Transcript(r.Context(), r.PathValue("id"), after, limit)
	if err != nil {
		return fmt.Errorf("transcript: %w", err)
	}
	writeJSON(w, http.StatusOK, page)
	return nil
}

func (s *Server) listSessions(w http.ResponseWriter, r *http.Request) error {
	sessions, err := need(s.cfg.Sessions, "sessions")
	if err != nil {
		return err
	}
	list, err := sessions.Sessions(r.Context())
	if err != nil {
		return fmt.Errorf("list sessions: %w", err)
	}
	if list == nil {
		list = []v1.Session{}
	}
	writeJSON(w, http.StatusOK, v1.Sessions{Sessions: list})
	return nil
}

func (s *Server) sessionThread(w http.ResponseWriter, r *http.Request) error {
	sessions, err := need(s.cfg.Sessions, "sessions")
	if err != nil {
		return err
	}
	thread, err := sessions.Thread(r.Context(), r.PathValue("parent"), r.URL.Query().Get("after"))
	if err != nil {
		return fmt.Errorf("session thread: %w", err)
	}
	writeJSON(w, http.StatusOK, thread)
	return nil
}

// watchThread streams a session's thread: first everything after the cursor,
// then what is added, until the client leaves. Each event's id is the cursor
// after it, so a client that reconnects misses and repeats nothing.
func (s *Server) watchThread(w http.ResponseWriter, r *http.Request) error {
	sessions, err := need(s.cfg.Sessions, "sessions")
	if err != nil {
		return err
	}
	parent := r.PathValue("parent")
	after := cmp.Or(r.Header.Get("Last-Event-ID"), r.URL.Query().Get("after"))
	thread, err := sessions.Thread(r.Context(), parent, after)
	if err != nil {
		return fmt.Errorf("session thread: %w", err)
	}
	out, err := newStream(w)
	if err != nil {
		return err
	}
	tick := time.NewTicker(threadLookEvery)
	defer tick.Stop()
	feed := &threadFeed{out: out}
	for {
		if err := feed.send(thread); err != nil {
			log.Debug("the thread's follower left", "parent", parent, "err", err)
			return nil
		}
		if !awaitLook(r.Context(), tick.C, thread.Truncated) {
			return nil
		}
		if thread, err = sessions.Thread(r.Context(), parent, thread.Next); err != nil {
			if r.Context().Err() == nil {
				out.fail(err)
			}
			return nil
		}
	}
}

// awaitLook waits for the next look at a followed thread, which is at once when
// more waits now. It is false when the follower left.
func awaitLook(ctx context.Context, tick <-chan time.Time, now bool) bool {
	if !now {
		select {
		case <-ctx.Done():
			return false
		case <-tick:
		}
	}
	return ctx.Err() == nil
}

// threadFeed is what one follower of a thread has been sent.
type threadFeed struct {
	out    *stream
	people []byte
	wrote  time.Time
}

// send writes thread if it says something new, and otherwise keeps the stream
// alive when it has been quiet.
func (f *threadFeed) send(thread v1.SessionThread) error {
	people, err := json.Marshal(thread.Participants)
	if err != nil {
		return fmt.Errorf("encode the participants: %w", err)
	}
	switch {
	case len(thread.Entries) > 0 || !bytes.Equal(people, f.people):
		f.people, f.wrote = people, time.Now()
		return f.out.eventWithID("thread", thread.Next, thread)
	case time.Since(f.wrote) >= runKeepAlive:
		f.wrote = time.Now()
		return f.out.keepAlive()
	}
	return nil
}
