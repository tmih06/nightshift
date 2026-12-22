package daemon

import (
	"path/filepath"
	"testing"
	"time"

	v1 "github.com/tmih06/nightshift/api/v1"
)

func openTestStore(t *testing.T) *snapshotStore {
	t.Helper()
	s, err := openSnapshotStore(filepath.Join(t.TempDir(), "workspaces.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// A fresh store reports an empty queue, never a null one: the frontend
// reads suggestions.length without a guard.
func TestFreshSnapshotStoreHasAnEmptyQueue(t *testing.T) {
	s := openTestStore(t)
	state, err := s.Snapshot(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if state.Suggestions == nil {
		t.Error("suggestions is nil, want an empty list")
	}
	if len(state.Suggestions) != 0 {
		t.Errorf("suggestions = %v, want empty", state.Suggestions)
	}
}

// The queue lifecycle: pending, approved by the operator, then applied
// when the next build registers.
func TestSuggestionLifecycle(t *testing.T) {
	s := openTestStore(t)
	ctx := t.Context()

	suggestion, err := s.Suggest(ctx, v1.SuggestionRequest{Tool: "bun", Reason: "the project needs it"}, "worker")
	if err != nil {
		t.Fatal(err)
	}
	if suggestion.Status != v1.SuggestionPending || suggestion.By != "worker" {
		t.Errorf("suggestion = %+v, want pending by worker", suggestion)
	}

	decided, err := s.Decide(ctx, suggestion.ID, "approve")
	if err != nil {
		t.Fatal(err)
	}
	if decided.Status != v1.SuggestionApproved {
		t.Errorf("decided status = %q, want approved", decided.Status)
	}

	state, err := s.RegisterBuild(ctx, v1.BuildRegistration{
		Image: "nightshift-snapshot:local", Hash: "sha-1234567890ab", BuiltAt: time.Now().UTC(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if state.Image == "" || state.Hash == "" || state.BuiltAt.IsZero() {
		t.Errorf("state = %+v, want the registered build", state)
	}
	if got := state.Suggestions[0].Status; got != v1.SuggestionApplied {
		t.Errorf("status after build = %q, want applied", got)
	}

	// The lifecycle survives a reopen on the same volume.
	reopened, err := openSnapshotStore(filepath.Join(filepath.Dir(s.path), "workspaces.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	again, err := reopened.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(again.Suggestions) != 1 || again.Suggestions[0].Status != v1.SuggestionApplied {
		t.Errorf("reopened suggestions = %+v, want the applied one", again.Suggestions)
	}
}

func TestSuggestRejectsAnEmptyTool(t *testing.T) {
	s := openTestStore(t)
	if _, err := s.Suggest(t.Context(), v1.SuggestionRequest{Reason: "nothing"}, "operator"); err == nil {
		t.Error("an empty tool was accepted, want an error")
	}
}

// The saved selection survives a reopen, duplicates removed.
func TestSelectionPersists(t *testing.T) {
	s := openTestStore(t)
	ctx := t.Context()
	state, err := s.SetSelection(ctx, []string{"devin", "codex", "devin"})
	if err != nil {
		t.Fatal(err)
	}
	if len(state.Agents) != 2 || state.Agents[0] != "devin" || state.Agents[1] != "codex" {
		t.Errorf("selection = %v, want [devin codex]", state.Agents)
	}
	reopened, err := openSnapshotStore(filepath.Join(filepath.Dir(s.path), "workspaces.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	again, err := reopened.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(again.Agents) != 2 || again.Agents[0] != "devin" {
		t.Errorf("reopened selection = %v, want [devin codex]", again.Agents)
	}
}
