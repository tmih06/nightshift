package agent

import v1 "github.com/tmih06/nightshift/api/v1"

// DefaultRoles is the mapping a cluster has until its user sets one. The user
// owns the mapping from then on (PUT /v1/roles); this is only where it starts.
func DefaultRoles() []v1.Role {
	return []v1.Role{
		{Name: "task", Agent: nameDevin, Model: "swe-2-1", Effort: "max", Note: "a coding task"},
	}
}
