package server

import (
	"context"
	"fmt"
	"net/http"

	v1 "github.com/tmih06/nightshift/api/v1"
	"github.com/tmih06/nightshift/internal/services/checkout"
)

// The role mapping is the user's, so only a full token reaches it: a workers
// token, which a lead holds, cannot remap the roles it spawns by.
func (s *Server) roleRoutes() []route {
	return []route{
		{method: http.MethodGet, pattern: "/v1/roles", handle: s.getRoles},
		{method: http.MethodPut, pattern: "/v1/roles", handle: s.putRoles},
	}
}

func (s *Server) getRoles(w http.ResponseWriter, r *http.Request) error {
	roles, err := need(s.cfg.Roles, "roles")
	if err != nil {
		return err
	}
	list, err := roles.Roles(r.Context())
	if err != nil {
		return fmt.Errorf("read roles: %w", err)
	}
	writeJSON(w, http.StatusOK, v1.Roles{Roles: list})
	return nil
}

func (s *Server) putRoles(w http.ResponseWriter, r *http.Request) error {
	roles, err := need(s.cfg.Roles, "roles")
	if err != nil {
		return err
	}
	var in v1.Roles
	if err := decode(r, &in); err != nil {
		return err
	}
	if why := checkout.RolesProblem(in); why != "" {
		return invalid(why)
	}
	if err := roles.SetRoles(r.Context(), in.Roles); err != nil {
		return fmt.Errorf("set roles: %w", err)
	}
	writeJSON(w, http.StatusOK, in)
	return nil
}

// currentRoles is the mapping a lead's call uses: the user's, read when the
// call is made so a change applies at once, or the starting one for a server
// with no store.
func (s *Server) currentRoles(ctx context.Context) ([]v1.Role, error) {
	if s.cfg.Roles == nil {
		return checkout.DefaultWorkerRoles(), nil
	}
	roles, err := s.cfg.Roles.Roles(ctx)
	if err != nil {
		return nil, fmt.Errorf("read roles: %w", err)
	}
	return roles, nil
}
