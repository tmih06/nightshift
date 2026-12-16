// Package githubcodespaces is the GitHub Codespaces sandbox provider. It
// deliberately delegates provider-specific behavior to gh: authentication,
// repository and machine validation, SSH key management, tunneling, and the
// remote sshd handoff. Nightshift owns the noninteractive creation defaults
// so gh does not cascade through its repository-machine setup prompts.
package githubcodespaces

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/tmih06/nightshift/internal/sandbox/provider"
)

// ProviderID is the canonical provider registry ID.
const ProviderID = "github-codespaces"

// Provider-specific CreateRequest option keys.
const (
	OptionMachine          = "machine"
	OptionLocation         = "location"
	OptionDevcontainerPath = "devcontainer-path"
	OptionIdleTimeout      = "idle-timeout"
	OptionRetentionPeriod  = "retention-period"
)

// CLI is the piece of the GitHub CLI the provider uses. Output captures
// stdout for machine-readable queries; Interactive attaches the user's real
// terminal for creation progress and SSH.
type CLI interface {
	Output(ctx context.Context, args ...string) ([]byte, error)
	Interactive(ctx context.Context, args ...string) error
}

// processCLI runs the real gh executable.
type processCLI struct{}

// ghCommand builds an argv-only gh process. Arguments are never joined into a
// shell string, so provider input cannot become shell syntax.
func ghCommand(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "gh")
	cmd.Args = append(cmd.Args, args...)
	return cmd
}

func (processCLI) Output(ctx context.Context, args ...string) ([]byte, error) {
	cmd := ghCommand(ctx, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		detail := firstOutputLine(stderr.String())
		if detail != "" {
			return nil, fmt.Errorf("gh %s: %w: %s", strings.Join(args, " "), err, detail)
		}
		return nil, fmt.Errorf("gh %s: %w", strings.Join(args, " "), err)
	}
	return stdout.Bytes(), nil
}

func (processCLI) Interactive(ctx context.Context, args ...string) error {
	cmd := ghCommand(ctx, args...)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("gh %s: %w", strings.Join(args, " "), err)
	}
	return nil
}

// Codespaces is the provider implementation. Tests can substitute CLI.
type Codespaces struct {
	cli              CLI
	displayName      func() (string, error)
	repositoryPrompt func() (string, error)
}

func New() *Codespaces {
	return &Codespaces{cli: processCLI{}, displayName: nightshiftDisplayName, repositoryPrompt: promptRepository}
}

func WithCLI(cli CLI) *Codespaces {
	return &Codespaces{cli: cli, displayName: nightshiftDisplayName, repositoryPrompt: promptRepository}
}

func (p *Codespaces) Descriptor() provider.Descriptor {
	return provider.Descriptor{
		ID:     ProviderID,
		Name:   "GitHub Codespaces",
		Detail: "connected through gh",
	}
}

func (p *Codespaces) CreateFlags() []provider.OptionFlag {
	return []provider.OptionFlag{
		{Name: OptionMachine, Usage: "GitHub Codespaces machine type"},
		{Name: OptionLocation, Usage: "GitHub Codespaces location"},
		{Name: OptionDevcontainerPath, Usage: "GitHub Codespaces devcontainer.json path"},
		{Name: OptionIdleTimeout, Usage: "GitHub Codespaces idle timeout, e.g. 1h"},
		{Name: OptionRetentionPeriod, Usage: "GitHub Codespaces retention period, e.g. 72h"},
	}
}

// Available is whether the active gh login can manage codespaces. gh auth
// status alone is not enough: a token can be valid while lacking the
// codespace capability, so listing one codespace is the probe.
func (p *Codespaces) Available(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	_, err := p.cli.Output(ctx, "codespace", "list", "--limit", "1")
	if err == nil {
		return nil
	}
	if notConnected := asNotConnected(err); notConnected != nil {
		return notConnected
	}
	return fmt.Errorf("probe GitHub Codespaces through gh: %w", err)
}

// asNotConnected translates gh's authentication and capability failures into
// the provider-neutral not-connected sentinel. The short guidance is enough;
// gh's multi-line onboarding text must not leak into unrelated commands.
func asNotConnected(err error) error {
	if err == nil {
		return nil
	}
	if isGhMissing(err) {
		return fmt.Errorf("%w: install gh, then run `gh auth login -s codespace`", provider.ErrNotConnected)
	}
	if isGhConnectionError(err) {
		return fmt.Errorf("%w: run `gh auth login -s codespace`", provider.ErrNotConnected)
	}
	return nil
}

func isGhMissing(err error) bool {
	return strings.Contains(strings.ToLower(err.Error()), "executable file not found")
}

