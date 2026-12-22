package daemon

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	v1 "github.com/tmih06/nightshift/api/v1"
)

// snapshotStore is the daemon's snapshot registry: the current build and
// the suggestion queue, in one JSON file beside the workspace registry
// so both survive on the same volume.
type snapshotStore struct {
	mu    sync.Mutex
	path  string
	state v1.SnapshotState
}

func openSnapshotStore(workspaceDB string) (*snapshotStore, error) {
	dir := filepath.Dir(workspaceDB)
	if workspaceDB == "" || dir == "." {
		configDir, err := os.UserConfigDir()
		if err != nil {
			return nil, fmt.Errorf("locate snapshot state: %w", err)
		}
		dir = filepath.Join(configDir, "nightshift")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create snapshot state dir: %w", err)
	}
	s := &snapshotStore{path: filepath.Join(dir, "snapshot-state.json")}
	raw, err := os.ReadFile(s.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			s.state.Suggestions = []v1.SnapshotSuggestion{}
			return s, nil
		}
		return nil, fmt.Errorf("read snapshot state: %w", err)
	}
	if err := json.Unmarshal(raw, &s.state); err != nil {
		return nil, fmt.Errorf("parse snapshot state: %w", err)
	}
	if s.state.Suggestions == nil {
		s.state.Suggestions = []v1.SnapshotSuggestion{}
	}
	return s, nil
}

func (s *snapshotStore) saveLocked() error {
	raw, err := json.MarshalIndent(s.state, "", "  ")
	if err != nil {
		return fmt.Errorf("encode snapshot state: %w", err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(s.path), ".snapshot-*.json")
	if err != nil {
		return fmt.Errorf("create snapshot state temp: %w", err)
	}
	name := tmp.Name()
	_, werr := tmp.Write(raw)
	serr := tmp.Sync()
	cerr := tmp.Close()
	if err := errors.Join(werr, serr, cerr); err != nil {
		return fmt.Errorf("write snapshot state: %w", errors.Join(err, os.Remove(name)))
	}
	if err := os.Rename(name, s.path); err != nil {
		return fmt.Errorf("store snapshot state: %w", errors.Join(err, os.Remove(name)))
	}
	return nil
}

func (s *snapshotStore) Snapshot(context.Context) (v1.SnapshotState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stateLocked(), nil
}

// stateLocked copies the state so callers cannot mutate the store.
func (s *snapshotStore) stateLocked() v1.SnapshotState {
	out := s.state
	out.Suggestions = append([]v1.SnapshotSuggestion{}, s.state.Suggestions...)
	out.Agents = append([]string{}, s.state.Agents...)
	return out
}

// SetSelection records which agents the next snapshot build carries, in
// the order given without duplicates. An empty selection means every
// available agent.
func (s *snapshotStore) SetSelection(_ context.Context, agents []string) (v1.SnapshotState, error) {
	seen := map[string]bool{}
	selection := make([]string, 0, len(agents))
	for _, name := range agents {
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		selection = append(selection, name)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.state.Agents = selection
	if err := s.saveLocked(); err != nil {
		return v1.SnapshotState{}, err
	}
	return s.stateLocked(), nil
}

func (s *snapshotStore) Suggest(_ context.Context, in v1.SuggestionRequest, by string) (v1.SnapshotSuggestion, error) {
	tool := strings.TrimSpace(in.Tool)
	reason := strings.TrimSpace(in.Reason)
	if tool == "" || len(tool) > 120 || len(reason) > 500 {
		return v1.SnapshotSuggestion{}, fmt.Errorf("%w: tool is required (max 120 bytes) and reason max 500 bytes", v1.ErrInvalidSuggestion)
	}
	var nonce [6]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return v1.SnapshotSuggestion{}, fmt.Errorf("seed suggestion id: %w", err)
	}
	suggestion := v1.SnapshotSuggestion{
		ID:        "sug-" + hex.EncodeToString(nonce[:]),
		Tool:      tool,
		Reason:    reason,
		By:        by,
		Status:    v1.SuggestionPending,
		CreatedAt: time.Now().UTC(),
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.state.Suggestions = append(s.state.Suggestions, suggestion)
	if err := s.saveLocked(); err != nil {
		return v1.SnapshotSuggestion{}, err
	}
	return suggestion, nil
}

func (s *snapshotStore) Decide(_ context.Context, id, action string) (v1.SnapshotSuggestion, error) {
	var next string
	switch action {
	case "approve":
		next = v1.SuggestionApproved
	case "dismiss":
		next = v1.SuggestionDismissed
	default:
		return v1.SnapshotSuggestion{}, fmt.Errorf("%w: action must be approve or dismiss", v1.ErrInvalidSuggestion)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.state.Suggestions {
		if s.state.Suggestions[i].ID != id {
			continue
		}
		if s.state.Suggestions[i].Status != v1.SuggestionPending {
			return v1.SnapshotSuggestion{}, fmt.Errorf("%w: suggestion %s is %s", v1.ErrInvalidSuggestion, id, s.state.Suggestions[i].Status)
		}
		s.state.Suggestions[i].Status = next
		if err := s.saveLocked(); err != nil {
			return v1.SnapshotSuggestion{}, err
		}
		return s.state.Suggestions[i], nil
	}
	return v1.SnapshotSuggestion{}, fmt.Errorf("%w: %s", v1.ErrSuggestionNotFound, id)
}

func (s *snapshotStore) RegisterBuild(_ context.Context, in v1.BuildRegistration) (v1.SnapshotState, error) {
	if strings.TrimSpace(in.Image) == "" || strings.TrimSpace(in.Hash) == "" || in.BuiltAt.IsZero() {
		return v1.SnapshotState{}, fmt.Errorf("%w: image, hash and builtAt are required", v1.ErrInvalidSuggestion)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.state.Image = in.Image
	s.state.Hash = in.Hash
	s.state.BuiltAt = in.BuiltAt
	for i := range s.state.Suggestions {
		if s.state.Suggestions[i].Status == v1.SuggestionApproved {
			s.state.Suggestions[i].Status = v1.SuggestionApplied
		}
	}
	if err := s.saveLocked(); err != nil {
		return v1.SnapshotState{}, err
	}
	return s.stateLocked(), nil
}
