package manifest

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"testing"
	"time"
)

// k8s/warmpool.yaml is k8s/warmpool.sh's output, so an agent's template comes
// from its directory under images/agent/agents and nowhere else.
func TestWarmPoolIsWhatTheAgentsRender(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	got, err := exec.CommandContext(ctx, "bash", "../../../k8s/warmpool.sh").Output()
	if err != nil {
		t.Fatalf("k8s/warmpool.sh: %v", err)
	}
	want, err := os.ReadFile("../../../k8s/warmpool.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Error("k8s/warmpool.yaml differs from what k8s/warmpool.sh renders; run make warmpool")
	}
}

// A Devin sandbox starts acting without asking, as agy's does, and keeps the
// version its image was built and tested with.
func TestDevinSandboxBootsReadyToRun(t *testing.T) {
	if _, err := exec.LookPath("jq"); err != nil {
		t.Fatalf("jq is required to test the devin template: %v", err)
	}
	homeDir := t.TempDir()
	home := openRoot(t, homeDir)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	script := templateScript(t, "devin-template")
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

// An ompig-slim sandbox seeds ~/.pi/agent/auth.json from the Devin placeholder
// login when present, without naming any real account or clobbering existing
// credentials.
func TestOmpigSlimSandboxBootsWithDevinLogin(t *testing.T) {
	if _, err := exec.LookPath("jq"); err != nil {
		t.Fatalf("jq is required to test the ompig-slim template: %v", err)
	}
	script := templateScript(t, "ompig-slim-template")
	boot := script[:len(script)-len("exec sleep infinity\n")]
	runBoot := func(t *testing.T, homeDir string) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, "sh", "-c", `eval "$SCRIPT"`)
		cmd.Env = append(os.Environ(), "HOME="+homeDir, "SCRIPT="+boot)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("template script: %v\n%s", err, out)
		}
	}

	t.Run("seeds auth.json from devin placeholder", func(t *testing.T) {
		homeDir := t.TempDir()
		home := openRoot(t, homeDir)
		if err := home.MkdirAll(".local/share/devin", 0o700); err != nil {
			t.Fatal(err)
		}
		const ph = "nightshift:secret:DEVIN_ACCESS_TOKEN"
		if err := home.WriteFile(".local/share/devin/credentials.toml", []byte("windsurf_api_key = \""+ph+"\"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		runBoot(t, homeDir)
		raw, err := home.ReadFile(".pi/agent/auth.json")
		if err != nil {
			t.Fatal(err)
		}
		var auth struct {
			Devin struct {
				Type    string `json:"type"`
				Access  string `json:"access"`
				Refresh string `json:"refresh"`
				Expires int64  `json:"expires"`
				Email   string `json:"email"`
			} `json:"devin"`
		}
		if err := json.Unmarshal(raw, &auth); err != nil {
			t.Fatalf("parse auth.json: %v\n%s", err, raw)
		}
		if auth.Devin.Type != "oauth" || auth.Devin.Access != ph || auth.Devin.Refresh != ph ||
			auth.Devin.Expires != 9007199254740991 || auth.Devin.Email != "nightshift@proxy.local" {
			t.Errorf("auth.json = %s", raw)
		}
	})

	t.Run("does not create auth.json without devin credentials", func(t *testing.T) {
		homeDir := t.TempDir()
		home := openRoot(t, homeDir)
		runBoot(t, homeDir)
		if _, err := home.Stat(".pi/agent/auth.json"); err == nil {
			t.Error("boot created auth.json with no Devin credentials present")
		}
	})

	t.Run("preserves existing agent.db", func(t *testing.T) {
		homeDir := t.TempDir()
		home := openRoot(t, homeDir)
		if err := home.MkdirAll(".local/share/devin", 0o700); err != nil {
			t.Fatal(err)
		}
		if err := home.WriteFile(".local/share/devin/credentials.toml", []byte("windsurf_api_key = \"nightshift:secret:DEVIN_ACCESS_TOKEN\"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := home.MkdirAll(".pi/agent", 0o700); err != nil {
			t.Fatal(err)
		}
		if err := home.WriteFile(".pi/agent/agent.db", []byte("existing"), 0o600); err != nil {
			t.Fatal(err)
		}
		runBoot(t, homeDir)
		if _, err := home.Stat(".pi/agent/auth.json"); err == nil {
			t.Error("boot wrote auth.json even though agent.db already existed")
		}
	})
}
