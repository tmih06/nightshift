package v1

import (
	"strings"
	"testing"
)

func TestARoleMappingIsCheckedBeforeItIsKept(t *testing.T) {
	ok := Role{Name: "task", Agent: "a", Model: "m", Effort: "max"}
	if why := (Roles{Roles: []Role{ok}}).Problem(); why != "" {
		t.Fatalf("a good mapping was refused: %s", why)
	}
	if got := ok.ModelID(); got != "m-max" {
		t.Errorf("ModelID = %q, want m-max", got)
	}
	for name, roles := range map[string][]Role{
		"empty":      nil,
		"no name":    {{Agent: "a", Model: "m"}},
		"upper":      {{Name: "Task", Agent: "a", Model: "m"}},
		"at":         {{Name: "@task", Agent: "a", Model: "m"}},
		"twice":      {ok, ok},
		"no agent":   {{Name: "t", Model: "m"}},
		"no model":   {{Name: "t", Agent: "a"}},
		"bad model":  {{Name: "t", Agent: "a", Model: "m m"}},
		"bad effort": {{Name: "t", Agent: "a", Model: "m", Effort: "Max!"}},
		"long note":  {{Name: "t", Agent: "a", Model: "m", Note: strings.Repeat("x", maxRoleNote+1)}},
	} {
		if (Roles{Roles: roles}).Problem() == "" {
			t.Errorf("%s: the mapping was accepted", name)
		}
	}
}
