package githubcodespaces

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/tmih06/nightshift/internal/sandbox/provider"
)

type call struct {
	kind string
	args []string
}

type fakeCLI struct {
	calls         []call
	output        []byte
	outputErr     error
	interactive   error
	interactiveO  string
	interactiveOE error
}

func (f *fakeCLI) Output(_ context.Context, args ...string) ([]byte, error) {
	f.calls = append(f.calls, call{kind: "output", args: append([]string(nil), args...)})
	return f.output, f.outputErr
}

func (f *fakeCLI) Interactive(_ context.Context, args ...string) error {
	f.calls = append(f.calls, call{kind: "interactive", args: append([]string(nil), args...)})
	return f.interactive
}

func (f *fakeCLI) InteractiveOutput(_ context.Context, args ...string) (string, error) {
	f.calls = append(f.calls, call{kind: "interactive-output", args: append([]string(nil), args...)})
	return f.interactiveO, f.interactiveOE
}

func TestAvailableUsesTheCodespaceListCapabilityProbe(t *testing.T) {
	cli := &fakeCLI{}
	p := WithCLI(cli)
	if err := p.Available(context.Background()); err != nil {
		t.Fatal(err)
	}
	want := []string{"codespace", "list", "--limit", "1"}
	if len(cli.calls) != 1 || !reflect.DeepEqual(cli.calls[0].args, want) {
		t.Errorf("calls = %+v, want %v", cli.calls, want)
	}

	cli = &fakeCLI{outputErr: errors.New("HTTP 403")}
	p = WithCLI(cli)
	err := p.Available(context.Background())
	if err == nil || !strings.Contains(err.Error(), "gh auth login") {
		t.Errorf("probe failure = %v, want gh login guidance", err)
	}
}

func TestValidateCreateSeparatesProviderSpecificFlags(t *testing.T) {
	p := WithCLI(&fakeCLI{})
	for _, tc := range []struct {
		name string
		req  *provider.CreateRequest
		want string
	}{
		{
			name: "destroy on exit",
			req:  &provider.CreateRequest{DestroyOnExit: true},
			want: "not supported for GitHub Codespaces",
		},
		{
			name: "bad idle timeout",
			req:  &provider.CreateRequest{Options: map[string]string{OptionIdleTimeout: "later"}},
			want: "invalid duration",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := p.ValidateCreate(tc.req)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v, want %q", err, tc.want)
			}
		})
	}

	req := &provider.CreateRequest{Options: map[string]string{
		OptionIdleTimeout:     "30m",
		OptionRetentionPeriod: "72h",
	}}
	if err := p.ValidateCreate(req); err != nil {
		t.Errorf("valid options: err = %v", err)
	}
}

func TestCreateBuildsTheCodespaceAndReturnsNativeHints(t *testing.T) {
	cli := &fakeCLI{interactiveO: "creating\noctocat-demo-abc123\n"}
	p := WithCLI(cli)
	session, err := p.Create(context.Background(), &provider.CreateRequest{
		Repository: "octocat/demo",
		Branch:     "feature",
		Options: map[string]string{
			OptionMachine:          "basicLinux32gb",
			OptionLocation:         "WestUs2",
			OptionDevcontainerPath: ".devcontainer/devcontainer.json",
			OptionIdleTimeout:      "30m",
			OptionRetentionPeriod:  "72h",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"codespace", "create",
		"--repo", "octocat/demo",
		"--branch", "feature",
		"--machine", "basicLinux32gb",
		"--location", "WestUs2",
		"--devcontainer-path", ".devcontainer/devcontainer.json",
		"--idle-timeout", "30m",
		"--retention-period", "72h",
	}
	if len(cli.calls) != 1 || cli.calls[0].kind != "interactive-output" || !reflect.DeepEqual(cli.calls[0].args, want) {
		t.Errorf("calls = %+v, want interactive create args %v", cli.calls, want)
	}
	if session.Name != "octocat-demo-abc123" {
		t.Errorf("name = %q, want the final stdout line", session.Name)
	}
	if session.ReattachHint != "gh codespace ssh -c octocat-demo-abc123" ||
		session.StopHint != "gh codespace stop -c octocat-demo-abc123" {
		t.Errorf("hints = %q / %q, want gh-native ssh and stop commands", session.ReattachHint, session.StopHint)
	}
	if session.Cleanup != nil {
		t.Error("cleanup is set; preserving must be the default")
	}
}

func TestCreateDefaultsToInteractiveSelectionWithoutARepository(t *testing.T) {
	cli := &fakeCLI{interactiveO: "named-space\n"}
	p := WithCLI(cli)
	if _, err := p.Create(context.Background(), &provider.CreateRequest{}); err != nil {
		t.Fatal(err)
	}
	want := []string{"codespace", "create"}
	if len(cli.calls) != 1 || !reflect.DeepEqual(cli.calls[0].args, want) {
		t.Errorf("calls = %+v, want just %v", cli.calls, want)
	}
}

func TestCreateRequiresAPrintedName(t *testing.T) {
	p := WithCLI(&fakeCLI{})
	_, err := p.Create(context.Background(), &provider.CreateRequest{Repository: "octocat/demo"})
	if err == nil || !strings.Contains(err.Error(), "finished without printing its name") {
		t.Errorf("err = %v, want the missing-name error", err)
	}
}

func TestAttachOpensGHSSH(t *testing.T) {
	cli := &fakeCLI{}
	p := WithCLI(cli)
	outcome, err := p.Attach(context.Background(), &provider.Session{Name: "space"})
	if err != nil {
		t.Fatal(err)
	}
	if !outcome.Ended || outcome.Detached {
		t.Errorf("outcome = %+v, want ended without detach", outcome)
	}
	want := []string{"codespace", "ssh", "--codespace", "space"}
	if len(cli.calls) != 1 || cli.calls[0].kind != "interactive" || !reflect.DeepEqual(cli.calls[0].args, want) {
		t.Errorf("calls = %+v, want interactive args %v", cli.calls, want)
	}
}
