// Command nightshift-snapshot builds the one sandbox machine image from
// snapshot.yml (plus approved suggestions), renders its warm pool, and
// folds daemon-approved suggestions back into the committed file. See
// docs/snapshot-architecture.md.
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

type agentEntry struct {
	Name    string `yaml:"name"`
	Version string `yaml:"version"`
}

type snapshot struct {
	Name     string            `yaml:"name"`
	Base     string            `yaml:"base"`
	Apt      []string          `yaml:"apt"`
	Tools    []string          `yaml:"tools"`
	Runtimes map[string]string `yaml:"runtimes"`
	Agents   []agentEntry      `yaml:"agents"`
	Env      map[string]string `yaml:"env"`
	Setup    []string          `yaml:"setup"`
}

type suggestionEntry struct {
	Tool   string `yaml:"tool"`
	Reason string `yaml:"reason"`
}

type suggestionsFile struct {
	Suggestions []suggestionEntry `yaml:"suggestions"`
}

type stringList []string

func (s *stringList) String() string { return strings.Join(*s, ",") }

func (s *stringList) Set(v string) error {
	*s = append(*s, v)
	return nil
}

// options are the command-line flags.
type options struct {
	ymlPath   string
	suggPath  string
	outPath   string
	image     string
	platforms string
	kindLoad  string
	apiURL    string
	token     string
	push      bool
	doBuild   bool
	doRender  bool
	doApply   bool
	hashOnly  bool
	register  bool
	fromAPI   bool
	tags      stringList
}

// builder carries one invocation: the flags, the paths resolved under the
// repository root, and the loaded snapshot definition.
type builder struct {
	o        options
	root     string
	ymlPath  string
	suggPath string
	outPath  string
	snap     snapshot
	sugg     suggestionsFile
	combined string
	hash     string
}