func isGhConnectionError(err error) bool {
	text := strings.ToLower(err.Error())
	return strings.Contains(text, "gh auth login") ||
		strings.Contains(text, "not logged into") ||
		strings.Contains(text, "resource not accessible by integration") ||
		strings.Contains(text, "bad credentials")
}

func (p *Codespaces) ValidateCreate(req *provider.CreateRequest) error {
	if req.DestroyOnExit {
		return errors.New("--destroy-on-exit is not supported for GitHub Codespaces yet; deleting a codespace can discard unpushed work")
	}
	for _, name := range []string{OptionIdleTimeout, OptionRetentionPeriod} {
		if value := req.Option(name); value != "" {
			if _, err := time.ParseDuration(value); err != nil {
				return fmt.Errorf("--%s: %w", name, err)
			}
		}
	}
	return nil
}

func (p *Codespaces) Create(ctx context.Context, req *provider.CreateRequest) (*provider.Session, error) {
	displayName, err := p.displayName()
	if err != nil {
		return nil, fmt.Errorf("name the codespace for lookup: %w", err)
	}
	resolved, err := p.resolveCreate(ctx, req)
	if err != nil {
		return nil, err
	}
	args := append(createArgs(resolved), "--display-name", displayName, "--default-permissions")
	createCtx, cancel := context.WithTimeout(ctx, 30*time.Minute)
	err = p.cli.Interactive(createCtx, args...)
	cancel()
	if err != nil {
		return nil, fmt.Errorf("create the codespace: %w", err)
	}
	name, err := p.createdName(ctx, resolved.Repository, displayName)
	if err != nil {
		return nil, err
	}
	return &provider.Session{
		Name:         name,
		ReattachHint: "nsh sbx ssh " + name,
		StopHint:     "nsh sbx stop " + name,
	}, nil
}

// resolveCreate fills the creation choices gh would otherwise survey one at
// a time. It follows gh's own defaults: the repository default branch, the
// first machine in GitHub's ordered list (the same row gh preselects), and a
// repository devcontainer when one exists. Explicit provider flags always win.
func (p *Codespaces) resolveCreate(ctx context.Context, req *provider.CreateRequest) (*provider.CreateRequest, error) {
	resolved := *req
	resolved.Options = copyOptions(req.Options)
	if err := p.resolveRepository(ctx, &resolved); err != nil {
		return nil, err
	}
	if createChoicesExplicit(&resolved) {
		// Every choice gh would survey is already explicit; no metadata API
		// round trip is needed before creation.
		return &resolved, nil
	}
	if err := p.applyCreationDefaults(ctx, &resolved); err != nil {
		return nil, err
	}
	return &resolved, nil
}

func (p *Codespaces) resolveRepository(ctx context.Context, req *provider.CreateRequest) error {
	if req.Repository == "" {
		if repository, err := p.currentRepository(ctx); err == nil && repository != "" {
			req.Repository = repository
		}
	}
	if req.Repository == "" {
		repository, err := p.repositoryPrompt()
		if err != nil {
			return fmt.Errorf("choose the repository: %w", err)
		}
		req.Repository = repository
	}
	if !strings.Contains(req.Repository, "/") {
		return fmt.Errorf("repository %q is not in OWNER/REPO form", req.Repository)
	}
	return nil
}

func createChoicesExplicit(req *provider.CreateRequest) bool {
	return req.Branch != "" && req.Option(OptionMachine) != "" && req.Option(OptionDevcontainerPath) != ""
}

func (p *Codespaces) applyCreationDefaults(ctx context.Context, req *provider.CreateRequest) error {
	defaults, err := p.creationDefaults(ctx, req)
	if err != nil {
		return err
	}
	if req.Branch == "" {
		req.Branch = defaults.branch
	}
	if req.Option(OptionDevcontainerPath) == "" && defaults.devcontainerPath != "" {
		req.Options[OptionDevcontainerPath] = defaults.devcontainerPath
	}
	if req.Option(OptionMachine) == "" && defaults.machine != "" {
		req.Options[OptionMachine] = defaults.machine
	}
	return nil
}

func copyOptions(in map[string]string) map[string]string {
	out := make(map[string]string, len(in))
	for name, value := range in {
		out[name] = value
	}
	return out
}

// promptRepository asks the only creation question Nightshift cannot infer:
// which repository the codespace is for. Branch, devcontainer, machine, and
// permissions are then resolved without gh's survey cascade.
func promptRepository() (string, error) {
	if _, err := fmt.Fprint(os.Stdout, "Repository (OWNER/REPO): "); err != nil {
		return "", fmt.Errorf("write the repository prompt: %w", err)
	}
	line, err := bufio.NewReader(os.Stdin).ReadString('\n')
	if err != nil {
		return "", fmt.Errorf("read the repository answer: %w", err)
	}
	repository := strings.TrimSpace(line)
	if repository == "" {
		return "", errors.New("repository is required")
	}
	return repository, nil
}

