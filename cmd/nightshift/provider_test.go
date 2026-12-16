package main

import (
	"context"
	"errors"
	"flag"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/tmih06/nightshift/internal/sandbox/provider"
)

type terminalProvider struct {
	descriptor provider.Descriptor
	available  error
	flags      []provider.OptionFlag
	validate   error
	session    *provider.Session
	attach     provider.AttachOutcome
	attachErr  error
	created    bool
	sandboxes  []provider.Sandbox
	listErr    error
	stopFlags  []provider.OptionFlag
	stopped    string
	stopErr    error
}

func (p *terminalProvider) Descriptor() provider.Descriptor { return p.descriptor }
func (p *terminalProvider) CreateFlags() []provider.OptionFlag {
	return append([]provider.OptionFlag(nil), p.flags...)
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

func (p *terminalProvider) List(context.Context) ([]provider.Sandbox, error) {
	return append([]provider.Sandbox(nil), p.sandboxes...), p.listErr
}
func (p *terminalProvider) StopFlags() []provider.OptionFlag {
	return append([]provider.OptionFlag(nil), p.stopFlags...)
}
func (p *terminalProvider) Stop(_ context.Context, sandbox *provider.Sandbox, _ *provider.StopRequest) error {
	p.stopped = sandbox.Name
	return p.stopErr
}

func TestProviderFlagsAreDynamicAndOnlySuppliedWhenChanged(t *testing.T) {
	fs := flag.NewFlagSet("test", flag.ContinueOnError)
	values, err := registerProviderFlags(fs, []provider.OptionFlag{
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
	_, err := registerProviderFlags(fs, []provider.OptionFlag{{Name: "same"}, {Name: "same"}})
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
	gh.descriptor.Name = "GitHub Codespaces"
	gh.available = provider.ErrNotConnected
	_, _, err = selectSandboxProvider(context.Background(), "github", registry)
	if err == nil || err.Error() != "GitHub Codespaces: provider is not connected" {
		t.Errorf("err = %v, want one concise not-connected line", err)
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

func TestSelectSandboxEntryResolvesNamesAcrossProviders(t *testing.T) {
	local := &terminalProvider{
		descriptor: provider.Descriptor{ID: "local", Name: "Local"},
		sandboxes: []provider.Sandbox{{
			Name:           "pod-one",
			AlternateNames: []string{"claim-one"},
			Template:       "base",
			Phase:          "Running",
		}},
	}
	gh := &terminalProvider{
		descriptor: provider.Descriptor{ID: "github-codespaces", Name: "GitHub Codespaces"},
		sandboxes:  []provider.Sandbox{{Name: "space-one", Phase: "Available", Target: "octocat/demo"}},
	}
	registry := provider.NewRegistry(local, gh)
	entry, cancelled, err := selectSandboxEntry(context.Background(), registry, "", "claim-one", "Stop which sandbox?")
	if err != nil || cancelled {
		t.Fatalf("entry=%+v cancelled=%t err=%v", entry, cancelled, err)
	}
	if entry.Provider != local || entry.Sandbox.Name != "pod-one" {
		t.Errorf("entry = %+v, want the Local pod through its claim alias", entry)
	}
	entry, _, err = selectSandboxEntry(context.Background(), registry, "github", "space-one", "Stop which sandbox?")
	if err != nil {
		t.Fatal(err)
	}
	if entry.Provider != gh {
		t.Errorf("entry provider = %+v, want GitHub after the provider filter", entry.Provider.Descriptor())
	}
	if _, _, err := selectSandboxEntry(context.Background(), registry, "", "missing", "Stop which sandbox?"); err == nil ||
		!strings.Contains(err.Error(), `unknown sandbox "missing"`) {
		t.Errorf("missing err = %v, want unknown sandbox", err)
	}
}

func TestSelectSandboxEntryReportsAmbiguousNamesAndProviderFailures(t *testing.T) {
	local := &terminalProvider{descriptor: provider.Descriptor{ID: "local", Name: "Local"}, sandboxes: []provider.Sandbox{{Name: "same"}}}
	gh := &terminalProvider{descriptor: provider.Descriptor{ID: "github-codespaces", Name: "GitHub Codespaces"}, sandboxes: []provider.Sandbox{{Name: "same"}}}
	_, _, err := selectSandboxEntry(context.Background(), provider.NewRegistry(local, gh), "", "same", "Stop which sandbox?")
	if err == nil || !strings.Contains(err.Error(), "pass --provider") {
		t.Errorf("ambiguous err = %v, want the provider filter hint", err)
	}

	broken := &terminalProvider{descriptor: provider.Descriptor{ID: "broken", Name: "Broken"}, listErr: errors.New("backend down")}
	_, _, err = selectSandboxEntry(context.Background(), provider.NewRegistry(broken), "", "anything", "Stop which sandbox?")
	if err == nil || !strings.Contains(err.Error(), "Broken: backend down") {
		t.Errorf("all-failed err = %v, want the provider list failure", err)
	}
}

func TestSandboxEntryLinesIncludeProviderAndGenericFields(t *testing.T) {
	local := &terminalProvider{descriptor: provider.Descriptor{ID: "local", Name: "Local"}}
	gh := &terminalProvider{descriptor: provider.Descriptor{ID: "github-codespaces", Name: "GitHub Codespaces"}}
	lines := sandboxEntryLines([]provider.SandboxEntry{
		{Provider: local, Sandbox: provider.Sandbox{Name: "pod-one", Template: "base", Phase: "Running", Target: "acme/rocket@main"}},
		{Provider: gh, Sandbox: provider.Sandbox{Name: "space-one", Template: "basicLinux32gb", Phase: "Available", Target: "octocat/demo"}},
	})
	for _, want := range []string{"PROVIDER", "Local", "GitHub Codespaces", "pod-one", "space-one", "Available", "octocat/demo"} {
		if !strings.Contains(lines, want) {
			t.Errorf("lines lack %q:\n%s", want, lines)
		}
	}
}

func TestStopProviderSandboxUsesTheOwningProvider(t *testing.T) {
	gh := &terminalProvider{descriptor: provider.Descriptor{ID: "github-codespaces", Name: "GitHub Codespaces"}}
	registry := provider.NewRegistry(gh)
	entry := &provider.SandboxEntry{Provider: gh, Sandbox: provider.Sandbox{Name: "space-one"}}
	out, err := captureStdout(t, func() error {
		return stopProviderSandbox(context.Background(), registry, entry, &provider.StopRequest{Options: map[string]string{}})
	})
	if err != nil {
		t.Fatal(err)
	}
	if gh.stopped != "space-one" || !strings.Contains(out, "stopped space-one") {
		t.Errorf("stopped=%q out=%q, want the GitHub sandbox stopped", gh.stopped, out)
	}
}

func TestLifecycleProvidersResolveAliasesWithoutAvailabilityProbes(t *testing.T) {
	gh := &terminalProvider{descriptor: provider.Descriptor{ID: "github-codespaces"}, available: errors.New("must not probe")}
	registry := provider.NewRegistry(&terminalProvider{descriptor: provider.Descriptor{ID: "local"}}, gh)
	providers, err := lifecycleProviders(registry, "github")
	if err != nil {
		t.Fatal(err)
	}
	if len(providers) != 1 || providers[0] != gh {
		t.Errorf("providers = %+v, want only the aliased GitHub provider", providers)
	}
	if _, err := lifecycleProviders(registry, "bogus"); err == nil || !strings.Contains(err.Error(), "unknown provider") {
		t.Errorf("err = %v, want unknown provider", err)
	}
}

func TestSandboxSelectionEndMessageGivesCancellationPrecedence(t *testing.T) {
	message, done := sandboxSelectionEndMessage(nil, true)
	if !done || message != "cancelled\n" {
		t.Errorf("cancelled selection message = %q/%t, want cancelled", message, done)
	}
	message, done = sandboxSelectionEndMessage(nil, false)
	if !done || message != "no sandboxes\n" {
		t.Errorf("empty selection message = %q/%t, want no sandboxes", message, done)
	}
	if message, done = sandboxSelectionEndMessage(&provider.SandboxEntry{}, false); done || message != "" {
		t.Errorf("selected entry message = %q/%t, want no terminal message", message, done)
	}
}

func captureStderr(t *testing.T, fn func()) string {
	t.Helper()
	old := os.Stderr
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe stderr: %v", err)
	}
	os.Stderr = w
	fn()
	if err := w.Close(); err != nil {
		t.Fatalf("close stderr pipe: %v", err)
	}
	os.Stderr = old
	raw, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("read stderr pipe: %v", err)
	}
	if err := r.Close(); err != nil {
		t.Fatalf("close stderr reader: %v", err)
	}
	return string(raw)
}

func TestMergedLifecycleHidesUnconnectedProviders(t *testing.T) {
	gh := &terminalProvider{
		descriptor: provider.Descriptor{ID: "github-codespaces", Name: "GitHub Codespaces"},
		listErr:    provider.ErrNotConnected,
	}
	registry := provider.NewRegistry(gh)
	result, err := listProviderSandboxes(context.Background(), registry, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Errors) != 0 {
		t.Errorf("merged errors = %v, want the unconnected provider hidden", result.Errors)
	}
	result, err = listProviderSandboxes(context.Background(), registry, "github")
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Errors) != 1 || !errors.Is(result.Errors[0], provider.ErrNotConnected) {
		t.Errorf("explicit errors = %v, want the concise not-connected error", result.Errors)
	}
}

func TestSelectSandboxEntryWarnsWhenAProviderCannotList(t *testing.T) {
	empty := &terminalProvider{descriptor: provider.Descriptor{ID: "github-codespaces", Name: "GitHub Codespaces"}}
	broken := &terminalProvider{descriptor: provider.Descriptor{ID: "local", Name: "Local"}, listErr: errors.New("cluster unavailable")}
	var entry *provider.SandboxEntry
	var cancelled bool
	var err error
	warning := captureStderr(t, func() {
		entry, cancelled, err = selectSandboxEntry(context.Background(), provider.NewRegistry(empty, broken), "", "", "Stop which sandbox?")
	})
	if err != nil || cancelled || entry != nil {
		t.Fatalf("entry=%+v cancelled=%t err=%v, want an empty partial catalogue", entry, cancelled, err)
	}
	if !strings.Contains(warning, "warning: Local: cluster unavailable") {
		t.Errorf("stderr = %q, want the partial provider warning before 'no sandboxes'", warning)
	}
}

func TestLocalProviderAvailableProbesTheServices(t *testing.T) {
	srv, _ := newShellAPIServer(t)
	local := newLocalSandboxProvider(&workerOptions{api: srv.URL, token: "t"})
	if err := local.Available(context.Background()); err != nil {
		t.Fatalf("healthy Local services: %v", err)
	}
	local.Close()

	unhealthy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `{"code":"unavailable","message":"down"}`, http.StatusServiceUnavailable)
	}))
	defer unhealthy.Close()
	local = newLocalSandboxProvider(&workerOptions{api: unhealthy.URL, token: "t"})
	if err := local.Available(context.Background()); err == nil || !strings.Contains(err.Error(), "probe the Local services") {
		t.Errorf("err = %v, want the health probe failure", err)
	}
}

func TestSelectSandboxProviderFailsWhenNoneAreHealthy(t *testing.T) {
	local := &terminalProvider{descriptor: provider.Descriptor{ID: "local"}, available: errors.New("cluster down")}
	gh := &terminalProvider{descriptor: provider.Descriptor{ID: "github-codespaces"}, available: errors.New("gh offline")}
	_, _, err := selectSandboxProvider(context.Background(), "", provider.NewRegistry(local, gh))
	if err == nil || !strings.Contains(err.Error(), "no healthy sandbox providers") {
		t.Errorf("err = %v, want a no-healthy-provider error instead of an empty picker", err)
	}
}
