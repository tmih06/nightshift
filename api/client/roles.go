package client

import (
	"context"
	"net/http"

	v1 "github.com/tmih06/nightshift/api/v1"
)

// Roles is the user's mapping from a lead's roles to agents, models, and
// efforts. The first role is the one a spawn that names none gets.
func (c *Client) Roles(ctx context.Context) ([]v1.Role, error) {
	out, err := fetch[v1.Roles](ctx, c, request{method: http.MethodGet, path: "/v1/roles"})
	return out.Roles, err
}

// SetRoles replaces the mapping. It applies to the next spawn.
func (c *Client) SetRoles(ctx context.Context, roles []v1.Role) ([]v1.Role, error) {
	out, err := fetch[v1.Roles](ctx, c, request{method: http.MethodPut, path: "/v1/roles", body: v1.Roles{Roles: roles}})
	return out.Roles, err
}
