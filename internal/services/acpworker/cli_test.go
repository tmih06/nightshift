package acpworker

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

func runCLI(t *testing.T, args ...string) (stdout, stderr string, code int) {
	t.Helper()
	var out, errOut bytes.Buffer
	if err := dispatch(t.Context(), args, &out, &errOut); err != nil {
		return out.String(), err.Error(), 1
	}
	return out.String(), errOut.String(), 0
}

func TestStatusPrintsTheReceiptOfAConversation(t *testing.T) {
	dir, _ := conversation(t)
	out, _, code := runCLI(t, "--agent", "devin", "durable", "status", "--state", dir)
	if code != 0 {
		t.Fatalf("status failed: %s", out)
	}
	var receipt map[string]any
	if err := json.Unmarshal([]byte(out), &receipt); err != nil {
		t.Fatalf("the receipt is not JSON: %q: %v", out, err)
	}
	if receipt["request_id"] != "wk-1" || receipt["status"] != "pending" {
		t.Errorf("receipt = %v", receipt)
	}
}

func TestStatusOfAnEmptyDirectoryIsAnError(t *testing.T) {
	if _, msg, code := runCLI(t, "durable", "status", "--state", t.TempDir()); code == 0 || !strings.Contains(msg, "no conversation") {
		t.Errorf("code = %d, msg = %q", code, msg)
	}
}

func TestEnableHasNothingToPin(t *testing.T) {
	if _, msg, code := runCLI(t, "--agent", "devin", "durable", "enable", "--extension", "x@1", "--state", t.TempDir()); code != 0 {
		t.Errorf("enable failed: %s", msg)
	}
}

func TestTheCommandLineRefusesWhatItCannotRun(t *testing.T) {
	state := t.TempDir()
	for name, args := range map[string][]string{
		"nothing":                {},
		"an unknown command":     {"nope"},
		"durable alone":          {"durable"},
		"an unknown durable one": {"--agent", "devin", "durable", "nap", "--state", state},
		"no state":               {"--agent", "devin", "durable", "status"},
		"a bad flag":             {"--agent", "devin", "durable", "status", "--nope"},
		"run without a prompt":   {"--agent", "devin", "durable", "run", "--state", state, "--request-id", "r", "--cwd", state},
		"run without an agent":   {"durable", "run", "--state", state, "--request-id", "r", "--cwd", state, "--", "go"},
		"link without a url":     {"link", "--state", state},
		"a bad link flag":        {"link", "--nope"},
	} {
		if _, msg, code := runCLI(t, args...); code == 0 {
			t.Errorf("%s was accepted: %s", name, msg)
		}
	}
}

func TestOnlyKnownAgentsHaveProfiles(t *testing.T) {
	if p, err := ProfileFor("devin"); err != nil || p.Name != "devin" || p.Mode != "bypass" {
		t.Errorf("devin = %+v, %v", p, err)
	}
	if _, err := ProfileFor("nobody"); err == nil {
		t.Error("an agent with no profile was hosted")
	}
	got := (Profile{Command: []string{"agent", "acp"}, ModelFlag: "--model"}).argv("m")
	if strings.Join(got, " ") != "agent acp --model m" {
		t.Errorf("argv = %v", got)
	}
}
