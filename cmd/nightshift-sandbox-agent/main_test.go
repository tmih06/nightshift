package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestPairT3RunsTheCLIFromTheConfiguredDirectory(t *testing.T) {
	bin := t.TempDir()
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	t3Dir := t.TempDir()
	t.Setenv("EXPECTED_T3_DIR", t3Dir)
	script := `#!/bin/sh
set -eu
test "$PWD" = "$EXPECTED_T3_DIR"
test "$*" = "./bin.mjs auth pairing create --ttl 2m --json"
printf '%s' '{"credential":"fixture-pairing"}'
`
	if err := os.WriteFile(filepath.Join(bin, "node"), []byte(script), 0o600); err != nil {
		t.Errorf("install fake Node: %v", err)
		return
	}
	chmod := exec.CommandContext(t.Context(), "chmod", "700", "node")
	chmod.Dir = bin
	if err := chmod.Run(); err != nil {
		t.Errorf("make fake Node executable: %v", err)
		return
	}
	token, err := pairT3(t.Context(), t3Dir)
	if err != nil || token != "fixture-pairing" {
		t.Errorf("pairing returned %q, %v", token, err)
	}
	if _, err := pairT3(t.Context(), bin); err == nil {
		t.Errorf("pairing unexpectedly worked from the wrong directory")
	}
}
