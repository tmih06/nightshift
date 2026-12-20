package internal_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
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

// Stable-only agents must continue rejecting pre-releases while ompig-slim
// opts into pre-releases (for durable --resident), and check.sh rejects a
// missing, stale, or unpinning ompig-nightshift-worker rather than falling
// back to ompig-slim's retired built-in durable link.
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

	slimStub := "#!/bin/sh\necho '--state is required' >&2\nexit 1\n"
	workerStub := func(version, pin, fallback string) []byte {
		return []byte("#!/bin/sh\ncase \"${1:-}\" in\n" +
			"  --version) echo " + version + "; exit 0;;\n" +
			"  --extension-id) echo " + pin + "; exit 0;;\n" +
			"esac\n" + fallback)
	}
	capable := "echo '--state is required' >&2\nexit 1\n"
	writePair := func(t *testing.T, worker []byte) string {
		t.Helper()
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "ompig-slim"), []byte(slimStub), 0o600); err != nil {
			t.Fatal(err)
		}
		if worker != nil {
			if err := os.WriteFile(filepath.Join(dir, "ompig-nightshift-worker"), worker, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		return dir
	}

	// check.sh passes on a capable ompig-slim beside a worker of the exact
	// version that pins nightshift-worker@1 and answers its probes.
	if out, err := runScript(ctx, writePair(t, workerStub("1.2.3", "nightshift-worker@1", capable)), checkScript, "", "1.2.3"); err != nil {
		t.Errorf("check.sh failed on an exact pinned worker: %v\n%s", err, out)
	}

	// check.sh fails without a worker binary, on a stale one, on a wrong pin,
	// and on one whose CLI lacks the extension commands.
	incapable := "echo 'error: unknown command' >&2\nexit 1\n"
	for name, worker := range map[string][]byte{
		"missing":    nil,
		"stale":      workerStub("1.2.2", "nightshift-worker@1", capable),
		"wrong pin":  workerStub("1.2.3", "other-extension@2", capable),
		"no pin":     workerStub("1.2.3", "", capable),
		"no durable": workerStub("1.2.3", "nightshift-worker@1", incapable),
	} {
		if out, err := runScript(ctx, writePair(t, worker), checkScript, "", "1.2.3"); err == nil {
			t.Errorf("check.sh accepted a %s worker: %s", name, out)
		}
	}
}

