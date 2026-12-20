package agent

import (
	"bufio"
	"io/fs"
	"os"
	"slices"
	"strings"
	"testing"
)

// repo is the repository's root.
func repo(t *testing.T) *os.Root {
	t.Helper()
	r, err := os.OpenRoot("../../..")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := r.Close(); err != nil {
			t.Error(err)
		}
	})
	return r
}

// imageCommand is the COMMAND an agent's images/agent/agents/<name>/agent.env
// sets, or "" when there is no such file.
func imageCommand(r *os.Root, name string) string {
	raw, err := r.ReadFile("images/agent/agents/" + name + "/agent.env")
	if err != nil {
		return ""
	}
	sc := bufio.NewScanner(strings.NewReader(string(raw)))
	for sc.Scan() {
		if v, ok := strings.CutPrefix(strings.TrimSpace(sc.Text()), "COMMAND="); ok {
			return v
		}
	}
	return ""
}

// An agent is two things that must agree: this catalogue's entry and the
// snapshot that installs its CLI (snapshot.yml, via the installer
// directory images/agent/agents/<name>). One snapshot pool serves every
// agent; the CLI is picked inside the sandbox, not by pool.
func TestEveryAgentIsInTheSnapshot(t *testing.T) {
	r := repo(t)
	snap, err := r.ReadFile("snapshot.yml")
	if err != nil {
		t.Fatal(err)
	}
	pools, err := r.ReadFile("k8s/snapshot-pool.yaml")
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]bool{}
	for _, a := range All() {
		names[a.Name] = true
		if got := imageCommand(r, a.Name); got != a.Command {
			t.Errorf("%s: images/agent/agents/%s/agent.env sets COMMAND=%q, want %q", a.Name, a.Name, got, a.Command)
		}
		if !strings.Contains(string(snap), "- { name: "+a.Name+",") {
			t.Errorf("%s: snapshot.yml has no agent entry; add it with a version", a.Name)
		}
		if a.Label == "" || len(a.Models) == 0 || a.Task == "" || strings.Count(a.Task, "%s") != 1 {
			t.Errorf("%s: incomplete entry %+v", a.Name, a)
		}
	}
	for _, want := range []string{
		"name: snapshot-template\n",
		"name: snapshot-pool\n",
		"image: ghcr.io/tmih06/nightshift-snapshot:latest\n",
	} {
		if !strings.Contains(string(pools), want) {
			t.Errorf("k8s/snapshot-pool.yaml has no %q; run make snapshot-render", strings.TrimSpace(want))
		}
	}
	dirs, err := fs.ReadDir(r.FS(), "images/agent/agents")
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range dirs {
		if d.IsDir() && !names[d.Name()] {
			t.Errorf("images/agent/agents/%s has no catalogue entry", d.Name())
		}
	}
}

func TestMatchKeepsShortNamesToWholeWords(t *testing.T) {
	for s, want := range map[string]string{
		"pi-pool":                   "pi",
		"api-pool":                  "",
		"devin-template":            "devin",
		"my-claude-box":             "claude-code",
		"nightshift-devin:latest":   "devin",
		"legacy-agy-sandbox":        "agy",
		"agyle-pool":                "",
		"image: nightshift-codex:1": "codex",
	} {
		got, _ := Match(s)
		if got.Name != want {
			t.Errorf("Match(%q) = %q, want %q", s, got.Name, want)
		}
	}
}

func TestHarnessEndsWithTheCLIDefault(t *testing.T) {
	for _, a := range All() {
		h := a.Harness()
		last := h.Models[len(h.Models)-1]
		if h.Name != a.Name || h.Command != a.Command || last.ID != "" || last.Label != "default" {
			t.Errorf("%s: harness = %+v", a.Name, h)
		}
		if len(h.Models) != len(a.Models)+1 {
			t.Errorf("%s: harness models = %d, want %d", a.Name, len(h.Models), len(a.Models)+1)
		}
	}
}

func TestCommandsAreEveryCLIOnce(t *testing.T) {
	cmds := Commands()
	if len(cmds) != len(All()) {
		t.Fatalf("commands = %v", cmds)
	}
	for _, c := range cmds {
		if a, ok := ByCommand(c); !ok || a.Command != c {
			t.Errorf("ByCommand(%q) = %+v", c, a)
		}
	}
	sorted := slices.Clone(cmds)
	slices.Sort(sorted)
	if len(slices.Compact(sorted)) != len(cmds) {
		t.Errorf("a CLI is listed twice: %v", cmds)
	}
}

// A lead's request that names no agent still gets one, and every worker agent
// can say how its worker is hosted: without a program the controller has
// nothing to start.
func TestTheDefaultWorkerIsAWorker(t *testing.T) {
	a, ok := ByName(DefaultWorker)
	if !ok || a.Worker == nil {
		t.Fatalf("the default worker agent %q is not a worker agent", DefaultWorker)
	}
	for _, w := range Workers() {
		if w.Worker.Program == "" {
			t.Errorf("worker agent %s names no worker program", w.Name)
		}
		if w.Pool() != "snapshot-pool" {
			t.Errorf("worker agent %s has pool %q", w.Name, w.Pool())
		}
	}
}

func TestWorkersAreTheAgentsThatCanBeWorkers(t *testing.T) {
	workers := Workers()
	names := make([]string, 0, len(workers))
	for i := range workers {
		names = append(names, workers[i].Name)
	}
	if !slices.Contains(names, DefaultWorker) {
		t.Errorf("Workers() = %v, want it to hold %s", names, DefaultWorker)
	}
	if _, ok := ByName("no-such-agent"); ok {
		t.Error("ByName found an agent that is not catalogued")
	}
}

// Devin is the one agent that runs as a resident worker: the default
// every request lands on when it names no worker agent.
func TestDevinIsTheOnlyResidentWorker(t *testing.T) {
	workers := Workers()
	if len(workers) != 1 {
		t.Fatalf("resident worker agents = %d, want exactly 1", len(workers))
	}
	if workers[0].Name != "devin" {
		t.Errorf("the resident worker agent = %q, want devin", workers[0].Name)
	}
	if DefaultWorker != "devin" {
		t.Errorf("DefaultWorker = %q, want devin", DefaultWorker)
	}
	if workers[0].Worker == nil || workers[0].Worker.Program != "nightshift-acp-worker" {
		t.Errorf("worker program = %+v, want nightshift-acp-worker", workers[0].Worker)
	}
}
