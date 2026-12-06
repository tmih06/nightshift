package acpworker

import "fmt"

// Profile is what is particular to one agent's ACP server.
type Profile struct {
	// Name is the catalogue's name for the agent.
	Name string
	// Command is the argv that starts the agent's ACP server on stdio.
	Command []string
	// ModelFlag is the flag that picks the model, appended to Command with
	// the model; empty when the server takes none.
	ModelFlag string
	// Mode is the session mode that turns approvals off, which nobody is
	// there to answer; empty keeps the agent's own default.
	Mode string
	// Provider labels the usage the worker records.
	Provider string
}

// profiles are the agents this program can host. Hosting another is a row.
func profiles() []Profile {
	return []Profile{
		{
			Name: agentDevin,
			// In-process keeps the agent in the one process the worker owns,
			// rather than in a background daemon that outlives it.
			Command:   []string{"devin", "acp", "--process-model", "in-process"},
			ModelFlag: "--model",
			Mode:      "bypass",
			Provider:  agentDevin,
		},
	}
}

// ProfileFor is the profile of the agent called name.
func ProfileFor(name string) (Profile, error) {
	all := profiles()
	for i := range all {
		if all[i].Name == name {
			return all[i], nil
		}
	}
	return Profile{}, fmt.Errorf("no ACP profile for agent %q", name)
}

// argv is the command that starts the agent's ACP server on a model.
func (p Profile) argv(model string) []string {
	out := append([]string(nil), p.Command...)
	if model != "" && p.ModelFlag != "" {
		out = append(out, p.ModelFlag, model)
	}
	return out
}
