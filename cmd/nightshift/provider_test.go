package main

import (
	"context"
	"errors"
	"flag"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/tmih06/nightshift/internal/sandbox/provider"
)

type terminalProvider struct {
	descriptor provider.Descriptor
	available  error
	flags      []provider.CreateFlag
	validate   error
	session    *provider.Session
	attach     provider.AttachOutcome
	attachErr  error
	created    bool
}

func (p *terminalProvider) Descriptor() provider.Descriptor { return p.descriptor }
func (p *terminalProvider) CreateFlags() []provider.CreateFlag {
	return append([]provider.CreateFlag(nil), p.flags...)
}
func (p *terminalProvider) Available(context.Context) error { return p.available }
func (p *terminalProvider) ValidateCreate(*provider.CreateRequest) error {
	return p.validate
}
func (p *terminalProvider) Create(context.Context, *provider.CreateRequest) (*provider.Session, error) {
	p.created = true
	return p.session, nil
}
func (p *terminalProvider) Attach(context.Context, *provider.Session) (provider.AttachOutcome, error) {
	return p.attach, p.attachErr
}

func TestProviderFlagsAreDynamicAndOnlySuppliedWhenChanged(t *testing.T) {
	fs := flag.NewFlagSet("test", flag.ContinueOnError)
	values, err := registerProviderFlags(fs, []provider.CreateFlag{
		{Name: "machine", Usage: "machine type"},
		{Name: "pool", Usage: "warm pool", Default: "base-pool"},
		{Name: "destroy-volume", Usage: "delete the volume", Bool: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := fs.Parse([]string{"--machine", "basicLinux32gb", "--destroy-volume"}); err != nil {
		t.Fatal(err)
	}
	got := suppliedOptions(fs, values)
	if got["machine"] != "basicLinux32gb" || got["destroy-volume"] != "true" {
		t.Errorf("supplied options = %v, want machine and destroy-volume", got)
	}
	if _, ok := got["pool"]; ok {
		t.Errorf("pool defaulted into options: %v, want only changed flags", got)
	}

	if err := fs.Parse([]string{"--destroy-volume=false"}); err != nil {
		t.Fatal(err)
	}
	if got := suppliedOptions(fs, values)["destroy-volume"]; got != "false" {
		t.Errorf("destroy-volume = %q, want false after explicit false", got)
	}
}

func TestProviderFlagDuplicatesAreCatalogueErrors(t *testing.T) {
	fs := flag.NewFlagSet("test", flag.ContinueOnError)
	_, err := registerProviderFlags(fs, []provider.CreateFlag{{Name: "same"}, {Name: "same"}})
	if err == nil || !strings.Contains(err.Error(), "twice") {
		t.Errorf("err = %v, want a duplicate registration error", err)
	}
}

func TestShippedProviderCatalogueRegistersUniqueFlags(t *testing.T) {
	registry := newSandboxProviderRegistry(&workerOptions{})
	fs := flag.NewFlagSet("test", flag.ContinueOnError)
	if _, err := registerProviderFlags(fs, registry.CreateFlags()); err != nil {
		t.Fatal(err)
	}
	if len(registry.Catalogue()) != 2 {
		t.Errorf("catalogue size = %d, want Local plus GitHub Codespaces", len(registry.Catalogue()))
	}
}

func TestRequireProviderUsesAliasesAndAvailability(t *testing.T) {
	gh := &terminalProvider{descriptor: provider.Descriptor{ID: "github-codespaces"}}
	registry := provider.NewRegistry(&terminalProvider{descriptor: provider.Descriptor{ID: "local"}}, gh)
	got, cancelled, err := selectSandboxProvider(context.Background(), "github", registry)
	if err != nil || cancelled {
		t.Fatalf("selected=%v cancelled=%t err=%v", got, cancelled, err)
	}
	if got != gh {
		t.Errorf("selected %+v, want the aliased GitHub provider", got)
	}

	gh.available = errors.New("gh is not connected")
	_, _, err = selectSandboxProvider(context.Background(), "github", registry)
	if err == nil || !strings.Contains(err.Error(), "gh is not connected") {
		t.Errorf("err = %v, want the backend availability error", err)
	}
	_, _, err = selectSandboxProvider(context.Background(), "bogus", registry)
	if err == nil || !strings.Contains(err.Error(), "github-codespaces") {
		t.Errorf("err = %v, want the valid provider IDs", err)
	}
}

func TestProviderPickerModelKeys(t *testing.T) {
	local := &terminalProvider{descriptor: provider.Descriptor{ID: "local", Name: "Local", Detail: "Kubernetes"}}
	gh := &terminalProvider{descriptor: provider.Descriptor{ID: "github-codespaces", Name: "GitHub Codespaces", Detail: "gh"}}
	m := &providerPickerModel{items: []provider.Provider{local, gh}}
	next, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyDown})
	if cmd != nil {
		t.Fatalf("down issued a command")
	}
	m = asProviderPicker(t, next)
	if m.cursor != 1 {
		t.Errorf("cursor = %d, want 1", m.cursor)
	}
	next, cmd = m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = asProviderPicker(t, next)
	if cmd == nil || m.chosen != gh {
		t.Errorf("enter: chosen=%+v cmd=%v, want GitHub selected and quit", m.chosen, cmd != nil)
	}
	next, _ = (&providerPickerModel{items: []provider.Provider{local}}).Update(tea.KeyPressMsg{Code: tea.KeyEscape})
	if !asProviderPicker(t, next).cancelled {
		t.Error("esc did not cancel the provider picker")
	}
	view := m.View().Content
	if !strings.Contains(view, "Create a sandbox where?") || !strings.Contains(view, "GitHub Codespaces") {
		t.Errorf("view = %q, want the picker title and provider", view)
	}
	if !strings.Contains(view, "✓ Local") || !strings.Contains(view, "✓ "+bold("GitHub Codespaces")) {
		t.Errorf("view = %q, want a health tick on the left of every provider", view)
	}
}

func asProviderPicker(t *testing.T, next tea.Model) *providerPickerModel {
	t.Helper()
	m, ok := next.(*providerPickerModel)
	if !ok {
		t.Fatalf("model = %T, want *providerPickerModel", next)
	}
	return m
}

func TestCreateRequestCarriesOnlyTheProviderNeutralShape(t *testing.T) {
	original := map[string]string{"machine": "basic"}
	so := &shellArgs{
		provider:      "github-codespaces",
		branch:        "feature",
		repo:          "octocat/demo",
		keep:          true,
		destroyOnExit: false,
		options:       original,
	}
	req := so.createRequest()
	if req.Repository != so.repo || req.Branch != so.branch || req.Keep != so.keep {
		t.Errorf("request = %+v, want the CLI lifecycle fields", req)
	}
	original["machine"] = "changed"
	if req.Options["machine"] != "basic" {
		t.Errorf("machine = %q, want createRequest to copy the option bag", req.Options["machine"])
	}
}

func TestLocalProviderValidationKeepsItsLegacyCombinations(t *testing.T) {
	p := newLocalSandboxProvider(&workerOptions{})
	for _, tc := range []struct {
		name string
		req  *provider.CreateRequest
		want string
	}{
		{
			name: "attach with repository",
			req:  &provider.CreateRequest{Repository: "acme/rocket", Options: map[string]string{"attach": "box"}},
			want: "takes no repository",
		},
		{
			name: "volume without repository",
			req:  &provider.CreateRequest{Options: map[string]string{"destroy-volume": "true"}},
			want: "only applies to a repository checkout",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := p.ValidateCreate(tc.req)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v, want %q", err, tc.want)
			}
		})
	}
	if err := p.ValidateCreate(&provider.CreateRequest{
		Repository: "acme/rocket",
		Options:    map[string]string{"destroy-volume": "true"},
	}); err != nil {
		t.Errorf("valid repository checkout: err = %v", err)
	}
}