func (p *Codespaces) currentRepository(ctx context.Context) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	out, err := p.cli.Output(ctx, "repo", "view", "--json", "nameWithOwner", "--jq", ".nameWithOwner")
	if err != nil {
		return "", fmt.Errorf("inspect the current repository: %w", err)
	}
	return strings.TrimSpace(string(out)), nil
}

type createDefaults struct {
	branch           string
	devcontainerPath string
	machine          string
}

func (p *Codespaces) creationDefaults(ctx context.Context, req *provider.CreateRequest) (createDefaults, error) {
	repository, err := p.repository(ctx, req.Repository)
	if err != nil {
		return createDefaults{}, fmt.Errorf("fetch the repository defaults: %w", err)
	}
	branch := req.Branch
	if branch == "" {
		branch = repository.DefaultBranch
	}
	devcontainerPath := req.Option(OptionDevcontainerPath)
	if devcontainerPath == "" {
		devcontainerPath, err = p.defaultDevcontainer(ctx, repository.ID, branch)
		if err != nil {
			return createDefaults{}, fmt.Errorf("choose the devcontainer: %w", err)
		}
	}
	machine := req.Option(OptionMachine)
	if machine == "" {
		machine, err = p.defaultMachine(ctx, repository.ID, branch, req.Option(OptionLocation), devcontainerPath)
		if err != nil {
			return createDefaults{}, fmt.Errorf("choose the machine: %w", err)
		}
	}
	return createDefaults{branch: branch, devcontainerPath: devcontainerPath, machine: machine}, nil
}

type repositoryDefaults struct {
	ID            int64  `json:"id"`
	DefaultBranch string `json:"default_branch"`
}

func (p *Codespaces) repository(ctx context.Context, name string) (repositoryDefaults, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	out, err := p.cli.Output(ctx, "api", "repos/"+name, "--method", "GET")
	if err != nil {
		return repositoryDefaults{}, fmt.Errorf("query the repository: %w", err)
	}
	var repository repositoryDefaults
	if err := json.Unmarshal(out, &repository); err != nil {
		return repositoryDefaults{}, fmt.Errorf("read the repository response: %w", err)
	}
	return repository, nil
}

func (p *Codespaces) defaultDevcontainer(ctx context.Context, repositoryID int64, branch string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	args := []string{
		"api", fmt.Sprintf("repositories/%d/codespaces/devcontainers", repositoryID),
		"--method", "GET",
		"-f", "per_page=100",
	}
	if branch != "" {
		args = append(args, "-f", "ref="+branch)
	}
	out, err := p.cli.Output(ctx, args...)
	if err != nil {
		return "", fmt.Errorf("query the devcontainers: %w", err)
	}
	var response struct {
		Devcontainers []struct {
			Path string `json:"path"`
		} `json:"devcontainers"`
	}
	if err := json.Unmarshal(out, &response); err != nil {
		return "", fmt.Errorf("read the devcontainer response: %w", err)
	}
	if len(response.Devcontainers) == 0 {
		return "", nil
	}
	return response.Devcontainers[0].Path, nil
}

func (p *Codespaces) defaultMachine(ctx context.Context, repositoryID int64, branch, location, devcontainerPath string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	out, err := p.cli.Output(
		ctx,
		"api", fmt.Sprintf("repositories/%d/codespaces/machines", repositoryID),
		"--method", "GET",
		"-f", "location="+location,
		"-f", "ref="+branch,
		"-f", "devcontainer_path="+devcontainerPath,
	)
	if err != nil {
		return "", fmt.Errorf("query the machines: %w", err)
	}
	var response struct {
		Machines []struct {
			Name string `json:"name"`
		} `json:"machines"`
	}
	if err := json.Unmarshal(out, &response); err != nil {
		return "", fmt.Errorf("read the machine response: %w", err)
	}
	if len(response.Machines) == 0 {
		return "", nil
	}
	return response.Machines[0].Name, nil
}

