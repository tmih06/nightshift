// Package githubcodespaces is the GitHub Codespaces sandbox provider. It
// deliberately delegates provider-specific behavior to gh: authentication,
// repository and machine validation, remaining prompts, SSH key management,
// tunneling, and the remote sshd handoff.
package githubcodespaces

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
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
// stdout; Interactive and InteractiveOutput attach the user's terminal.
type CLI interface {
	Output(ctx context.Context, args ...string) ([]byte, error)
	Interactive(ctx context.Context, args ...string) error
	InteractiveOutput(ctx context.Context, args ...string) (string, error)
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

// InteractiveOutput attaches stdout to the user's terminal while copying it.
// gh prints the created codespace's name as stdout's last line, after every
// prompt and progress message.
func (processCLI) InteractiveOutput(ctx context.Context, args ...string) (string, error) {
	cmd := ghCommand(ctx, args...)
	var out bytes.Buffer
	cmd.Stdin = os.Stdin
	cmd.Stdout = io.MultiWriter(os.Stdout, &out)
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return out.String(), fmt.Errorf("gh %s: %w", strings.Join(args, " "), err)
	}
	return out.String(), nil
}

// Codespaces is the provider implementation. Tests can substitute CLI.
type Codespaces struct {
	cli CLI
}

func New() *Codespaces { return &Codespaces{cli: processCLI{}} }

func WithCLI(cli CLI) *Codespaces { return &Codespaces{cli: cli} }

func (p *Codespaces) Descriptor() provider.Descriptor {
	return provider.Descriptor{
		ID:     ProviderID,
		Name:   "GitHub Codespaces",
		Detail: "connected through gh",
	}
}

func (p *Codespaces) CreateFlags() []provider.CreateFlag {
	return []provider.CreateFlag{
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
	return fmt.Errorf("GitHub Codespaces is not connected through gh: %w\n"+
		"Install gh and run `gh auth login` with an account allowed to use Codespaces, then try again", err)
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
	createCtx, cancel := context.WithTimeout(ctx, 30*time.Minute)
	out, err := p.cli.InteractiveOutput(createCtx, createArgs(req)...)
	cancel()
	if err != nil {
		return nil, fmt.Errorf("create the codespace: %w", err)
	}
	name := lastOutputLine(out)
	if name == "" {
		return nil, errors.New("create the codespace: gh finished without printing its name")
	}
	return &provider.Session{
		Name:         name,
		ReattachHint: "gh codespace ssh -c " + name,
		StopHint:     "gh codespace stop -c " + name,
	}, nil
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

func lastOutputLine(text string) string {
	last := ""
	for line := range strings.Lines(text) {
		if line = strings.TrimSpace(line); line != "" {
			last = line
		}
	}
	return last
}