func TestRegistryRejectsForeignFlagsByOwner(t *testing.T) {
	registry := newSandboxProviderRegistry(&workerOptions{})
	catalogue := registry.Catalogue()
	local, gh := catalogue[0], catalogue[1]
	err := registry.ValidateCreate(local, &provider.CreateRequest{Options: map[string]string{"machine": "basic"}})
	if err == nil || !strings.Contains(err.Error(), "--machine only applies to the GitHub Codespaces provider") {
		t.Errorf("local machine err = %v, want the GitHub owner named", err)
	}
	err = registry.ValidateCreate(gh, &provider.CreateRequest{Options: map[string]string{"pool": "base-pool"}})
	if err == nil || !strings.Contains(err.Error(), "--pool only applies to the Local provider") {
		t.Errorf("github pool err = %v, want the Local owner named", err)
	}
}

func TestProviderLifecycleValidatesBeforeCreating(t *testing.T) {
	p := &terminalProvider{validate: errors.New("bad combination")}
	err := runProviderSandbox(context.Background(), provider.NewRegistry(p), p, &provider.CreateRequest{})
	if err == nil || !strings.Contains(err.Error(), "bad combination") {
		t.Errorf("err = %v, want validation", err)
	}
	if p.created {
		t.Error("Create ran after validation failed")
	}
}

func TestSBXNewHelpIsGeneratedFromTheCatalogue(t *testing.T) {
	out, err := captureStdout(t, func() error { return printHelpTopic([]string{"sbx", "new"}) })
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"Local flags:", "--pool string", "GitHub Codespaces flags:", "--machine string", "--retention-period string",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("sbx new help lacks %q:\n%s", want, out)
		}
	}
}
