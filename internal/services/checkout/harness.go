package checkout

import (
	"fmt"
	"strings"

	v1 "github.com/tmih06/nightshift/api/v1"
	"github.com/tmih06/nightshift/internal/services/agent"
)

// LaunchCommand builds the shell command to run command with an optional model.
// An empty command returns "" (leave the sandbox in bash).
func LaunchCommand(command, model string) string {
	command = strings.TrimSpace(command)
	if command == "" {
		return ""
	}
	return Quote(command) + modelFlag(strings.TrimSpace(model))
}

func modelFlag(model string) string {
	if model == "" {
		return ""
	}
	return " --model " + Quote(model)
}

// TaskCommand is the shell command that has the agent whose CLI is command
// run the prompt in $p and exit, and whether the agent has such a mode.
// Approvals are off: nobody is there to answer them, and the sandbox is what
// contains the agent.
func TaskCommand(command, model string) (string, bool) {
	a, ok := agent.ByCommand(command)
	if !ok || a.Task == "" {
		return "", false
	}
	return fmt.Sprintf(a.Task, modelFlag(strings.TrimSpace(model))), true
}

// ForPool resolves the coding agent harness and selectable models of a pool, from
// its name, its template's name, and the template's manifest.
func ForPool(name, template, templateYAML string) v1.Harness {
	for _, s := range []string{name, template, templateYAML} {
		if a, ok := agent.Match(s); ok {
			return a.Harness()
		}
	}
	label := template
	if label == "" {
		label = name
	}
	if label == "" {
		label = "Sandbox"
	}
	return v1.Harness{
		Name:    name,
		Label:   label,
		Command: "",
		Models: []v1.HarnessModel{
			{ID: "", Label: "default", Note: "bash shell"},
		},
	}
}

// Worker is how a pool's agent runs as a resident worker.
type Worker = agent.Worker

// WorkerForPool is how the agent a pool runs hosts a resident worker, and
// whether it can. A pool names its agent in its own name, as the generated
// pools do (<agent>-pool).
func WorkerForPool(pool string) (Worker, bool) {
	a, ok := agent.Match(pool)
	if !ok || a.Worker == nil {
		return Worker{}, false
	}
	return *a.Worker, true
}

// AgentPool is the warm pool of the agent called name, and whether there is
// such an agent.
// CatalogueAgents is every agent the snapshot can carry, in catalogue
// order, as the snapshot API lists them.
func CatalogueAgents() []v1.SnapshotAgent {
	all := agent.All()
	out := make([]v1.SnapshotAgent, 0, len(all))
	for i := range all {
		entry := v1.SnapshotAgent{Name: all[i].Name, Label: all[i].Label}
		for _, m := range all[i].Models {
			if m.ID == "" {
				continue
			}
			entry.Models = append(entry.Models, v1.SnapshotModel{ID: m.ID, Label: m.Label})
		}
		out = append(out, entry)
	}
	return out
}

func AgentPool(name string) (string, bool) {
	a, ok := agent.ByName(name)
	if !ok {
		return "", false
	}
	return a.Pool(), true
}

// WorkerPool is the warm pool of the agent called name, or of the default
// worker agent when name is empty. It says whether that agent can run as a
// resident worker.
func WorkerPool(name string) (string, bool) {
	if name == "" {
		name = agent.DefaultWorker
	}
	a, ok := agent.ByName(name)
	if !ok || a.Worker == nil {
		return "", false
	}
	return a.Pool(), true
}

// WorkerAgents names every agent that can run as a resident worker.
func WorkerAgents() []string {
	workers := agent.Workers()
	names := make([]string, 0, len(workers))
	for i := range workers {
		names = append(names, workers[i].Name)
	}
	return names
}

// DefaultWorkerRoles is the role mapping a cluster starts with, before its
// user sets one.
func DefaultWorkerRoles() []v1.Role { return agent.DefaultRoles() }

// RolesProblem is why a mapping cannot be kept, or "" when it can: beyond
// the contract's own checks, every role must run on an agent that can host a
// resident worker.
func RolesProblem(roles v1.Roles) string {
	if why := roles.Problem(); why != "" {
		return why
	}
	for _, r := range roles.Roles {
		if _, ok := WorkerPool(r.Agent); !ok {
			return fmt.Sprintf("role %q runs on %q, which cannot host a worker; the agents that can are %s",
				r.Name, r.Agent, strings.Join(WorkerAgents(), ", "))
		}
	}
	return ""
}

// DefaultWorkerAgent is the worker agent a request that names none gets.
func DefaultWorkerAgent() string { return agent.DefaultWorker }
