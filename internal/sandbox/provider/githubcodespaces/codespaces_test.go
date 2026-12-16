package githubcodespaces

import (
	"context"
	"errors"
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/tmih06/nightshift/internal/sandbox/provider"
)

func TestMain(m *testing.M) {
	if os.Getenv("NIGHTSHIFT_FAKE_GH") == "1" {
		os.Exit(fakeGHMain())
	}
	os.Exit(m.Run())
}

func fakeGHMain() int {
	switch os.Args[1] {
	case "probe":
		if _, err := fmt.Fprint(os.Stdout, "probe-out"); err != nil {
			return 10
		}
		return 0
	case "fail-detail":
		if _, err := fmt.Fprint(os.Stderr, "first problem\nsecond problem\n"); err != nil {
			return 10
		}
		return 7
	case "fail-quiet":
		return 7
	case "interactive-ok":
		return 0
	case "interactive-fail":
		return 8
	default:
		return 9
	}
}

type call struct {
	kind string
	args []string
}

type fakeCLI struct {
	calls       []call
	output      []byte
	outputErr   error
	interactive error
}

func (f *fakeCLI) Output(_ context.Context, args ...string) ([]byte, error) {
	f.calls = append(f.calls, call{kind: "output", args: append([]string(nil), args...)})
	return f.output, f.outputErr
}

