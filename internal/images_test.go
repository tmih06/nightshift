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

// Stable-only agents must continue rejecting pre-releases while ompig-slim
// opts into pre-releases (for durable --resident and link) and check.sh rejects
// binaries lacking either capability.
func TestOmpigSlimImageAllowsPrereleaseAndChecksDurableCapabilities(t *testing.T) {
	root := repoRoot(t)
	agentScript := filepath.Join(root, "images", "agent", "agent.sh")
	checkScript := filepath.Join(root, "images", "agent", "agents", "ompig-slim", "check.sh")

	runScript := func(ctx context.Context, binDir, script, agent, version string) ([]byte, error) {
		cmd := exec.CommandContext(ctx, "sh", "-c",
			`if [ -n "$BIN" ]; then chmod 700 "$BIN"/*; PATH="$BIN:$PATH"; fi; if [ -n "$AGENT" ]; then exec bash "$SCRIPT" install "$AGENT" "$VERSION"; else exec bash "$SCRIPT"; fi`)
		cmd.Env = append(os.Environ(),
			"BIN="+binDir,
			"SCRIPT="+script,
			"AGENT="+agent,
			"VERSION="+version,
		)
		return cmd.CombinedOutput()
	}

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	// Stable-only agent refuses a pre-release before running any installer.
	out, err := runScript(ctx, "", agentScript, "pi", "1.2.3-beta.1")
	if err == nil || !strings.Contains(string(out), "refusing non-stable version") {
		t.Errorf("stable agent accepted prerelease: err=%v out=%s", err, out)
	}
	// ompig-slim still refuses non-semver garbage.
	out, err = runScript(ctx, "", agentScript, "ompig-slim", "not-a-version")
	if err == nil || !strings.Contains(string(out), "refusing invalid version") {
		t.Errorf("ompig-slim accepted invalid version: err=%v out=%s", err, out)
	}

	// check.sh passes on a binary supporting durable run --resident and durable link.
	goodDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(goodDir, "ompig-slim"), []byte("#!/bin/sh\necho '--state is required' >&2\nexit 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := runScript(ctx, goodDir, checkScript, "", ""); err != nil {
		t.Errorf("check.sh failed on capable binary: %v\n%s", err, out)
	}

	// check.sh fails on an 0.2.7-like binary lacking durable link.
	oldDir := t.TempDir()
	oldStub := `#!/bin/sh
if [ "$2" = "link" ]; then
  echo 'unknown durable command "link"' >&2
else
  echo '--state is required' >&2
fi
exit 1
`
	if err := os.WriteFile(filepath.Join(oldDir, "ompig-slim"), []byte(oldStub), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := runScript(ctx, oldDir, checkScript, "", ""); err == nil {
		t.Errorf("check.sh accepted binary without durable link: %s", out)
	}
}
