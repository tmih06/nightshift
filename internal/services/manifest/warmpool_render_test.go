package manifest

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// k8s/snapshot-pool.yaml is nightshift-snapshot -render's output for the
// committed snapshot.yml, boot scripts inlined from the installer library.
func TestSnapshotPoolIsWhatTheBuilderRenders(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 180*time.Second)
	defer cancel()
	out := t.TempDir() + "/snapshot-pool.yaml"
	cmd := exec.CommandContext(ctx, "go")
	cmd.Args = append(cmd.Args, "run", "./cmd/nightshift-snapshot", "-render", "-out", out)
	cmd.Dir = "../../.."
	if combined, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("nightshift-snapshot -render: %v\n%s", err, combined)
	}
	got, err := os.ReadFile(filepath.Clean(out))
	if err != nil {
		t.Fatal(err)
	}
	want, err := os.ReadFile("../../../k8s/snapshot-pool.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Error("k8s/snapshot-pool.yaml differs from what the builder renders; run make snapshot-render")
	}
}

// A Devin sandbox starts acting without asking, as agy's does.
func TestDevinSandboxBootsReadyToRun(t *testing.T) {
	if _, err := exec.LookPath("jq"); err != nil {
		t.Fatalf("jq is required to test the devin template: %v", err)
	}
	homeDir := t.TempDir()
	home := openRoot(t, homeDir)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	script := templateScript(t, "snapshot-template")
	cmd := exec.CommandContext(ctx, "sh", "-c", `eval "$SCRIPT"`)
	cmd.Env = append(os.Environ(), "HOME="+homeDir, "SCRIPT="+script[:len(script)-len("exec sleep infinity\n")])
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("template script: %v\n%s", err, out)
	}
	raw, err := home.ReadFile(".config/devin/config.json")
	if err != nil {
		t.Fatal(err)
	}
	var cfg struct {
		Mode   string `json:"permission_mode"`
		Update *bool  `json:"auto_update"`
		Proxy  struct {
			Gzip *bool `json:"gzip"`
		} `json:"proxy"`
	}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.Mode != "dangerous" || cfg.Update == nil || *cfg.Update || cfg.Proxy.Gzip == nil || *cfg.Proxy.Gzip {
		t.Errorf("devin config = %s, want permission_mode dangerous, auto_update false, and plain bodies", raw)
	}
}

// The snapshot template's start command unpacks the sandbox logins, runs
// the shipped agents' boot scripts, and holds the sandbox open. No boot
// script seeds one agent's login from another agent's placeholder.
func TestSnapshotTemplateBootsOnlyTheShippedAgents(t *testing.T) {
	script := templateScript(t, "snapshot-template")
	if !strings.Contains(script, "creds.tar") {
		t.Error("template start command does not unpack the sandbox logins")
	}
	if !strings.Contains(script, "tar -xf") {
		t.Error("template start command does not untar the sandbox logins")
	}
	if !strings.Contains(script, "# devin boot") {
		t.Error("template start command lacks the devin boot section")
	}
	if !strings.Contains(script, "# agy boot") {
		t.Error("template start command lacks the agy boot section")
	}
	if !strings.HasSuffix(strings.TrimSpace(script), "exec sleep infinity") {
		t.Error("template start command does not end holding the sandbox open")
	}
	if strings.Contains(script, ".pi/agent/auth.json") {
		t.Error("template start command still seeds a pi login at boot")
	}
	if strings.Contains(script, "windsurf_api_key") {
		t.Error("template start command still reads a devin credential at boot")
	}
}
