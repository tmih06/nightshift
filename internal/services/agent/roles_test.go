package agent

import (
	"testing"

	v1 "github.com/tmih06/nightshift/api/v1"
)

// A starting mapping that names an agent the catalogue lacks, or one that
// cannot host a resident worker, would spawn workers nobody can launch.
func TestEveryDefaultRoleRunsOnAWorkerAgent(t *testing.T) {
	roles := DefaultRoles()
	if why := (v1.Roles{Roles: roles}).Problem(); why != "" {
		t.Fatalf("the default mapping is not valid: %s", why)
	}
	for _, r := range roles {
		a, ok := ByName(r.Agent)
		if !ok || a.Worker == nil {
			t.Errorf("role %q runs on %q, which is not a worker agent", r.Name, r.Agent)
		}
	}
	if got := roles[0]; got.Agent != "devin" || got.ModelID() != "swe-2-1-max" {
		t.Errorf("the first role is %s on %s, want swe-2-1-max on devin", got.ModelID(), got.Agent)
	}
}
