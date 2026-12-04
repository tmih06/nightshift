package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"

	v1 "github.com/tmih06/nightshift/api/v1"
	"github.com/tmih06/nightshift/internal/services/checkout"
)

// scopedRuns is the Runs a workers token may use: everything it touches is
// forced or filtered to its parent, and a worker of another parent is
// indistinguishable from one that does not exist. Handlers and the MCP tools
// never check the parent themselves; this wrapper is the whole scope.
type scopedRuns struct {
	runs   Runs
	parent string
}

// runsFor is the Runs the request's principal may use.
func (s *Server) runsFor(r *http.Request) (Runs, error) {
	runs, err := need(s.cfg.Runs, "runs")
	if err != nil {
		return nil, err
	}
	if who := principalOf(r); who.scoped {
		return scopedRuns{runs: runs, parent: who.parent}, nil
	}
	return runs, nil
}

func (s scopedRuns) Create(req v1.RunRequest) (v1.Run, error) {
	req.Parent = s.parent
	// An unnamed run derives its worker id from the idempotency key, which
	// the backend treats as one global namespace: scoped to this token's
	// parent, so a collision cannot reveal or reuse another parent's run.
	// The hash stands in for the key the caller validated: always within the
	// length limit, and unique per parent and key.
	if req.Name == "" && req.IdempotencyKey != "" {
		sum := sha256.Sum256([]byte(s.parent + "\x00" + req.IdempotencyKey))
		req.IdempotencyKey = hex.EncodeToString(sum[:])
	}
	run, err := s.runs.Create(req)
	if err != nil {
		return v1.Run{}, fmt.Errorf("create worker: %w", err)
	}
	return run, nil
}

func (s scopedRuns) List(externalRef string) ([]v1.Run, error) {
	list, err := s.runs.List(externalRef)
	if err != nil {
		return nil, fmt.Errorf("list workers: %w", err)
	}
	own := make([]v1.Run, 0, len(list))
	for i := range list {
		if list[i].Parent == s.parent {
			own = append(own, list[i])
		}
	}
	return own, nil
}

func (s scopedRuns) Watch(id string) (v1.Run, <-chan struct{}, error) {
	run, changed, err := s.runs.Watch(id)
	if err != nil {
		return v1.Run{}, nil, fmt.Errorf("watch worker: %w", err)
	}
	if run.Parent != s.parent {
		return v1.Run{}, nil, checkout.ErrNoRun
	}
	return run, changed, nil
}

func (s scopedRuns) WatchWorkers(ctx context.Context, _, after string, fn func(v1.Run) error) error {
	if err := s.runs.WatchWorkers(ctx, s.parent, after, fn); err != nil {
		return fmt.Errorf("watch workers: %w", err)
	}
	return nil
}

func (s scopedRuns) Message(id string, req v1.RunMessageRequest) (v1.RunMessage, error) {
	if err := s.owned(id); err != nil {
		return v1.RunMessage{}, err
	}
	msg, err := s.runs.Message(id, req)
	if err != nil {
		return v1.RunMessage{}, fmt.Errorf("message worker: %w", err)
	}
	return msg, nil
}

func (s scopedRuns) Transcript(id string, after int64, limit int) (v1.RunTranscript, error) {
	if err := s.owned(id); err != nil {
		return v1.RunTranscript{}, err
	}
	page, err := s.runs.Transcript(id, after, limit)
	if err != nil {
		return v1.RunTranscript{}, fmt.Errorf("worker transcript: %w", err)
	}
	return page, nil
}

func (s scopedRuns) Diff(id string, stat bool) (v1.RunDiff, error) {
	if err := s.owned(id); err != nil {
		return v1.RunDiff{}, err
	}
	diff, err := s.runs.Diff(id, stat)
	if err != nil {
		return v1.RunDiff{}, fmt.Errorf("worker diff: %w", err)
	}
	return diff, nil
}

// Wait refuses any id that is not this parent's own, because a foreign
// worker is indistinguishable from one that does not exist: waiting on it
// would never end. A mixed list is refused whole rather than silently
// narrowed, so the caller learns it named something it cannot see. The
// backend's timeout snapshot is passed through with its error.
func (s scopedRuns) Wait(ctx context.Context, ids []string, all bool) ([]v1.Run, error) {
	own, err := s.List("")
	if err != nil {
		return nil, fmt.Errorf("wait for workers: %w", err)
	}
	owned := make(map[string]bool, len(own))
	for i := range own {
		owned[own[i].ID] = true
	}
	if len(ids) == 0 {
		for i := range own {
			ids = append(ids, own[i].ID)
		}
		if len(ids) == 0 {
			return nil, nil
		}
	} else {
		for _, id := range ids {
			if !owned[id] {
				return nil, checkout.ErrNoRun
			}
		}
	}
	waited, err := s.runs.Wait(ctx, ids, all)
	if err != nil {
		return waited, fmt.Errorf("wait for workers: %w", err)
	}
	return waited, nil
}

func (s scopedRuns) Delete(id string, keep bool) error {
	if err := s.owned(id); err != nil {
		return err
	}
	if err := s.runs.Delete(id, keep); err != nil {
		return fmt.Errorf("delete worker: %w", err)
	}
	return nil
}

// owned is ErrNoRun unless id is one of this parent's workers, so no answer
// ever says whether another lead's worker exists.
func (s scopedRuns) owned(id string) error {
	_, _, err := s.Watch(id)
	return err
}