// agent.sh verifies an install with the version command the agent's
// agent.env names, never by assuming --version prints the release: an
// agent whose --version names its underlying runtime (ompig-slim's prints
// Pi's version) still installs when its own version command matches, and
// still fails when it does not. The default stays "$COMMAND --version".
func TestAgentInstallChecksTheAgentsOwnVersionCommand(t *testing.T) {
	root := repoRoot(t)
	raw, err := fs.ReadFile(os.DirFS(root), "images/agent/agent.sh")
	if err != nil {
		t.Fatal(err)
	}
	ompigEnv, err := fs.ReadFile(os.DirFS(root), "images/agent/agents/ompig-slim/agent.env")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(ompigEnv), `VERSION_COMMAND="ompig-slim version"`) {
		t.Errorf("ompig-slim agent.env lacks its version command, so its --version (Pi's version) would fail the image build:\n%s", ompigEnv)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()

	runCase := func(t *testing.T, versionCommand, flagOut, versionOut string) error {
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
		if versionCommand != "" {
			env += "VERSION_COMMAND=\"" + versionCommand + "\"\n"
		}
		if err := os.WriteFile(filepath.Join(agentDir, "agent.env"), []byte(env), 0o600); err != nil {
			t.Fatal(err)
		}
		stub := "#!/bin/sh\ncase \"${1:-}\" in\n" +
			"  --version) echo " + flagOut + ";;\n" +
			"  version) echo " + versionOut + ";;\n" +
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

	if err := runCase(t, "fake version", "runtime-9.9.9", "fake 1.2.3"); err != nil {
		t.Errorf("install rejected an agent whose version command matches while --version names a runtime: %v", err)
	}
	if err := runCase(t, "fake version", "runtime-9.9.9", "fake 1.2.4"); err == nil {
		t.Error("install accepted an agent whose version command names another version")
	}
	if err := runCase(t, "", "fake 1.2.3", "runtime-9.9.9"); err != nil {
		t.Errorf("install rejected an agent whose --version matches (the default): %v", err)
	}
}

// install.sh must fetch the worker archive the exact release publishes, check
// it against the published SHA-256, and lay it down at the archive's own path.
// A corrupt or missing archive, or an unsupported architecture, fails the
// image build rather than falling back to any older mechanism.
func TestOmpigSlimInstallVerifiesTheWorkerArchive(t *testing.T) {
	root := repoRoot(t)
	installScript := filepath.Join(root, "images", "agent", "agents", "ompig-slim", "install.sh")

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	curlStubPath := filepath.Join(t.TempDir(), "curl-fixture.sh")
	curlStub := `curl() {
out="" url=""
while [ $# -gt 0 ]; do
  case "$1" in
    -o) out=$2; shift 2;;
    -*) shift;;
    *) url=$1; shift;;
  esac
done
file="$FIXTURE_DIR/$(basename "$url")"
if [ ! -f "$file" ]; then echo "curl: (22) no such release asset" >&2; exit 22; fi
if [ -n "$out" ]; then cp "$file" "$out"; else cat "$file"; fi
}
`
	if err := os.WriteFile(curlStubPath, []byte(curlStub), 0o600); err != nil {
		t.Fatal(err)
	}

	// The double of ompig-slim's own release installer drops a fake ompig-slim
	// into the --dir it is handed, as the piped real installer would.
	installerDouble := `#!/usr/bin/env bash
dir=
while [ $# -gt 0 ]; do
  case "$1" in
    --dir) dir=$2; shift 2;;
    *) shift;;
  esac
done
mkdir -p "$dir"
printf '#!/bin/sh\necho slim-double\n' > "$dir/ompig-slim"
chmod 755 "$dir/ompig-slim"
`

	writeFixture := func(t *testing.T, arches ...string) string {
		t.Helper()
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "install.sh"), []byte(installerDouble), 0o600); err != nil {
			t.Fatal(err)
		}
		for _, arch := range arches {
			name := "ompig-nightshift-worker-linux-" + arch + ".tar.gz"
			archive := workerArchive(t, "worker-linux-"+arch)
			if err := os.WriteFile(filepath.Join(dir, name), archive, 0o600); err != nil {
				t.Fatal(err)
			}
			sum := sha256.Sum256(archive)
			if err := os.WriteFile(filepath.Join(dir, name+".sha256"), []byte(hex.EncodeToString(sum[:])+"  "+name+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		return dir
	}

	run := func(fixtureDir, targetArch string) (string, []byte, error) {
		binDir := t.TempDir()
		cmd := exec.CommandContext(ctx, "bash", "-c", `exec bash "$WORKER_INSTALL_SCRIPT"`)
		cmd.Env = append(os.Environ(),
			"BASH_ENV="+curlStubPath,
			"FIXTURE_DIR="+fixtureDir,
			"WORKER_INSTALL_SCRIPT="+installScript,
			"VERSION=1.2.3",
			"TARGETARCH="+targetArch,
			"BIN_DIR="+binDir,
		)
		out, err := cmd.CombinedOutput()
		return binDir, out, err
	}

	for target, releaseArch := range map[string]string{"amd64": "x64", "arm64": "arm64"} {
		binDir, out, err := run(writeFixture(t, "x64", "arm64"), target)
		if err != nil {
			t.Fatalf("install.sh failed for %s: %v\n%s", target, err, out)
		}
		worker := filepath.Join(binDir, "ompig-nightshift-worker")
		want := "worker-linux-" + releaseArch
		verify := exec.CommandContext(ctx, "bash", "-c", `exec "$WORKER_BINARY"`)
		verify.Env = append(os.Environ(), "WORKER_BINARY="+worker)
		if got, err := verify.CombinedOutput(); err != nil || strings.TrimSpace(string(got)) != want {
			t.Errorf("worker for %s: %q %v, want %q from the linux-%s archive", target, got, err, want, releaseArch)
		}
		if _, err := os.Stat(filepath.Join(binDir, "ompig-slim")); err != nil {
			t.Errorf("ompig-slim itself was not installed for %s: %v", target, err)
		}
	}

	// A corrupt archive fails its SHA-256 check and installs nothing.
	fixture := writeFixture(t, "x64")
	if err := os.WriteFile(filepath.Join(fixture, "ompig-nightshift-worker-linux-x64.tar.gz.sha256"),
		[]byte(strings.Repeat("0", 64)+"  ompig-nightshift-worker-linux-x64.tar.gz\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	binDir, out, err := run(fixture, "amd64")
	if err == nil {
		t.Errorf("install.sh accepted a corrupt worker archive: %s", out)
	}
	if _, statErr := os.Stat(filepath.Join(binDir, "ompig-nightshift-worker")); !os.IsNotExist(statErr) {
		t.Errorf("a corrupt archive left a worker binary behind: %v", statErr)
	}

	// A release without the worker asset fails rather than falling back.
	if _, out, err := run(writeFixture(t), "amd64"); err == nil {
		t.Errorf("install.sh continued without the worker archive: %s", out)
	}

	// An unsupported architecture never reaches the network.
	if _, out, err := run(writeFixture(t, "x64"), "ppc64"); err == nil || !strings.Contains(string(out), "TARGETARCH") {
		t.Errorf("install.sh accepted ppc64: err=%v out=%s", err, out)
	}
}

// workerArchive is the release layout: one directory holding the binary.
func workerArchive(t *testing.T, output string) []byte {
	t.Helper()
	body := []byte("#!/bin/sh\necho " + output + "\n")
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(&tar.Header{Name: "ompig-nightshift-worker/", Typeflag: tar.TypeDir, Mode: 0o755}); err != nil {
		t.Fatal(err)
	}
	if err := tw.WriteHeader(&tar.Header{Name: "ompig-nightshift-worker/ompig-nightshift-worker", Typeflag: tar.TypeReg, Mode: 0o755, Size: int64(len(body))}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(body); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}
