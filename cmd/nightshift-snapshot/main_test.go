package main

import (
	"os"
	"strings"
	"testing"
)

// testBuilder loads the committed snapshot definition.
func testBuilder(t *testing.T) builder {
	t.Helper()
	b := builder{
		root:     "../..",
		ymlPath:  "../../snapshot.yml",
		suggPath: "../../snapshot.suggestions.yaml",
	}
	if err := b.load(); err != nil {
		t.Fatal(err)
	}
	return b
}

// The committed pool must be exactly what the builder renders for the
// committed snapshot.yml, so the two never drift apart.
func TestRenderMatchesCommittedPool(t *testing.T) {
	b := testBuilder(t)
	b.o.image = "ghcr.io/tmih06/nightshift-snapshot:latest"
	rendered, err := b.renderPool()
	if err != nil {
		t.Fatal(err)
	}
	committed, err := os.ReadFile("../../k8s/snapshot-pool.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(rendered) != strings.TrimSpace(string(committed)) {
		t.Errorf("k8s/snapshot-pool.yaml is stale; run: make snapshot-render")
	}
}

func TestRenderDockerfileInstallsEveryAgent(t *testing.T) {
	b := testBuilder(t)
	out, err := b.renderDockerfile(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, agent := range b.snap.Agents {
		want := "agent.sh install " + agent.Name + " " + agent.Version
		if !strings.Contains(out, want) {
			t.Errorf("generated Dockerfile lacks %q", want)
		}
	}
}

// The daemon's selection filters the snapshot's agents in file order;
// no selection (or an empty one) builds everything snapshot.yml names.
func TestFilterAgentsKeepsSnapshotOrder(t *testing.T) {
	snap := snapshot{Agents: []agentEntry{
		{Name: "pi", Version: "1"}, {Name: "codex", Version: "2"}, {Name: "devin", Version: "3"},
	}}
	got := filterAgents(snap, []string{"devin", "pi"})
	if len(got.Agents) != 2 || got.Agents[0].Name != "pi" || got.Agents[1].Name != "devin" {
		t.Errorf("filtered agents = %v, want [pi devin] in snapshot order", agentNames(got))
	}
	if all := filterAgents(snap, nil); len(all.Agents) != 3 {
		t.Errorf("empty selection kept %d agents, want all 3", len(all.Agents))
	}
}
