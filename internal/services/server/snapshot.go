package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	v1 "github.com/tmih06/nightshift/api/v1"
	"github.com/tmih06/nightshift/internal/services/checkout"
)

// Snapshot is the snapshot build registry and suggestion queue the daemon
// offers. Nil leaves the endpoints out.
type Snapshot interface {
	Snapshot(context.Context) (v1.SnapshotState, error)
	Suggest(context.Context, v1.SuggestionRequest, string) (v1.SnapshotSuggestion, error)
	Decide(context.Context, string, string) (v1.SnapshotSuggestion, error)
	RegisterBuild(context.Context, v1.BuildRegistration) (v1.SnapshotState, error)
	SetSelection(context.Context, []string) (v1.SnapshotState, error)
}

func (s *Server) snapshotRoutes() []route {
	return []route{
		{method: http.MethodGet, pattern: "/v1/snapshot", handle: s.getSnapshot},
		{method: http.MethodPost, pattern: "/v1/snapshot/suggestions", handle: s.createSuggestion},
		{method: http.MethodPost, pattern: "/v1/snapshot/suggestions/{id}/decide", handle: s.decideSuggestion},
		{method: http.MethodPost, pattern: "/v1/snapshot/builds", handle: s.registerSnapshotBuild},
		{method: http.MethodPost, pattern: "/v1/snapshot/selection", handle: s.setSnapshotSelection},
	}
}

func (s *Server) getSnapshot(w http.ResponseWriter, r *http.Request) error {
	snap, err := need(s.cfg.Snapshot, "snapshot builds")
	if err != nil {
		return err
	}
	state, err := snap.Snapshot(r.Context())
	if err != nil {
		return fmt.Errorf("read snapshot: %w", err)
	}
	state.AvailableAgents = checkout.CatalogueAgents()
	writeJSON(w, http.StatusOK, state)
	return nil
}

func (s *Server) createSuggestion(w http.ResponseWriter, r *http.Request) error {
	snap, err := need(s.cfg.Snapshot, "snapshot suggestions")
	if err != nil {
		return err
	}
	var in v1.SuggestionRequest
	if err := decode(r, &in); err != nil {
		return err
	}
	by := "operator"
	if who := principalOf(r); who.scoped {
		by = "worker"
	}
	suggestion, err := snap.Suggest(r.Context(), in, by)
	if err != nil {
		return writeSuggestion(w, http.StatusCreated, suggestion, err)
	}
	writeJSON(w, http.StatusCreated, suggestion)
	return nil
}

func (s *Server) decideSuggestion(w http.ResponseWriter, r *http.Request) error {
	snap, err := need(s.cfg.Snapshot, "snapshot suggestions")
	if err != nil {
		return err
	}
	var in v1.SuggestionDecide
	if err := decode(r, &in); err != nil {
		return err
	}
	suggestion, err := snap.Decide(r.Context(), r.PathValue("id"), in.Action)
	if err != nil {
		return writeSuggestion(w, http.StatusOK, suggestion, err)
	}
	writeJSON(w, http.StatusOK, suggestion)
	return nil
}

func (s *Server) registerSnapshotBuild(w http.ResponseWriter, r *http.Request) error {
	snap, err := need(s.cfg.Snapshot, "snapshot builds")
	if err != nil {
		return err
	}
	var in v1.BuildRegistration
	if err := decode(r, &in); err != nil {
		return err
	}
	state, err := snap.RegisterBuild(r.Context(), in)
	if err != nil {
		return writeSuggestion(w, http.StatusOK, v1.SnapshotSuggestion{}, err)
	}
	writeJSON(w, http.StatusOK, state)
	return nil
}

func (s *Server) setSnapshotSelection(w http.ResponseWriter, r *http.Request) error {
	snap, err := need(s.cfg.Snapshot, "snapshot selection")
	if err != nil {
		return err
	}
	var in v1.SelectionRequest
	if err := decode(r, &in); err != nil {
		return err
	}
	for _, name := range in.Agents {
		if _, ok := checkout.AgentPool(name); !ok {
			return invalid(fmt.Sprintf("%v: %s", v1.ErrInvalidSelection, name))
		}
	}
	state, err := snap.SetSelection(r.Context(), in.Agents)
	if err != nil {
		return writeSuggestion(w, http.StatusOK, v1.SnapshotSuggestion{}, err)
	}
	state.AvailableAgents = checkout.CatalogueAgents()
	writeJSON(w, http.StatusOK, state)
	return nil
}

func writeSuggestion(w http.ResponseWriter, status int, suggestion v1.SnapshotSuggestion, err error) error {
	switch {
	case errors.Is(err, v1.ErrInvalidSuggestion), errors.Is(err, v1.ErrInvalidSelection):
		return invalid(err.Error())
	case errors.Is(err, v1.ErrSuggestionNotFound):
		return notFound(err.Error())
	case err != nil:
		return fmt.Errorf("snapshot: %w", err)
	}
	writeJSON(w, status, suggestion)
	return nil
}
