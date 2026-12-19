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
		{method: http.MethodPost, pattern: workspacePath + "/{id}/stop", handle: s.stopWorkspace},
		{method: http.MethodPost, pattern: workspacePath + "/{id}/reopen", handle: s.workspaceAction(Workspaces.ReopenWorkspace)},
		{method: http.MethodPost, pattern: workspacePath + "/{id}/attach", handle: s.attachWorkspace},
		{method: http.MethodPost, pattern: workspacePath + "/{id}/threads", handle: s.runWorkspaceThread},
		{method: http.MethodPost, pattern: workspacePath + "/{id}/resolve", handle: s.resolveWorkspace},
		{method: http.MethodDelete, pattern: workspacePath + "/{id}", handle: s.deleteWorkspace},
		{method: http.MethodPost, pattern: workspacePath + "/{id}/exec", handle: s.execRemoteWorkspace},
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

func (s *Server) resolveWorkspace(w http.ResponseWriter, r *http.Request) error {
	registry, ok := s.cfg.Workspaces.(interface {
		ResolveWorkspace(context.Context, string, v1.WorkspaceResolution) (v1.Workspace, error)
	})
	if !ok {
		return notFound("workspace resolution is not enabled")
	}
	var resolution v1.WorkspaceResolution
	if err := decode(r, &resolution); err != nil {
		return err
	}
	out, err := registry.ResolveWorkspace(r.Context(), r.PathValue("id"), resolution)
	return writeWorkspace(w, http.StatusOK, out, err)
}

func (s *Server) deleteWorkspace(w http.ResponseWriter, r *http.Request) error {
	registry, ok := s.cfg.Workspaces.(interface {
		DeleteRemoteWorkspace(context.Context, string) error
	})
	if !ok {
		return notFound("remote workspace deletion is not enabled")
	}
	id := r.PathValue("id")
	if err := registry.DeleteRemoteWorkspace(r.Context(), id); err != nil {
		return writeWorkspace(w, 0, v1.Workspace{}, err)
	}
	if s.cfg.WorkspaceTunnels != nil {
		s.cfg.WorkspaceTunnels.Revoke(id)
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (s *Server) execRemoteWorkspace(w http.ResponseWriter, r *http.Request) error {
	registry, ok := s.cfg.Workspaces.(interface {
		ExecRemoteWorkspace(context.Context, string, []string) (v1.WorkspaceExecResult, error)
	})
	if !ok {
		return notFound("remote workspace exec is not enabled")
	}
	var in v1.WorkspaceExecRequest
	if err := decode(r, &in); err != nil {
		return err
	}
	out, err := registry.ExecRemoteWorkspace(r.Context(), r.PathValue("id"), in.Argv)
	if err != nil {
		return writeWorkspace(w, 0, v1.Workspace{}, err)
	}
	writeJSON(w, http.StatusOK, out)
	return nil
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
	case errors.Is(err, v1.ErrInvalidWorkspace), errors.Is(err, v1.ErrInvalidSandboxAccount):
		return invalid(err.Error())
	case errors.Is(err, v1.ErrWorkspaceNotFound), errors.Is(err, v1.ErrSandboxAccountNotFound):
		return notFound(err.Error())
	case errors.Is(err, v1.ErrWorkspaceStopping):
		return &apiError{status: http.StatusConflict, code: v1.CodeConflict, detail: err.Error()}
	case errors.Is(err, v1.ErrSandboxCapacity):
		return &apiError{status: http.StatusServiceUnavailable, code: v1.CodeUnavailable, detail: err.Error()}
	case errors.Is(err, v1.ErrWorkspaceNotReady):
		return workspaceUnavailable()
	case err != nil:
		return err
	}
	writeJSON(w, status, out)
	return nil
}