func rootDir() (string, error) {
	dir, err := os.Getwd()
	if err != nil {
		return "", fmt.Errorf("locate working directory: %w", err)
	}
	for range 6 {
		if _, err := os.Stat(filepath.Join(dir, "snapshot.yml")); err == nil {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	return "", fmt.Errorf("no snapshot.yml above %s", dir)
}

// load reads the definition and its approved suggestions, then hashes
// both so a build can be named by its content.
func (b *builder) load() error {
	raw, err := os.ReadFile(b.ymlPath)
	if err != nil {
		return fmt.Errorf("read %s: %w", b.ymlPath, err)
	}
	if err := yaml.Unmarshal(raw, &b.snap); err != nil {
		return fmt.Errorf("parse %s: %w", b.ymlPath, err)
	}
	if b.snap.Base == "" {
		b.snap.Base = "nightshift-base:local"
	}
	suggRaw, err := os.ReadFile(b.suggPath)
	if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("read %s: %w", b.suggPath, err)
	}
	if err == nil {
		if err := yaml.Unmarshal(suggRaw, &b.sugg); err != nil {
			return fmt.Errorf("parse %s: %w", b.suggPath, err)
		}
	}
	b.combined = string(raw) + string(suggRaw)
	hash, err := b.contentHash(b.combined)
	if err != nil {
		return err
	}
	b.hash = hash
	return nil
}

// filterAgents keeps only the named agents, in snapshot.yml order. An
// empty selection keeps every agent (the daemon's default).
func filterAgents(snap snapshot, keep []string) snapshot {
	if len(keep) == 0 {
		return snap
	}
	wanted := map[string]bool{}
	for _, name := range keep {
		wanted[name] = true
	}
	agents := make([]agentEntry, 0, len(snap.Agents))
	for _, entry := range snap.Agents {
		if wanted[entry.Name] {
			agents = append(agents, entry)
		}
	}
	snap.Agents = agents
	return snap
}

func agentNames(snap snapshot) []string {
	names := make([]string, 0, len(snap.Agents))
	for _, entry := range snap.Agents {
		names = append(names, entry.Name)
	}
	return names
}

// applySelection filters the snapshot to the daemon's saved selection
// and rehashes, so the registered build names what was actually built.
func (b *builder) applySelection(ctx context.Context) error {
	if b.o.apiURL == "" || b.o.token == "" {
		return errors.New("-from-api needs -api/-token or NIGHTSHIFT_API/NIGHTSHIFT_TOKEN")
	}
	raw, err := b.apiDo(ctx, http.MethodGet, "/v1/snapshot", nil)
	if err != nil {
		return err
	}
	var state struct {
		Agents []string `json:"agents"`
	}
	if err := json.Unmarshal(raw, &state); err != nil {
		return fmt.Errorf("decode snapshot state: %w", err)
	}
	b.snap = filterAgents(b.snap, state.Agents)
	if len(b.snap.Agents) == 0 {
		return errors.New("the saved snapshot selection matches no agents in snapshot.yml")
	}
	hash, err := b.contentHash(b.combined + "\nagents=" + strings.Join(agentNames(b.snap), ","))
	if err != nil {
		return err
	}
	b.hash = hash
	return say("snapshot selection: %s", strings.Join(agentNames(b.snap), ", "))
}

func (b builder) contentHash(extra string) (string, error) {
	h := sha256.New()
	if _, err := io.WriteString(h, extra); err != nil {
		return "", fmt.Errorf("hash snapshot definition: %w", err)
	}
	base, err := os.ReadFile(filepath.Join(b.root, "images", "base", "Dockerfile"))
	if err != nil {
		return "", fmt.Errorf("read base Dockerfile: %w", err)
	}
	h.Write(base)
	tmpl, err := os.ReadFile(filepath.Join(b.root, "scripts", "snapshot", "Dockerfile.tmpl"))
	if err != nil {
		return "", fmt.Errorf("read Dockerfile template: %w", err)
	}
	h.Write(tmpl)
	return "sha-" + hex.EncodeToString(h.Sum(nil))[:12], nil
}

// classifier folds the definition's apt list and the approved suggestions
// into image layers, first-seen order without duplicates.
type classifier struct {
	snap    snapshot
	seen    map[string]bool
	apt     []string
	copies  []string
	npmRuns []string
}

func (c *classifier) addApt(pkg string) {
	if pkg != "" && !c.seen["apt:"+pkg] {
		c.seen["apt:"+pkg] = true
		c.apt = append(c.apt, pkg)
	}
}

func (c *classifier) addCopy(line string) {
	if !c.seen[line] {
		c.seen[line] = true
		c.copies = append(c.copies, line)
	}
}

func (c *classifier) addSuggestion(tool string) {
	switch {
	case strings.HasPrefix(tool, "apt:"):
		c.addApt(strings.TrimSpace(strings.TrimPrefix(tool, "apt:")))
	case strings.HasPrefix(tool, "npm:"):
		spec := strings.TrimSpace(strings.TrimPrefix(tool, "npm:"))
		if spec != "" && !c.seen["npm:"+spec] {
			c.seen["npm:"+spec] = true
			c.npmRuns = append(c.npmRuns, "RUN npm install -g "+spec+" && npm cache clean --force")
		}
	case tool == "bun":
		if c.snap.Runtimes["bun"] == "" {
			c.addCopy("COPY --from=oven/bun:1.5-slim /usr/local/bin/bun /usr/local/bin/bun")
		}
	case tool == "go":
		if c.snap.Runtimes["go"] == "" {
			c.addCopy("COPY --from=golang:1.27-bookworm /usr/local/go /usr/local/go")
		}
	case tool == "node" || tool == "python3":
		// Already in the base image.
	case tool != "":
		c.addApt(tool)
	}
}

func classify(snap snapshot, sugg suggestionsFile) (apt, copies, npmRuns []string) {
	c := classifier{snap: snap, seen: map[string]bool{}}
	for _, pkg := range append(append([]string{}, snap.Apt...), snap.Tools...) {
		c.addApt(pkg)
	}
	if v := snap.Runtimes["bun"]; v != "" {
		c.addCopy("COPY --from=oven/bun:" + v + "-slim /usr/local/bin/bun /usr/local/bin/bun")
	}
	if v := snap.Runtimes["go"]; v != "" {
		c.addCopy("COPY --from=golang:" + v + "-bookworm /usr/local/go /usr/local/go")
	}
	for _, s := range sugg.Suggestions {
		c.addSuggestion(strings.TrimSpace(s.Tool))
	}
	sort.Strings(c.copies)
	return c.apt, c.copies, c.npmRuns
}

func (b builder) resolveVersion(ctx context.Context, agent agentEntry) (string, error) {
	if agent.Version != "" && agent.Version != "latest" {
		return agent.Version, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	script := filepath.Join(b.root, "images", "agent", "agent.sh")
	cmd := exec.CommandContext(ctx, "bash")
	cmd.Args = append(cmd.Args, script, "latest", agent.Name)
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("resolve latest %s: %w", agent.Name, err)
	}
	return strings.TrimSpace(string(out)), nil
}

func aptRun(apt []string) string {
	if len(apt) == 0 {
		return "# No apt packages."
	}
	return "RUN apt-get update \\\n    && apt-get install -y --no-install-recommends " +
		strings.Join(apt, " ") + " \\\n    && rm -rf /var/lib/apt/lists/*"
}

func (b builder) agentInstallRuns(ctx context.Context) (string, error) {
	var runs strings.Builder
	for _, agent := range b.snap.Agents {
		version, err := b.resolveVersion(ctx, agent)
		if err != nil {
			return "", err
		}
		fmt.Fprintf(&runs, "RUN --mount=type=bind,from=agents,target=/opt/nightshift-agent \\\n    bash /opt/nightshift-agent/agent.sh install %s %s\n", agent.Name, version)
	}
	return strings.TrimRight(runs.String(), "\n"), nil
}

func envRun(snap snapshot, extraCopies []string) string {
	keys := make([]string, 0, len(snap.Env))
	for k := range snap.Env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	lines := make([]string, 0, len(keys)+1)
	for _, k := range keys {
		lines = append(lines, fmt.Sprintf("ENV %s=%q", k, snap.Env[k]))
	}
	if snap.Runtimes["go"] != "" || slicesContain(extraCopies, "golang:") {
		lines = append(lines, "ENV PATH=/usr/local/go/bin:$PATH")
	}
	if len(lines) == 0 {
		return "# No extra environment."
	}
	return strings.Join(lines, "\n")
}

func setupRun(snap snapshot) string {
	if len(snap.Setup) == 0 {
		return "# No setup commands."
	}
	lines := make([]string, 0, len(snap.Setup))
	for _, cmd := range snap.Setup {
		lines = append(lines, "RUN "+cmd)
	}
	return strings.Join(lines, "\n")
}

func (b builder) renderDockerfile(ctx context.Context) (string, error) {
	apt, extraCopies, npmRuns := classify(b.snap, b.sugg)
	raw, err := os.ReadFile(filepath.Join(b.root, "scripts", "snapshot", "Dockerfile.tmpl"))
	if err != nil {
		return "", fmt.Errorf("read Dockerfile template: %w", err)
	}
	out := string(raw)
	out = strings.Replace(out, "__BASE_IMAGE__", b.snap.Base, 1)
	extra := "# Runtime copies bring their own binaries; nothing to install for them here."
	if len(extraCopies) > 0 {
		extra = strings.Join(extraCopies, "\n")
	}
	out = strings.Replace(out, "__EXTRA_COPIES__", extra, 1)
	out = strings.Replace(out, "__APT_RUN__", aptRun(apt), 1)
	out = strings.Replace(out, "__RUNTIMES_RUN__", "# Runtimes are copied in above (bun/go); Node and Python ship in the base image.", 1)
	agents, err := b.agentInstallRuns(ctx)
	if err != nil {
		return "", err
	}
	out = strings.Replace(out, "__AGENTS_RUN__", agents, 1)
	suggRun := "# No suggestions baked in."
	if len(npmRuns) > 0 {
		suggRun = strings.Join(npmRuns, "\n")
	}
	out = strings.Replace(out, "__SUGGESTIONS_RUN__", suggRun, 1)
	out = strings.Replace(out, "__ENV_LINES__", envRun(b.snap, extraCopies), 1)
	out = strings.Replace(out, "__SETUP_RUN__", setupRun(b.snap), 1)
	return out, nil
}

func slicesContain(lines []string, sub string) bool {
	for _, l := range lines {
		if strings.Contains(l, sub) {
			return true
		}
	}
	return false
}

func indentLines(s, prefix string) string {
	var b strings.Builder
	for i, line := range strings.Split(strings.TrimRight(s, "\n"), "\n") {
		if i > 0 {
			b.WriteString("\n")
		}
		if line != "" {
			b.WriteString(prefix + line)
		}
	}
	return b.String()
}

func (b builder) bootScript() (string, error) {
	agentsDir := filepath.Join(b.root, "images", "agent", "agents")
	entries, err := os.ReadDir(agentsDir)
	if err != nil {
		return "", fmt.Errorf("read %s: %w", agentsDir, err)
	}
	var names []string
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		if _, err := os.Stat(filepath.Join(agentsDir, e.Name(), "boot.sh")); err == nil {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	var sb strings.Builder
	sb.WriteString("c=/etc/nightshift/creds/creds.tar\n")
	sb.WriteString("if [ -f \"$c\" ]; then\n  tar -xf \"$c\" -C \"$HOME\" 2>/dev/null || true\nfi\n")
	for _, name := range names {
		raw, err := os.ReadFile(filepath.Clean(filepath.Join(agentsDir, name, "boot.sh")))
		if err != nil {
			return "", fmt.Errorf("read %s boot.sh: %w", name, err)
		}
		fmt.Fprintf(&sb, "# %s boot\n%s\n", name, strings.TrimRight(string(raw), "\n"))
	}
	sb.WriteString("exec sleep infinity")
	return sb.String(), nil
}

const poolTemplate = `# Generated by cmd/nightshift-snapshot from snapshot.yml. Do not edit by
# hand; run make snapshot-render. One template and one warm standby for
# the single snapshot machine; agents are selected inside the sandbox.
---
apiVersion: v1
kind: Namespace
metadata:
  name: nightshift
  labels:
    kubernetes.io/metadata.name: nightshift
---
apiVersion: extensions.agents.x-k8s.io/v1beta1
kind: SandboxTemplate
metadata:
  name: snapshot-template
  namespace: nightshift
spec:
  networkPolicyManagement: Managed
  networkPolicy:
    ingress: []
    egress:
    - to:
      - namespaceSelector:
          matchLabels:
            kubernetes.io/metadata.name: nightshift-egress
        podSelector:
          matchLabels:
            app: egress-proxy
      ports:
      - protocol: TCP
        port: 8080
  podTemplate:
    spec:
      restartPolicy: OnFailure
      containers:
      - name: agent
        image: __IMAGE__
        imagePullPolicy: IfNotPresent
        command:
        - sh
        - -c
        - |
__SCRIPT__
        resources:
          requests:
            cpu: 100m
            memory: 512Mi
          limits:
            cpu: 1000m
            memory: 2Gi
        envFrom:
        - configMapRef:
            name: sandbox-egress-env
            optional: true
        volumeMounts:
        - name: agent-creds
          mountPath: /etc/nightshift/creds
          readOnly: true
        - name: egress-ca
          mountPath: /etc/nightshift/ca
          readOnly: true
      volumes:
      - name: agent-creds
        secret:
          secretName: agent-creds
          optional: true
      - name: egress-ca
        configMap:
          name: egress-ca
          optional: true
---
apiVersion: extensions.agents.x-k8s.io/v1beta1
kind: SandboxWarmPool
metadata:
  name: snapshot-pool
  namespace: nightshift
spec:
  updateStrategy:
    type: Recreate
  replicas: 1
  sandboxTemplateRef:
    name: snapshot-template
`

func (b builder) renderPool() (string, error) {
	script, err := b.bootScript()
	if err != nil {
		return "", err
	}
	out := strings.Replace(poolTemplate, "__IMAGE__", b.o.image, 1)
	out = strings.Replace(out, "__SCRIPT__", indentLines(script, "          "), 1)
	return out, nil
}

type apiSuggestion struct {
	Tool   string `json:"tool"`
	Reason string `json:"reason"`
	Status string `json:"status"`
}

type apiSnapshot struct {
	Suggestions []apiSuggestion `json:"suggestions"`
}

func (b builder) apiDo(ctx context.Context, method, path string, body any) (raw []byte, err error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var rdr io.Reader
	if body != nil {
		encoded, merr := json.Marshal(body)
		if merr != nil {
			return nil, fmt.Errorf("encode request: %w", merr)
		}
		rdr = bytes.NewReader(encoded)
	}
	url := strings.TrimRight(b.o.apiURL, "/") + path
	req, err := http.NewRequestWithContext(ctx, method, url, rdr)
	if err != nil {
		return nil, fmt.Errorf("build request: %w", err)
	}
	if b.o.token != "" {
		req.Header.Set("Authorization", "Bearer "+b.o.token)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("send request: %w", err)
	}
	defer func() { err = errors.Join(err, resp.Body.Close()) }()
	raw, err = io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("%s %s: %s: %s", method, path, resp.Status, strings.TrimSpace(string(raw)))
	}
	return raw, nil
}

// say writes one progress line to stdout, checked: the operator reads it.
func say(format string, args ...any) error {
	if _, err := fmt.Fprintf(os.Stdout, format+"\n", args...); err != nil {
		return fmt.Errorf("write stdout: %w", err)
	}
	return nil
}

func (b builder) buildImage(ctx context.Context) (err error) {
	dockerfile, err := b.renderDockerfile(ctx)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp("", "nightshift-snapshot-*.Dockerfile")
	if err != nil {
		return fmt.Errorf("create temp Dockerfile: %w", err)
	}
	name := tmp.Name()
	defer func() { err = errors.Join(err, os.Remove(name)) }()
	if _, err := tmp.WriteString(dockerfile); err != nil {
		return fmt.Errorf("write temp Dockerfile: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp Dockerfile: %w", err)
	}
	args := []string{"buildx", "build",
		"--build-context", "agents=" + filepath.Join(b.root, "images", "agent"),
		"--build-context", "nightshift=" + b.root,
		"-f", name,
	}
	if b.o.platforms != "" {
		args = append(args, "--platform", b.o.platforms)
	}
	if b.o.push {
		args = append(args, "--push")
	}
	for _, tag := range b.o.tags {
		args = append(args, "-t", tag)
	}
	args = append(args, b.root)
	cmd := exec.CommandContext(ctx, "docker")
	cmd.Args = append(cmd.Args, args...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.Stdin = os.Stdin
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("docker build: %w", err)
	}
	return say("built %s hash %s", strings.Join(b.o.tags, ", "), b.hash)
}

func (b builder) build(ctx context.Context) error {
	if err := b.buildImage(ctx); err != nil {
		return err
	}
	if b.o.kindLoad != "" && !b.o.push {
		cmd := exec.CommandContext(ctx, "kind")
		cmd.Args = append(cmd.Args, "load", "docker-image", b.o.tags[0], "--name", b.o.kindLoad)
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("kind load: %w", err)
		}
	}
	if !b.o.register {
		return nil
	}
	if b.o.apiURL == "" || b.o.token == "" {
		return errors.New("-register needs -api/-token or NIGHTSHIFT_API/NIGHTSHIFT_TOKEN")
	}
	_, err := b.apiDo(ctx, http.MethodPost, "/v1/snapshot/builds", map[string]string{
		"image": b.o.tags[0], "hash": b.hash, "builtAt": time.Now().UTC().Format(time.RFC3339),
	})
	if err != nil {
		return err
	}
	return say("registered build %s", b.hash)
}

