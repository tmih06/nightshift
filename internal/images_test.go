package internal_test

import (
	"context"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Each service image copies only the directories it names, so a new import can
// build everywhere but in the image. This follows every first-party import from
// each program and fails for one its Dockerfile leaves out.
func TestImagesCopyEveryPackageTheirProgramImports(t *testing.T) {
	root := repoRoot(t)
	for image, program := range map[string]string{
		"egress":      "cmd/egress-proxy",
		"auth":        "cmd/nightshift-auth",
		"nightshiftd": "cmd/nightshiftd",
	} {
		raw, err := fs.ReadFile(os.DirFS(root), "images/"+image+"/Dockerfile")
		if err != nil {
			t.Fatal(err)
		}
		var copied []string
		for line := range strings.Lines(string(raw)) {
			if fields := strings.Fields(line); len(fields) == 3 && fields[0] == "COPY" && strings.HasPrefix(fields[2], "./") {
				copied = append(copied, fields[1])
			}
		}
		seen := map[string]bool{program: true}
		for queue := []string{program}; len(queue) > 0; queue = queue[1:] {
			dir := queue[0]
			if !underOne(dir, copied) {
				t.Errorf("images/%s/Dockerfile does not copy %s, which %s imports", image, dir, program)
			}
			for _, imported := range firstPartyImports(t, filepath.Join(root, dir)) {
				if !seen[imported] {
					seen[imported] = true
					queue = append(queue, imported)
				}
			}
		}
	}
}

// The snapshot template builds the ACP worker from the repository passed
// as the `nightshift` build context, so it too must copy everything the
// program imports.
func TestTheSnapshotTemplateCopiesEveryPackageTheACPWorkerImports(t *testing.T) {
	root := repoRoot(t)
	raw, err := fs.ReadFile(os.DirFS(root), "scripts/snapshot/Dockerfile.tmpl")
	if err != nil {
		t.Fatal(err)
	}
	var copied []string
	for line := range strings.Lines(string(raw)) {
		if fields := strings.Fields(line); len(fields) == 4 && fields[0] == "COPY" && fields[1] == "--from=nightshift" && strings.HasPrefix(fields[3], "./") {
			copied = append(copied, fields[2])
		}
	}
	const program = "cmd/nightshift-acp-worker"
	seen := map[string]bool{program: true}
	for queue := []string{program}; len(queue) > 0; queue = queue[1:] {
		if !underOne(queue[0], copied) {
			t.Errorf("scripts/snapshot/Dockerfile.tmpl does not copy %s, which %s imports", queue[0], program)
		}
		for _, imported := range firstPartyImports(t, filepath.Join(root, queue[0])) {
			if !seen[imported] {
				seen[imported] = true
				queue = append(queue, imported)
			}
		}
	}
}

func underOne(dir string, trees []string) bool {
	for _, tree := range trees {
		if dir == tree || strings.HasPrefix(dir, tree+"/") {
			return true
		}
	}
	return false
}

func firstPartyImports(t *testing.T, dir string) []string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(dir, "*.go"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no Go files in %s: %v", dir, err)
	}
	var out []string
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		parsed, err := parser.ParseFile(token.NewFileSet(), file, nil, parser.ImportsOnly)
		if err != nil {
			t.Fatal(err)
		}
		for _, spec := range parsed.Imports {
			path, err := strconv.Unquote(spec.Path.Value)
			if err != nil {
				t.Fatal(err)
			}
			if rel, ok := strings.CutPrefix(path, module); ok {
				out = append(out, rel)
			}
		}
	}
	return out
}

// agent.sh verifies an install by running "$COMMAND --version" and matching
// the pinned version: a matching output installs, a mismatching one is
// rejected. Only stable semver versions are accepted, in install and latest
// resolution alike, so a pre-release is refused before any installer runs.
func TestAgentInstallRejectsVersionMismatch(t *testing.T) {
	root := repoRoot(t)
	raw, err := fs.ReadFile(os.DirFS(root), "images/agent/agent.sh")
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()

	// A pre-release is refused before any installer runs.
	cmd := exec.CommandContext(ctx, "bash")
	cmd.Args = append(cmd.Args, filepath.Join(root, "images", "agent", "agent.sh"), "install", "pi", "1.2.3-beta.1")
	if out, err := cmd.CombinedOutput(); err == nil || !strings.Contains(string(out), "refusing non-stable version") {
		t.Errorf("install accepted a prerelease version: err=%v out=%s", err, out)
	}

	// Latest resolution refuses a pre-release the same way, so an
	// unpinned build can never resolve to one.
	latestDir := t.TempDir()
	latestAgent := filepath.Join(latestDir, "agents", "fake")
	if err := os.MkdirAll(latestAgent, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(latestDir, "agent.sh"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(latestAgent, "agent.env"), []byte("COMMAND=fake\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(latestAgent, "latest.sh"), []byte("#!/usr/bin/env bash\necho 1.2.3-beta.1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	latest := exec.CommandContext(ctx, "bash")
	latest.Args = append(latest.Args, filepath.Join(latestDir, "agent.sh"), "latest", "fake")
	latestOut, latestErr := latest.CombinedOutput()
	if latestErr == nil {
		t.Errorf("latest accepted a prerelease version: out=%s", latestOut)
	}
	if !strings.Contains(string(latestOut), "refusing non-stable version") {
		t.Errorf("latest refusal does not say why: out=%s", latestOut)
	}

	runCase := func(t *testing.T, flagOut string) error {
		t.Helper()
		dir := t.TempDir()
		binDir := filepath.Join(dir, "bin")
		agentDir := filepath.Join(dir, "agents", "fake")
		for _, d := range []string{binDir, agentDir} {
			if err := os.MkdirAll(d, 0o750); err != nil {
				t.Fatal(err)
			}
		}
		env := "COMMAND=fake\n"
		if err := os.WriteFile(filepath.Join(agentDir, "agent.env"), []byte(env), 0o600); err != nil {
			t.Fatal(err)
		}
		stub := "#!/bin/sh\ncase \"${1:-}\" in\n" +
			"  --version) echo " + flagOut + ";;\n" +
			"esac\n"
		installer := "#!/usr/bin/env bash\nset -euo pipefail\n" +
			"cat > \"$BIN_DIR/fake\" <<'STUB'\n" + stub + "STUB\nchmod 755 \"$BIN_DIR/fake\"\n"
		if err := os.WriteFile(filepath.Join(agentDir, "install.sh"), []byte(installer), 0o600); err != nil {
			t.Fatal(err)
		}
		stamped := strings.ReplaceAll(string(raw), "/etc/nightshift-agent", filepath.Join(dir, "nightshift-agent"))
		script := filepath.Join(dir, "agent.sh")
		if err := os.WriteFile(script, []byte(stamped), 0o600); err != nil {
			t.Fatal(err)
		}
		cmd := exec.CommandContext(ctx, "sh", "-c", `exec bash "$SCRIPT" install fake 1.2.3`)
		cmd.Env = append(os.Environ(),
			"SCRIPT="+script,
			"BIN_DIR="+binDir,
			"PATH="+binDir+string(os.PathListSeparator)+os.Getenv("PATH"),
		)
		_, err := cmd.CombinedOutput()
		return err
	}

	if err := runCase(t, "fake 1.2.3"); err != nil {
		t.Errorf("install rejected an agent whose --version matches: %v", err)
	}
	if err := runCase(t, "fake 1.2.4"); err == nil {
		t.Error("install accepted an agent whose --version names another version")
	}
}
