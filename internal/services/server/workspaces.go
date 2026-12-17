package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	v1 "github.com/tmih06/nightshift/api/v1"
)

type Workspaces interface {
	Workspaces(context.Context) (v1.Workspaces, error)
	CreateWorkspace(context.Context, v1.WorkspaceRequest) (v1.Workspace, error)
	Workspace(context.Context, string) (v1.Workspace, error)
	RenameWorkspace(context.Context, string, string) (v1.Workspace, error)
	StopWorkspace(context.Context, string) (v1.Workspace, error)
	ReopenWorkspace(context.Context, string) (v1.Workspace, error)
}

const workspacePath = "/v1/workspace-sessions"

func (s *Server) workspaceRoutes() []route {
	return []route{
		{method: http.MethodGet, pattern: workspacePath, handle: s.listWorkspaces},
		{method: http.MethodPost, pattern: workspacePath, handle: s.createWorkspace},
		{method: http.MethodGet, pattern: workspacePath + "/{id}", handle: s.workspaceAction(Workspaces.Workspace)},
		{method: http.MethodPatch, pattern: workspacePath + "/{id}", handle: s.renameWorkspace},
		{method: http.MethodPost, pattern: workspacePath + "/{id}/stop", handle: s.workspaceAction(Workspaces.StopWorkspace)},
		{method: http.MethodPost, pattern: workspacePath + "/{id}/reopen", handle: s.workspaceAction(Workspaces.ReopenWorkspace)},
		{method: http.MethodPost, pattern: workspacePath + "/{id}/attach", handle: s.attachWorkspace},
		{method: http.MethodPost, pattern: workspacePath + "/{id}/threads", handle: s.runWorkspaceThread},
	}
}

func (s *Server) listWorkspaces(w http.ResponseWriter, r *http.Request) error {
	registry, err := need(s.cfg.Workspaces, "workspace sessions")
	if err != nil {
		return err
	}
	list, err := registry.Workspaces(r.Context())
	if err != nil {
		return fmt.Errorf("list workspace sessions: %w", err)
	}
	writeJSON(w, http.StatusOK, list)
	return nil
}

func (s *Server) createWorkspace(w http.ResponseWriter, r *http.Request) error {
	registry, err := need(s.cfg.Workspaces, "workspace sessions")
	if err != nil {
		return err
	}
	var spec v1.WorkspaceRequest
	if err := decode(r, &spec); err != nil {
		return err
	}
	out, err := registry.CreateWorkspace(r.Context(), spec)
	return writeWorkspace(w, http.StatusCreated, out, err)
}

func (s *Server) renameWorkspace(w http.ResponseWriter, r *http.Request) error {
	registry, err := need(s.cfg.Workspaces, "workspace sessions")
	if err != nil {
		return err
	}
	var edit v1.WorkspaceRename
	if err := decode(r, &edit); err != nil {
		return err
	}
	out, err := registry.RenameWorkspace(r.Context(), r.PathValue("id"), edit.Name)
	return writeWorkspace(w, http.StatusOK, out, err)
}

func (s *Server) workspaceAction(fn func(Workspaces, context.Context, string) (v1.Workspace, error)) handler {
	return func(w http.ResponseWriter, r *http.Request) error {
		registry, err := need(s.cfg.Workspaces, "workspace sessions")
		if err != nil {
			return err
		}
		out, err := fn(registry, r.Context(), r.PathValue("id"))
		return writeWorkspace(w, http.StatusOK, out, err)
	}
}

func writeWorkspace(w http.ResponseWriter, status int, out v1.Workspace, err error) error {
	switch {
	case errors.Is(err, v1.ErrInvalidWorkspace):
		return invalid(err.Error())
	case errors.Is(err, v1.ErrWorkspaceNotFound):
		return notFound(err.Error())
	case errors.Is(err, v1.ErrWorkspaceStopping):
		return &apiError{status: http.StatusConflict, code: v1.CodeConflict, detail: err.Error()}
	case errors.Is(err, v1.ErrWorkspaceNotReady):
		return workspaceUnavailable()
	case err != nil:
		return err
	}
	writeJSON(w, status, out)
	return nil
}