func (b *builder) applySuggestions(ctx context.Context) error {
	if b.o.apiURL == "" || b.o.token == "" {
		return errors.New("-apply-suggestions needs -api/-token or NIGHTSHIFT_API/NIGHTSHIFT_TOKEN")
	}
	raw, err := b.apiDo(ctx, http.MethodGet, "/v1/snapshot", nil)
	if err != nil {
		return err
	}
	var state apiSnapshot
	if err := json.Unmarshal(raw, &state); err != nil {
		return fmt.Errorf("decode snapshot state: %w", err)
	}
	seen := map[string]bool{}
	for _, s := range b.sugg.Suggestions {
		seen[s.Tool+"\x00"+s.Reason] = true
	}
	added := 0
	for _, s := range state.Suggestions {
		key := s.Tool + "\x00" + s.Reason
		if s.Status == "approved" && !seen[key] {
			b.sugg.Suggestions = append(b.sugg.Suggestions, suggestionEntry{Tool: s.Tool, Reason: s.Reason})
			seen[key] = true
			added++
		}
	}
	var buf bytes.Buffer
	buf.WriteString("# Approved agent suggestions, baked into the snapshot at build time.\n# Tool grammar: bun|node|go|python3 (runtime), apt:<pkg>,\n# npm:<pkg>@<version>, or a bare apt package name.\n")
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(b.sugg); err != nil {
		return fmt.Errorf("encode suggestions: %w", err)
	}
	if err := enc.Close(); err != nil {
		return fmt.Errorf("close suggestions encoder: %w", err)
	}
	if err := os.WriteFile(b.suggPath, buf.Bytes(), 0o600); err != nil {
		return fmt.Errorf("write %s: %w", b.suggPath, err)
	}
	return say("added %d approved suggestion(s) to %s", added, b.suggPath)
}

