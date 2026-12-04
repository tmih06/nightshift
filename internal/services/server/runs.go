package server

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"sync"
	"time"

	"charm.land/log/v2"

	v1 "github.com/tmih06/nightshift/api/v1"
)

func (s *Server) runRoutes() []route {
	return []route{
		{method: http.MethodPost, pattern: "/v1/runs", handle: s.createRun, workers: true},
		{method: http.MethodGet, pattern: "/v1/runs", handle: s.listRuns, workers: true},
		{method: http.MethodGet, pattern: "/v1/runs/watch", handle: s.watchRuns, workers: true},
		{method: http.MethodGet, pattern: "/v1/runs/{id}", handle: s.getRun, workers: true},
		{method: http.MethodDelete, pattern: "/v1/runs/{id}", handle: s.deleteRun, workers: true},
		{method: http.MethodGet, pattern: "/v1/runs/{id}/events", handle: s.watchRun, workers: true},
		{method: http.MethodGet, pattern: "/v1/runs/{id}/transcript", handle: s.runTranscript, workers: true},
		{method: http.MethodGet, pattern: "/v1/runs/{id}/diff", handle: s.runDiff, workers: true},
		{method: http.MethodPost, pattern: "/v1/runs/{id}/messages", handle: s.messageRun, workers: true},
		{method: http.MethodPost, pattern: "/v1/mcp", handle: s.serveMCP, workers: true},
	}
}

func (s *Server) createRun(w http.ResponseWriter, r *http.Request) error {
	runs, err := s.runsFor(r)
	if err != nil {
		return err
	}
	var req v1.RunRequest
	if err := decode(r, &req); err != nil {
		return err
	}
	if why := req.Problem(); why != "" {
		return invalid(why)
	}
	run, err := runs.Create(req)
	if err != nil {
		return fmt.Errorf("create run: %w", err)
	}
	writeJSON(w, http.StatusAccepted, run)
	return nil
}

func (s *Server) listRuns(w http.ResponseWriter, r *http.Request) error {
	runs, err := s.runsFor(r)
	if err != nil {
		return err
	}
	q := r.URL.Query()
	list, err := runs.List(q.Get("externalRef"))
	if err != nil {
		return fmt.Errorf("list runs: %w", err)
	}
	if parent := q.Get("parent"); parent != "" {
		filtered := make([]v1.Run, 0, len(list))
		for i := range list {
			if list[i].Parent == parent {
				filtered = append(filtered, list[i])
			}
		}
		list = filtered
	}
	if list == nil {
		list = []v1.Run{}
	}
	writeJSON(w, http.StatusOK, v1.Runs{Runs: list})
	return nil
}

func (s *Server) getRun(w http.ResponseWriter, r *http.Request) error {
	runs, err := s.runsFor(r)
	if err != nil {
		return err
	}
	run, _, err := runs.Watch(r.PathValue("id"))
	if err != nil {
		return fmt.Errorf("get run: %w", err)
	}
	writeJSON(w, http.StatusOK, run)
	return nil
}

