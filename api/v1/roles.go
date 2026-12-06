package v1

import (
	"fmt"
	"regexp"
	"strings"
)

// MaxRoles is the most roles a mapping holds.
const MaxRoles = 50

const maxRoleNote = 200

var roleEffort = regexp.MustCompile(`^[a-z0-9]+$`)

// Role is a job a lead hands a worker, and the agent, model, and effort that
// do it. A lead names the role; the user's mapping, not the lead, chooses
// what runs it.
type Role struct {
	// Name is the role as a lead spells it.
	Name string `json:"name"`
	// Agent is the coding agent that runs the worker.
	Agent string `json:"agent"`
	// Model is the model, or its family, as the agent's CLI knows it.
	Model string `json:"model"`
	// Effort is the reasoning effort, appended to Model as the CLI spells
	// it (swe-2-1 at max is swe-2-1-max). Empty leaves the model as is.
	Effort string `json:"effort,omitempty"`
	// Note says what the role is for.
	Note string `json:"note,omitempty"`
}

// ModelID is the model as the agent's CLI takes it, with the effort in it.
func (r Role) ModelID() string {
	if r.Effort == "" {
		return r.Model
	}
	return r.Model + "-" + r.Effort
}

// Roles is the user's whole mapping from roles to agents. The first role is
// the one a spawn that names none gets.
type Roles struct {
	Roles []Role `json:"roles"`
}

// NormalRoleName is how a role is looked up: lowercase, without a leading @.
func NormalRoleName(name string) string {
	return strings.ToLower(strings.TrimPrefix(strings.TrimSpace(name), "@"))
}

// Problem is why the mapping cannot be kept, or "" when it can.
func (r Roles) Problem() string {
	if len(r.Roles) == 0 {
		return "at least one role is required: a lead could spawn nothing"
	}
	if len(r.Roles) > MaxRoles {
		return fmt.Sprintf("at most %d roles", MaxRoles)
	}
	seen := map[string]bool{}
	for i := range r.Roles {
		role := r.Roles[i]
		if why := role.problem(); why != "" {
			return why
		}
		if seen[role.Name] {
			return fmt.Sprintf("role %q is listed twice", role.Name)
		}
		seen[role.Name] = true
	}
	return ""
}

// safeName is whether s is a non-empty identifier of at most max bytes.
func safeName(s string, limit int) bool {
	return s != "" && len(s) <= limit && modelName.MatchString(s)
}

// problem is why one role cannot be kept, or "".
func (r Role) problem() string {
	switch {
	case NormalRoleName(r.Name) != r.Name || !safeName(r.Name, maxWorkerName):
		return fmt.Sprintf("role %q must be a lowercase identifier without a leading @", r.Name)
	case !safeName(r.Agent, maxModelNameLength):
		return fmt.Sprintf("role %q needs an agent name", r.Name)
	case !safeName(r.Model, maxModelNameLength):
		return fmt.Sprintf("role %q needs a model name", r.Name)
	case r.Effort != "" && (len(r.Effort) > maxModelNameLength || !roleEffort.MatchString(r.Effort)):
		return fmt.Sprintf("role %q has an effort that is not a lowercase word", r.Name)
	case len(r.Note) > maxRoleNote:
		return fmt.Sprintf("role %q has a note over %d bytes", r.Name, maxRoleNote)
	}
	return ""
}