func (b builder) render() error {
	rendered, err := b.renderPool()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(b.outPath), 0o750); err != nil {
		return fmt.Errorf("create output dir: %w", err)
	}
	if err := os.WriteFile(b.outPath, []byte(rendered), 0o600); err != nil {
		return fmt.Errorf("write %s: %w", b.outPath, err)
	}
	return say("wrote %s", b.outPath)
}

// newBuilder resolves the flag paths under the repository root and
// seeds the API address and token from the environment.
func newBuilder(root string, o options) builder {
	b := builder{o: o, root: root, ymlPath: o.ymlPath, suggPath: o.suggPath, outPath: o.outPath}
	if b.ymlPath == "" {
		b.ymlPath = filepath.Join(root, "snapshot.yml")
	}
	if b.suggPath == "" {
		b.suggPath = filepath.Join(root, "snapshot.suggestions.yaml")
	}
	if b.outPath == "" {
		b.outPath = filepath.Join(root, "k8s", "snapshot-pool.yaml")
	}
	if b.o.apiURL == "" {
		b.o.apiURL = os.Getenv("NIGHTSHIFT_API")
	}
	if b.o.token == "" {
		b.o.token = os.Getenv("NIGHTSHIFT_TOKEN")
	}
	return b
}

func run(ctx context.Context, o options) error {
	root, err := rootDir()
	if err != nil {
		return err
	}
	b := newBuilder(root, o)
	if err := b.load(); err != nil {
		return err
	}
	if o.hashOnly {
		return say("%s", b.hash)
	}
	switch {
	case o.doApply:
		return b.applySuggestions(ctx)
	case o.doRender:
		return b.render()
	case o.doBuild:
		if len(b.o.tags) == 0 {
			b.o.tags = stringList{"nightshift-snapshot:local"}
		}
		if o.fromAPI {
			if err := b.applySelection(ctx); err != nil {
				return err
			}
		}
		return b.build(ctx)
	}
	return errors.New("nothing to do: pass -build, -render, -apply-suggestions, or -hash-only")
}

