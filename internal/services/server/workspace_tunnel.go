package server

import (
	"context"
	"fmt"
	"net"
	"net/http"

	v1 "github.com/tmih06/nightshift/api/v1"
)

type TunnelRegistry interface {
	WorkspaceTunnel(context.Context, string) (bool, error)
	EnableWorkspaceTunnel(context.Context, string) error
}

type WorkspaceTunnels interface {
	Accept(http.ResponseWriter, *http.Request, string)
	Rotate(string, string) error
	Revoke(string)
	DialT3(context.Context, string) (net.Conn, error)
	Pair(context.Context, string) (string, error)
}

func (s *Server) workspaceTunnelRoutes() []route {
	return []route{
		{method: http.MethodPut, pattern: workspacePath + "/{id}/tunnel-token", handle: s.rotateTunnel},
		{method: http.MethodGet, pattern: workspacePath + "/{id}/tunnel", public: true, handle: s.acceptTunnel},
	}
}

func (s *Server) rotateTunnel(w http.ResponseWriter, r *http.Request) error {
	if s.cfg.TunnelRegistry == nil || s.cfg.WorkspaceTunnels == nil {
		return notFound("workspace tunnels are not enabled")
	}
	var input v1.WorkspaceTunnelRequest
	if err := decode(r, &input); err != nil {
		return invalid("invalid workspace tunnel request")
	}
	id := r.PathValue("id")
	if err := s.cfg.WorkspaceTunnels.Rotate(id, input.Token); err != nil {
		return invalid("tunnel token must encode 32 random bytes using unpadded base64url")
	}
	if err := s.cfg.TunnelRegistry.EnableWorkspaceTunnel(r.Context(), id); err != nil {
		s.cfg.WorkspaceTunnels.Revoke(id)
		return writeWorkspace(w, 0, v1.Workspace{}, fmt.Errorf("enable workspace tunnel: %w", err))
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (s *Server) acceptTunnel(w http.ResponseWriter, r *http.Request) error {
	id := r.PathValue("id")
	if s.cfg.WorkspaceTunnels == nil || !gatewayID.MatchString(id) {
		return notFound("workspace tunnel is not enabled")
	}
	enabled, err := s.tunnelMode(r.Context(), id)
	if err != nil || !enabled {
		return notFound("workspace tunnel is not enabled")
	}
	s.cfg.WorkspaceTunnels.Accept(w, r, id)
	return nil
}

func (s *Server) tunnelMode(ctx context.Context, id string) (bool, error) {
	if s.cfg.TunnelRegistry == nil {
		return false, nil
	}
	enabled, err := s.cfg.TunnelRegistry.WorkspaceTunnel(ctx, id)
	if err != nil {
		return enabled, fmt.Errorf("read workspace tunnel mode: %w", err)
	}
	return enabled, nil
}

func (s *Server) stopWorkspace(w http.ResponseWriter, r *http.Request) error {
	registry, err := need(s.cfg.Workspaces, "workspace sessions")
	if err != nil {
		return err
	}
	id := r.PathValue("id")
	out, err := registry.StopWorkspace(r.Context(), id)
	if err == nil && s.cfg.WorkspaceTunnels != nil {
		s.cfg.WorkspaceTunnels.Revoke(id)
	}
	return writeWorkspace(w, http.StatusOK, out, err)
}