func (f *fakeCLI) Interactive(_ context.Context, args ...string) error {
	f.calls = append(f.calls, call{kind: "interactive", args: append([]string(nil), args...)})
	return f.interactive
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
	cli := &fakeCLI{output: []byte(`[{"name":"octocat-demo-abc123","displayName":"nsh-test"}]`)}
	p := WithCLI(cli)
	p.displayName = func() (string, error) { return "nsh-test", nil }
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
	wantCreate := []string{
		"codespace", "create",
		"--repo", "octocat/demo",
		"--branch", "feature",
		"--machine", "basicLinux32gb",
		"--location", "WestUs2",
		"--devcontainer-path", ".devcontainer/devcontainer.json",
		"--idle-timeout", "30m",
		"--retention-period", "72h",
		"--display-name", "nsh-test",
	}
	wantList := []string{
		"codespace", "list", "--json", "name,displayName", "--limit", "100", "--repo", "octocat/demo",
	}
	if len(cli.calls) != 2 || cli.calls[0].kind != "interactive" || !reflect.DeepEqual(cli.calls[0].args, wantCreate) {
		t.Errorf("create call = %+v, want interactive terminal args %v", cli.calls, wantCreate)
	}
	if len(cli.calls) != 2 || cli.calls[1].kind != "output" || !reflect.DeepEqual(cli.calls[1].args, wantList) {
		t.Errorf("lookup call = %+v, want machine-readable list args %v", cli.calls, wantList)
	}
	if session.Name != "octocat-demo-abc123" {
		t.Errorf("name = %q, want the machine name found through the display name", session.Name)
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
	cli := &fakeCLI{output: []byte(`[{"name":"named-space","displayName":"nsh-test"}]`)}
	p := WithCLI(cli)
	p.displayName = func() (string, error) { return "nsh-test", nil }
	if _, err := p.Create(context.Background(), &provider.CreateRequest{}); err != nil {
		t.Fatal(err)
	}
	wantCreate := []string{"codespace", "create", "--display-name", "nsh-test"}
	wantList := []string{"codespace", "list", "--json", "name,displayName", "--limit", "100"}
	if len(cli.calls) != 2 || !reflect.DeepEqual(cli.calls[0].args, wantCreate) {
		t.Errorf("create call = %+v, want just %v", cli.calls, wantCreate)
	}
	if !reflect.DeepEqual(cli.calls[1].args, wantList) {
		t.Errorf("lookup call = %+v, want unfiltered list %v", cli.calls[1], wantList)
	}
}

func TestCreateRequiresALookupMatch(t *testing.T) {
	p := WithCLI(&fakeCLI{output: []byte(`[]`)})
	p.displayName = func() (string, error) { return "nsh-test", nil }
	_, err := p.Create(context.Background(), &provider.CreateRequest{Repository: "octocat/demo"})
	if err == nil || !strings.Contains(err.Error(), `no codespace has display name "nsh-test"`) {
		t.Errorf("err = %v, want the missing lookup error", err)
	}
}

func TestCreateDoesNotLookUpAFailedCreation(t *testing.T) {
	cli := &fakeCLI{interactive: errors.New("create failed")}
	p := WithCLI(cli)
	_, err := p.Create(context.Background(), &provider.CreateRequest{Repository: "octocat/demo"})
	if err == nil || !strings.Contains(err.Error(), "create failed") {
		t.Errorf("err = %v, want the create failure", err)
	}
	if len(cli.calls) != 1 || cli.calls[0].kind != "interactive" {
		t.Errorf("calls = %+v, want creation only, with no list lookup", cli.calls)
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

func TestProcessCLIOutputAndInteractiveUseTheGHExecutable(t *testing.T) {
	dir := t.TempDir()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Link(executable, dir+"/gh"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("NIGHTSHIFT_FAKE_GH", "1")

	cli := processCLI{}
	out, err := cli.Output(context.Background(), "probe")
	if err != nil || string(out) != "probe-out" {
		t.Errorf("Output = %q/%v, want probe-out", out, err)
	}
	_, err = cli.Output(context.Background(), "fail-detail")
	if err == nil || !strings.Contains(err.Error(), "gh fail-detail") || !strings.Contains(err.Error(), "first problem") || strings.Contains(err.Error(), "second problem") {
		t.Errorf("detail err = %v, want the gh command and first stderr line only", err)
	}
	_, err = cli.Output(context.Background(), "fail-quiet")
	if err == nil || !strings.Contains(err.Error(), "gh fail-quiet") || strings.Contains(err.Error(), ":  ") {
		t.Errorf("quiet err = %v, want the gh command without detail", err)
	}
	if err := cli.Interactive(context.Background(), "interactive-ok"); err != nil {
		t.Errorf("interactive success: %v", err)
	}
	if err := cli.Interactive(context.Background(), "interactive-fail"); err == nil || !strings.Contains(err.Error(), "gh interactive-fail") {
		t.Errorf("interactive err = %v, want the gh command named", err)
	}
}

func TestCodespacesDescriptorFlagsAndGeneratedDisplayName(t *testing.T) {
	p := New()
	descriptor := p.Descriptor()
	if descriptor.ID != ProviderID || descriptor.Name != "GitHub Codespaces" || descriptor.Detail == "" {
		t.Errorf("descriptor = %+v, want the shipped GitHub provider identity", descriptor)
	}
	flags := p.CreateFlags()
	if len(flags) != 5 || flags[0].Name != OptionMachine || flags[len(flags)-1].Name != OptionRetentionPeriod {
		t.Errorf("flags = %+v, want the five Codespaces create flags", flags)
	}
	name, err := nightshiftDisplayName()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(name, "nsh-") || len(name) != 20 {
		t.Errorf("display name = %q, want nsh- plus 16 hex characters", name)
	}
}

func TestCreateRejectsADisplayNameFailure(t *testing.T) {
	p := WithCLI(&fakeCLI{})
	p.displayName = func() (string, error) { return "", errors.New("no randomness") }
	_, err := p.Create(context.Background(), &provider.CreateRequest{})
	if err == nil || !strings.Contains(err.Error(), "name the codespace for lookup: no randomness") {
		t.Errorf("err = %v, want the display-name failure", err)
	}
}

func TestCreatedNameReportsLookupAndJSONFailures(t *testing.T) {
	p := WithCLI(&fakeCLI{outputErr: errors.New("list failed")})
	_, err := p.createdName(context.Background(), "", "nsh-test")
	if err == nil || !strings.Contains(err.Error(), "find the created codespace: list failed") {
		t.Errorf("list err = %v, want the lookup failure", err)
	}

	p = WithCLI(&fakeCLI{output: []byte(`not json`)})
	_, err = p.createdName(context.Background(), "", "nsh-test")
	if err == nil || !strings.Contains(err.Error(), "read the codespace list") {
		t.Errorf("json err = %v, want the decode failure", err)
	}
}

func TestAttachReportsSSHFailures(t *testing.T) {
	p := WithCLI(&fakeCLI{interactive: errors.New("ssh failed")})
	_, err := p.Attach(context.Background(), &provider.Session{Name: "space"})
	if err == nil || !strings.Contains(err.Error(), "ssh into space: ssh failed") {
		t.Errorf("err = %v, want the attach failure", err)
	}
}