func (s *Server) deleteRun(w http.ResponseWriter, r *http.Request) error {
	runs, err := s.runsFor(r)
	if err != nil {
		return err
	}
	keep, err := boolQuery(r, "keep")
	if err != nil {
		return err
	}
	if err := runs.Delete(r.PathValue("id"), keep); err != nil {
		return fmt.Errorf("delete run: %w", err)
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (s *Server) messageRun(w http.ResponseWriter, r *http.Request) error {
	runs, err := s.runsFor(r)
	if err != nil {
		return err
	}
	var req v1.RunMessageRequest
	if err := decode(r, &req); err != nil {
		return err
	}
	if why := req.Problem(); why != "" {
		return invalid(why)
	}
	msg, err := runs.Message(r.PathValue("id"), req)
	if err != nil {
		return fmt.Errorf("message run: %w", err)
	}
	writeJSON(w, http.StatusAccepted, msg)
	return nil
}

// runTranscript is one bounded page of a worker's committed events. after is
// the previous page's next byte offset.
func (s *Server) runTranscript(w http.ResponseWriter, r *http.Request) error {
	runs, err := s.runsFor(r)
	if err != nil {
		return err
	}
	q := r.URL.Query()
	var after int64
	if raw := q.Get("after"); raw != "" {
		after, err = strconv.ParseInt(raw, 10, 64)
		if err != nil || after < 0 {
			return invalid("after must be a byte offset of zero or more")
		}
	}
	limit := v1.MaxTranscriptEvents
	if raw := q.Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > v1.MaxTranscriptEvents {
			return invalid("limit must be between 1 and 100")
		}
		limit = n
	}
	page, err := runs.Transcript(r.PathValue("id"), after, limit)
	if err != nil {
		return fmt.Errorf("run transcript: %w", err)
	}
	writeJSON(w, http.StatusOK, page)
	return nil
}

func (s *Server) runDiff(w http.ResponseWriter, r *http.Request) error {
	runs, err := s.runsFor(r)
	if err != nil {
		return err
	}
	stat, err := boolQuery(r, "stat")
	if err != nil {
		return err
	}
	diff, err := runs.Diff(r.PathValue("id"), stat)
	if err != nil {
		return fmt.Errorf("run diff: %w", err)
	}
	writeJSON(w, http.StatusOK, diff)
	return nil
}

func boolQuery(r *http.Request, name string) (bool, error) {
	raw := r.URL.Query().Get(name)
	if raw == "" {
		return false, nil
	}
	v, err := strconv.ParseBool(raw)
	if err != nil {
		return false, invalid(name + " must be a boolean")
	}
	return v, nil
}

// watchRun streams a run until it finishes. The stream is only opened once the
// run is known, so an unknown id is a plain 404.
func (s *Server) watchRun(w http.ResponseWriter, r *http.Request) error {
	runs, err := s.runsFor(r)
	if err != nil {
		return err
	}
	run, changed, err := runs.Watch(r.PathValue("id"))
	if err != nil {
		return fmt.Errorf("watch run: %w", err)
	}
	out, err := newStream(w)
	if err != nil {
		return err
	}
	s.followRun(r, out, runs, run, changed)
	return nil
}

// followRun sends the run until it finishes or the client leaves.
func (s *Server) followRun(r *http.Request, out *stream, runs Runs, run v1.Run, changed <-chan struct{}) {
	id := run.ID
	for {
		if err := out.eventID("run", run.ResourceVersion, run); err != nil {
			log.Debug("the run's follower left", "run", id, "err", err)
			return
		}
		if run.Finished() || !s.awaitChange(r, out, changed) {
			return
		}
		var err error
		if run, changed, err = runs.Watch(id); err != nil {
			out.fail(err)
			return
		}
	}
}

func (s *Server) watchRuns(w http.ResponseWriter, r *http.Request) error {
	runs, err := s.runsFor(r)
	if err != nil {
		return err
	}
	q := r.URL.Query()
	after := r.Header.Get("Last-Event-ID")
	if after == "" {
		after = q.Get("after")
	}
	if after != "" {
		if number, err := strconv.ParseUint(after, 10, 64); err != nil || number == 0 {
			return invalid("after must be a positive Kubernetes resourceVersion")
		}
	}
	out, err := newStream(w)
	if err != nil {
		return err
	}
	s.followWorkers(r.Context(), out, runs, q.Get("parent"), after)
	return nil
}

type workerWatchFrame struct {
	run v1.Run
	err error
}

func (s *Server) followWorkers(ctx context.Context, out *stream, runs Runs, parent, after string) {
	ctx, cancel := context.WithCancel(ctx)
	var watcher sync.WaitGroup
	defer func() {
		cancel()
		watcher.Wait()
	}()
	frames := make(chan workerWatchFrame)
	watcher.Go(func() {
		watchWorkerFrames(ctx, runs, parent, after, frames)
	})
	tick := time.NewTicker(s.cfg.StreamKeepAlive)
	defer tick.Stop()
	for {
		select {
		case frame, ok := <-frames:
			if !ok || !writeWorkerFrame(out, frame) {
				return
			}
		case <-ctx.Done():
			return
		case <-tick.C:
			if err := out.keepAlive(); err != nil {
				return
			}
		}
	}
}

func watchWorkerFrames(ctx context.Context, runs Runs, parent, after string, frames chan<- workerWatchFrame) {
	defer close(frames)
	send := func(frame workerWatchFrame) error {
		select {
		case frames <- frame:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if err := runs.WatchWorkers(ctx, parent, after, func(run v1.Run) error {
		return send(workerWatchFrame{run: run})
	}); err != nil && ctx.Err() == nil {
		if err := send(workerWatchFrame{err: err}); err != nil {
			log.Debug("the runs watcher left", "err", err)
		}
	}
}

func writeWorkerFrame(out *stream, frame workerWatchFrame) bool {
	if frame.err != nil {
		out.fail(frame.err)
		return false
	}
	if err := writeWorkerEvent(out, frame.run); err != nil {
		log.Debug("the runs watcher left", "err", err)
		return false
	}
	return true
}

func writeWorkerEvent(out *stream, run v1.Run) error {
	if run.ID == "" {
		return out.eventID("bookmark", run.ResourceVersion, run.ResourceVersion)
	}
	return out.eventID("run", run.ResourceVersion, run)
}

// awaitChange keeps the stream open until changed closes, and says whether it
// did before the client left.
func (s *Server) awaitChange(r *http.Request, out *stream, changed <-chan struct{}) bool {
	tick := time.NewTicker(s.cfg.StreamKeepAlive)
	defer tick.Stop()
	for {
		select {
		case <-changed:
			return true
		case <-r.Context().Done():
			return false
		case <-tick.C:
			if err := out.keepAlive(); err != nil {
				return false
			}
		}
	}
}
