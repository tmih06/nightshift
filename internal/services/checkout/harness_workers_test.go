package checkout

import (
	"strings"
	"testing"
)

func TestWorkerHelpersFollowTheCatalogue(t *testing.T) {
	if w, ok := WorkerForPool("devin-pool"); !ok || w.Program == "" {
		t.Errorf("devin-pool = %+v, %v", w, ok)
	}
	if _, ok := WorkerForPool("pi-pool"); ok {
		t.Error("pi is not a worker agent")
	}
	if _, ok := WorkerForPool("base-pool"); ok {
		t.Error("the base pool hosts a worker")
	}
	if _, ok := WorkerForPool("nothing"); ok {
		t.Error("an unknown pool hosts a worker")
	}
	if pool, ok := AgentPool("devin"); !ok || pool != "snapshot-pool" {
		t.Errorf("AgentPool(devin) = %q, %v", pool, ok)
	}
	if _, ok := AgentPool("nobody"); ok {
		t.Error("an unknown agent has a pool")
	}
	if pool, ok := WorkerPool(""); !ok || pool != "snapshot-pool" {
		t.Errorf("the default worker pool = %q, %v", pool, ok)
	}
	if _, ok := WorkerPool("pi"); ok {
		t.Error("pi is not a worker agent")
	}
	names := strings.Join(WorkerAgents(), " ")
	if !strings.Contains(names, "devin") || !strings.Contains(names, DefaultWorkerAgent()) {
		t.Errorf("worker agents = %s", names)
	}
	if got := WorkerAgents(); len(got) != 1 || got[0] != "devin" {
		t.Errorf("WorkerAgents() = %v, want exactly [devin]", got)
	}
	if pool, ok := WorkerPool("devin"); !ok || pool != "snapshot-pool" {
		t.Errorf("WorkerPool(devin) = %q, %v, want snapshot-pool", pool, ok)
	}
}