func main() { os.Exit(dispatch()) }

// dispatch parses the flags and runs the command, returning the exit code.
func dispatch() int {
	var o options
	flag.StringVar(&o.ymlPath, "yml", "", "snapshot.yml path (default: <root>/snapshot.yml)")
	flag.StringVar(&o.suggPath, "suggestions", "", "suggestions path (default: <root>/snapshot.suggestions.yaml)")
	flag.BoolVar(&o.doBuild, "build", false, "build the snapshot image")
	flag.BoolVar(&o.doRender, "render", false, "render k8s/snapshot-pool.yaml")
	flag.BoolVar(&o.doApply, "apply-suggestions", false, "append approved daemon suggestions to the suggestions file")
	flag.BoolVar(&o.hashOnly, "hash-only", false, "print the content hash and exit")
	flag.StringVar(&o.image, "image", "ghcr.io/tmih06/nightshift-snapshot:latest", "image for the rendered pool")
	flag.StringVar(&o.outPath, "out", "", "render output path (default: <root>/k8s/snapshot-pool.yaml)")
	flag.StringVar(&o.platforms, "platforms", "", "buildx platforms, e.g. linux/amd64,linux/arm64")
	flag.BoolVar(&o.push, "push", false, "push built tags")
	flag.StringVar(&o.kindLoad, "kind-load", "", "kind cluster to load the first tag into")
	flag.StringVar(&o.apiURL, "api", "", "nightshiftd API base URL (default $NIGHTSHIFT_API)")
	flag.StringVar(&o.token, "token", "", "API bearer token (default $NIGHTSHIFT_TOKEN)")
	flag.BoolVar(&o.register, "register", false, "register the build with the daemon API after building")
	flag.BoolVar(&o.fromAPI, "from-api", false, "build only the agents in the daemon's saved snapshot selection")
	flag.Var(&o.tags, "tag", "image tag to build (repeatable; default nightshift-snapshot:local)")
	flag.Parse()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if err := run(ctx, o); err != nil {
		fmt.Fprintln(os.Stderr, "nightshift-snapshot:", err)
		return 1
	}
	return 0
}
