package runs

import (
	"errors"
	"strings"
	"testing"

	v1 "github.com/tmih06/nightshift/api/v1"
	"github.com/tmih06/nightshift/internal/services/checkout"
)

// The launch and status scripts run whatever worker program the agent's
// catalogue entry names. A second agent is a catalogue entry, not an edit here.
func TestScriptsRunTheWorkerProgramTheAgentNames(t *testing.T) {
	acme := checkout.Worker{Program: "acme-worker"}
	launch := residentAgentScript(residentLaunchSpec{
		worker: acme, dir: "/work", id: "wk-1", model: "model-x",
		linkURL: "https://link.internal/v1/link/wk-1", linkPlaceholder: v1.LinkPlaceholder("wk-1", "t"),
	})
	for _, want := range []string{"acme-worker durable run --resident", "acme-worker durable resume", "acme-worker link"} {
		if !strings.Contains(launch, want) {
			t.Errorf("the launch script lacks %q:\n%s", want, launch)
		}
	}
	// No extension to pin means nothing to pass or to migrate to.
	for _, unwanted := range []string{"--extension", "durable enable", "ompig"} {
		if strings.Contains(launch, unwanted) {
			t.Errorf("the launch script of a worker with no extension holds %q:\n%s", unwanted, launch)
		}
	}
	status := residentStatusScript(acme, "/work")
	if !strings.Contains(status, "acme-worker durable status") || strings.Contains(status, "ompig") {
		t.Errorf("the status script does not run the agent's program:\n%s", status)
	}
}

// One program can host several agents and be told which; the arguments come
// right after the program on every command it runs.
func TestAWorkersArgumentsFollowItsProgramOnEveryCommand(t *testing.T) {
	multi := checkout.Worker{Program: "hub", Args: []string{"--agent", "acme"}}
	launch := residentAgentScript(residentLaunchSpec{
		worker: multi, dir: "/work", id: "wk-1", model: "m", linkURL: "https://link.internal/v1/link/wk-1", linkPlaceholder: "p",
	})
	for _, want := range []string{"hub '--agent' acme durable run", "hub '--agent' acme durable resume", "hub '--agent' acme link"} {
		if !strings.Contains(launch, want) {
			t.Errorf("the launch script lacks %q:\n%s", want, launch)
		}
	}
	if status := residentStatusScript(multi, "/work"); !strings.Contains(status, "hub '--agent' acme durable status") {
		t.Errorf("the status script lacks the arguments:\n%s", status)
	}
}

func TestAPinnedWorkerIsMigratedBeforeItResumes(t *testing.T) {
	pinned := checkout.Worker{Program: "acme-worker", Extension: "acme@1"}
	script := residentAgentScript(residentLaunchSpec{
		worker: pinned, dir: "/work", id: "wk-1", model: "model-x", linkURL: "https://link.internal/v1/link/wk-1",
	})
	enable := strings.Index(script, "acme-worker durable enable --extension acme@1")
	resume := strings.Index(script, "acme-worker durable resume")
	if enable < 0 || resume < 0 || enable > resume {
		t.Errorf("the script does not enable the pin before it resumes:\n%s", script)
	}
	if !strings.Contains(script, "acme-worker durable run --resident --extension acme@1") {
		t.Errorf("the script does not start the worker under its pin:\n%s", script)
	}
}

func TestARequestResolvesTheAgentItNamesToItsPool(t *testing.T) {
	def, _ := checkout.WorkerPool("")
	for _, tc := range []struct {
		name     string
		req      v1.RunRequest
		wantPool string
		wantErr  string
	}{
		{"a resident request naming nothing gets the default worker", v1.RunRequest{Resident: true}, def, ""},
		{"an agent that is a worker", v1.RunRequest{Resident: true, Agent: "ompig-slim"}, "snapshot-pool", ""},
		{"an agent that is a worker too", v1.RunRequest{Resident: true, Agent: "devin"}, "snapshot-pool", ""},
		{"an agent that is not a worker", v1.RunRequest{Resident: true, Agent: "pi"}, "", "workers run on: "},
		{"an agent that does not exist", v1.RunRequest{Resident: true, Agent: "nope"}, "", `agent "nope"`},
		{"a one-shot run on any agent", v1.RunRequest{Agent: "pi"}, "snapshot-pool", ""},
		{"a pool wins over an agent", v1.RunRequest{Resident: true, Pool: "ompig-slim-pool", Agent: "pi"}, "ompig-slim-pool", ""},
	} {
		got, err := resolveAgentPool(tc.req)
		var invalid *checkout.InvalidError
		switch {
		case tc.wantErr != "":
			if !errors.As(err, &invalid) || !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("%s: err = %v, want one saying %q", tc.name, err, tc.wantErr)
			}
		case err != nil:
			t.Errorf("%s: %v", tc.name, err)
		case got.Pool != tc.wantPool || got.Agent != "":
			t.Errorf("%s: pool %q agent %q, want pool %q and no agent", tc.name, got.Pool, got.Agent, tc.wantPool)
		}
	}
}

// Asking by agent and by pool is one request, so the idempotency digest of a
// worker must not tell them apart.
func TestAskingByAgentOrByPoolMakesTheSameWorker(t *testing.T) {
	byAgent, err := resolveAgentPool(v1.RunRequest{Resident: true, Agent: "ompig-slim", Prompt: "x", Parent: "l", Name: "n"})
	if err != nil {
		t.Fatal(err)
	}
	byPool, err := resolveAgentPool(v1.RunRequest{Resident: true, Pool: "snapshot-pool", Prompt: "x", Parent: "l", Name: "n"})
	if err != nil {
		t.Fatal(err)
	}
	a, errA := newWorkerObject(byAgent)
	b, errB := newWorkerObject(byPool)
	if errA != nil || errB != nil {
		t.Fatal(errA, errB)
	}
	if a.Spec.Digest != b.Spec.Digest {
		t.Errorf("digests differ: %s vs %s", a.Spec.Digest, b.Spec.Digest)
	}
}

func TestAPoolWithNoWorkerAgentCannotHostAResidentWorker(t *testing.T) {
	_, _, err := residentLaunch("pi-pool", "pi-template", "")
	var invalid *checkout.InvalidError
	if !errors.As(err, &invalid) || !strings.Contains(err.Error(), "resident worker") {
		t.Errorf("err = %v, want an InvalidError about resident workers", err)
	}
}