// createdName finds the machine name gh printed but did not expose to us.
// Interactive creation keeps stdout attached to the terminal so gh's prompts
// work; the random display name is the join key that finds the new codespace
// without parsing terminal output or turning stdout back into a pipe.
func (p *Codespaces) createdName(ctx context.Context, repository, displayName string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	args := []string{"codespace", "list", "--json", "name,displayName", "--limit", "100"}
	if repository != "" {
		args = append(args, "--repo", repository)
	}
	out, err := p.cli.Output(ctx, args...)
	if err != nil {
		return "", fmt.Errorf("find the created codespace: %w", err)
	}
	var entries []struct {
		Name        string `json:"name"`
		DisplayName string `json:"displayName"`
	}
	if err := json.Unmarshal(out, &entries); err != nil {
		return "", fmt.Errorf("read the codespace list: %w", err)
	}
	for _, entry := range entries {
		if entry.DisplayName == displayName && entry.Name != "" {
			return entry.Name, nil
		}
	}
	return "", fmt.Errorf("find the created codespace: no codespace has display name %q", displayName)
}

// List returns the account's codespaces in gh's machine-readable shape,
// mapped onto the gateway's generic display fields.
func (p *Codespaces) List(ctx context.Context) ([]provider.Sandbox, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	out, err := p.cli.Output(ctx, "codespace", "list", "--json", "name,displayName,repository,state,machineName", "--limit", "100")
	if err != nil {
		if notConnected := asNotConnected(err); notConnected != nil {
			return nil, notConnected
		}
		return nil, fmt.Errorf("list the codespaces: %w", err)
	}
	var entries []struct {
		Name        string `json:"name"`
		DisplayName string `json:"displayName"`
		Repository  string `json:"repository"`
		State       string `json:"state"`
		MachineName string `json:"machineName"`
	}
	if err := json.Unmarshal(out, &entries); err != nil {
		return nil, fmt.Errorf("read the codespace list: %w", err)
	}
	sandboxes := make([]provider.Sandbox, 0, len(entries))
	for _, entry := range entries {
		name := entry.Name
		if name == "" {
			continue
		}
		sandbox := provider.Sandbox{
			Name:         name,
			Template:     entry.MachineName,
			Phase:        entry.State,
			Target:       entry.Repository,
			ReattachHint: "nsh sbx ssh " + name,
			StopHint:     "nsh sbx stop " + name,
		}
		if entry.DisplayName != "" && entry.DisplayName != name {
			sandbox.AlternateNames = []string{entry.DisplayName}
		}
		sandboxes = append(sandboxes, sandbox)
	}
	return sandboxes, nil
}

func (p *Codespaces) StopFlags() []provider.OptionFlag { return nil }

// Stop stops a codespace without deleting it. gh owns the backend operation;
// no volume-style destructive confirmation is needed because stopped
// codespaces keep their files and can be started again.
func (p *Codespaces) Stop(ctx context.Context, sandbox *provider.Sandbox, _ *provider.StopRequest) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	if _, err := p.cli.Output(ctx, "codespace", "stop", "--codespace", sandbox.Name); err != nil {
		return fmt.Errorf("stop %s: %w", sandbox.Name, err)
	}
	return nil
}

func (p *Codespaces) Attach(ctx context.Context, session *provider.Session) (provider.AttachOutcome, error) {
	if err := p.cli.Interactive(ctx, "codespace", "ssh", "--codespace", session.Name); err != nil {
		return provider.AttachOutcome{}, fmt.Errorf("ssh into %s: %w", session.Name, err)
	}
	return provider.AttachOutcome{Ended: true}, nil
}

// createArgs turns the request into gh's creation command. Repository,
// branch, machine, devcontainer, location, and lifecycle timeouts map
// one-to-one; gh keeps ownership of validation and any remaining prompts.
func createArgs(req *provider.CreateRequest) []string {
	args := []string{"codespace", "create"}
	if req.Repository != "" {
		args = append(args, "--repo", req.Repository)
	}
	if req.Branch != "" {
		args = append(args, "--branch", req.Branch)
	}
	for _, flag := range []struct {
		option string
		flag   string
	}{
		{OptionMachine, "--machine"},
		{OptionLocation, "--location"},
		{OptionDevcontainerPath, "--devcontainer-path"},
		{OptionIdleTimeout, "--idle-timeout"},
		{OptionRetentionPeriod, "--retention-period"},
	} {
		if value := req.Option(flag.option); value != "" {
			args = append(args, flag.flag, value)
		}
	}
	return args
}

func firstOutputLine(text string) string {
	for line := range strings.Lines(text) {
		if line = strings.TrimSpace(line); line != "" {
			return line
		}
	}
	return ""
}

func nightshiftDisplayName() (string, error) {
	entropy := make([]byte, 8)
	if _, err := rand.Read(entropy); err != nil {
		return "", fmt.Errorf("read randomness: %w", err)
	}
	return "nsh-" + hex.EncodeToString(entropy), nil
}
