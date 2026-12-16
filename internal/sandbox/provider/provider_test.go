package provider

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"
)

type fakeProvider struct {
	descriptor Descriptor
	available  error
	validate   error
	flags      []OptionFlag
	delay      time.Duration
}

func (f fakeProvider) Descriptor() Descriptor { return f.descriptor }
func (f fakeProvider) CreateFlags() []OptionFlag {
	return append([]OptionFlag(nil), f.flags...)
}
func (f fakeProvider) Available(ctx context.Context) error {
	if f.delay != 0 {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(f.delay):
		}
	}
	return f.available
}
func (f fakeProvider) ValidateCreate(*CreateRequest) error { return f.validate }
func (f fakeProvider) Create(context.Context, *CreateRequest) (*Session, error) {
	return nil, errors.New("not implemented")
}
func (f fakeProvider) Attach(context.Context, *Session) (AttachOutcome, error) {
	return AttachOutcome{}, errors.New("not implemented")
}

func TestRegistryAvailableKeepsCatalogueOrderAndProbesConcurrently(t *testing.T) {
	started := make(chan string, 2)
	release := make(chan struct{})
	blocking := func(id string) Provider {
		return probeProvider{
			fakeProvider: fakeProvider{descriptor: Descriptor{ID: id}},
			started:      started,
			release:      release,
		}
	}
	quick := fakeProvider{descriptor: Descriptor{ID: "quick"}}
	unavailable := fakeProvider{
		descriptor: Descriptor{ID: "unavailable"},
		available:  errors.New("not connected"),
	}
	registry := NewRegistry(blocking("slow-one"), unavailable, blocking("slow-two"), quick)

	result := make(chan []Provider, 1)
	go func() { result <- registry.Available(context.Background()) }()
	for range 2 {
		select {
		case <-started:
		case <-time.After(time.Second):
			close(release)
			t.Fatal("the second slow probe never started; probes ran sequentially")
		}
	}
	close(release)
	var got []Provider
	select {
	case got = <-result:
	case <-time.After(time.Second):
		t.Fatal("availability probes did not finish")
	}
	ids := make([]string, 0, len(got))
	for _, p := range got {
		ids = append(ids, p.Descriptor().ID)
	}
	if !reflect.DeepEqual(ids, []string{"slow-one", "slow-two", "quick"}) {
		t.Errorf("available IDs = %v, want configured providers in catalogue order", ids)
	}
}

type probeProvider struct {
	fakeProvider
	started chan<- string
	release <-chan struct{}
}

func (p probeProvider) Available(ctx context.Context) error {
	p.started <- p.descriptor.ID
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-p.release:
		return nil
	}
}

func TestRegistryRequireResolvesAliasesAndReportsUnknown(t *testing.T) {
	gh := fakeProvider{descriptor: Descriptor{ID: "github-codespaces"}}
	registry := NewRegistry(fakeProvider{descriptor: Descriptor{ID: "local"}}, gh)
	got, err := registry.Require(context.Background(), "github", map[string]string{"github": "github-codespaces"})
	if err != nil {
		t.Fatal(err)
	}
	if got.Descriptor().ID != "github-codespaces" {
		t.Errorf("ID = %q, want github-codespaces", got.Descriptor().ID)
	}
	if _, err := registry.Require(context.Background(), "bogus", nil); err == nil {
		t.Error("unknown provider resolved")
	}
}

func TestRegistryCatalogueAndFlagsAreCopies(t *testing.T) {
	one := fakeProvider{
		descriptor: Descriptor{ID: "one"},
		flags:      []OptionFlag{{Name: "one"}},
	}
	registry := NewRegistry(one)
	catalogue := registry.Catalogue()
	if len(catalogue) != 1 || catalogue[0].Descriptor().ID != "one" {
		t.Fatalf("catalogue = %+v, want the registered provider", catalogue)
	}
	flags := registry.CreateFlags()
	if len(flags) != 1 || flags[0].Name != "one" {
		t.Fatalf("flags = %+v, want the provider flag", flags)
	}
	flags[0].Name = "changed"
	if got := registry.CreateFlags()[0].Name; got != "one" {
		t.Errorf("stored flag name changed to %q; provider returned mutable state", got)
	}
}

func TestCreateRequestOptions(t *testing.T) {
	req := &CreateRequest{Options: map[string]string{"machine": "basic"}}
	if got := req.Option("machine"); got != "basic" {
		t.Errorf("machine = %q, want basic", got)
	}
	if !req.HasOption("machine") || req.HasOption("missing") {
		t.Error("HasOption does not distinguish supplied from missing options")
	}
	if got := (&CreateRequest{}).Option("machine"); got != "" {
		t.Errorf("missing option = %q, want empty", got)
	}
}

func TestRegistryValidateCreateRejectsForeignFlagsBeforeProviderValidation(t *testing.T) {
	selected := fakeProvider{
		descriptor: Descriptor{ID: "selected", Name: "Selected"},
		validate:   errors.New("provider validation must not run"),
		flags:      []OptionFlag{{Name: "own"}},
	}
	other := fakeProvider{
		descriptor: Descriptor{ID: "other", Name: "Other"},
		flags:      []OptionFlag{{Name: "foreign"}},
	}
	registry := NewRegistry(selected, other)
	err := registry.ValidateCreate(selected, &CreateRequest{Options: map[string]string{"foreign": "x"}})
	if err == nil || err.Error() != "--foreign only applies to the Other provider" {
		t.Errorf("foreign owner err = %v, want the owner named", err)
	}

	err = registry.ValidateCreate(selected, &CreateRequest{Options: map[string]string{"unknown": "x"}})
	if err == nil || err.Error() != "--unknown is not a Selected create flag" {
		t.Errorf("unknown flag err = %v, want the selected provider named", err)
	}
}

func TestRegistryValidateCreateDelegatesAfterOwnershipPasses(t *testing.T) {
	selected := fakeProvider{
		descriptor: Descriptor{ID: "selected"},
		validate:   errors.New("bad combination"),
		flags:      []OptionFlag{{Name: "own"}},
	}
	registry := NewRegistry(selected)
	if err := registry.ValidateCreate(selected, &CreateRequest{Options: map[string]string{"own": "x"}}); err == nil ||
		!strings.Contains(err.Error(), "validate selected create request: bad combination") {
		t.Errorf("err = %v, want the wrapped provider validation error", err)
	}
	selected.validate = nil
	if err := registry.ValidateCreate(selected, &CreateRequest{Options: map[string]string{"own": "x"}}); err != nil {
		t.Errorf("valid owned option: err = %v", err)
	}
}

func TestFirstForeignOptionIsDeterministic(t *testing.T) {
	selected := fakeProvider{flags: []OptionFlag{{Name: "own"}}}
	name, foreign := firstForeignOption(selected.CreateFlags(), map[string]string{
		"zeta": "1", "alpha": "1", "own": "1",
	})
	if !foreign || name != "alpha" {
		t.Errorf("first foreign = %q/%t, want alpha", name, foreign)
	}
	if name, foreign = firstForeignOption(selected.CreateFlags(), nil); foreign || name != "" {
		t.Errorf("first foreign = %q/%t, want none", name, foreign)
	}
}

func TestRegistryRequireReportsNotConnectedByDisplayName(t *testing.T) {
	gh := fakeProvider{
		descriptor: Descriptor{ID: "github-codespaces", Name: "GitHub Codespaces"},
		available:  fmt.Errorf("%w: run `gh auth login -s codespace`", ErrNotConnected),
	}
	_, err := NewRegistry(gh).Require(context.Background(), "github-codespaces", nil)
	if err == nil || err.Error() != "GitHub Codespaces: provider is not connected: run `gh auth login -s codespace`" {
		t.Errorf("err = %v, want one concise not-connected line", err)
	}
}

func TestRegistryRequireReportsUnavailableAndIDs(t *testing.T) {
	unavailable := fakeProvider{descriptor: Descriptor{ID: "github-codespaces"}, available: errors.New("not connected")}
	local := fakeProvider{descriptor: Descriptor{ID: "local"}}
	registry := NewRegistry(local, unavailable)
	_, err := registry.Require(context.Background(), "github-codespaces", nil)
	if err == nil || !strings.Contains(err.Error(), "github-codespaces is unavailable: not connected") {
		t.Errorf("err = %v, want the availability error", err)
	}
	if got := registry.IDs(); !reflect.DeepEqual(got, []string{"local", "github-codespaces"}) {
		t.Errorf("IDs = %v, want catalogue order", got)
	}
}

type lifecycleFake struct {
	fakeProvider
	sandboxes []Sandbox
	listErr   error
	stopFlags []OptionFlag
	stopped   string
}

func (f *lifecycleFake) List(context.Context) ([]Sandbox, error) {
	return append([]Sandbox(nil), f.sandboxes...), f.listErr
}

func (f *lifecycleFake) StopFlags() []OptionFlag {
	return append([]OptionFlag(nil), f.stopFlags...)
}

func (f *lifecycleFake) Stop(_ context.Context, sandbox *Sandbox, _ *StopRequest) error {
	f.stopped = sandbox.Name
	return nil
}

func TestRegistryListSandboxesMergesSuccessesAndProviderFailures(t *testing.T) {
	local := &lifecycleFake{
		fakeProvider: fakeProvider{descriptor: Descriptor{ID: "local", Name: "Local"}},
		sandboxes:    []Sandbox{{Name: "local-box"}},
	}
	gh := &lifecycleFake{
		fakeProvider: fakeProvider{descriptor: Descriptor{ID: "github-codespaces", Name: "GitHub Codespaces"}},
		sandboxes:    []Sandbox{{Name: "space"}},
	}
	broken := &lifecycleFake{
		fakeProvider: fakeProvider{descriptor: Descriptor{ID: "broken", Name: "Broken"}},
		listErr:      errors.New("backend down"),
	}
	result := NewRegistry(local, gh, broken, fakeProvider{descriptor: Descriptor{ID: "create-only"}}).ListSandboxes(context.Background())
	if result.Attempted != 3 {
		t.Errorf("attempted = %d, want the three list-capable providers", result.Attempted)
	}
	if len(result.Entries) != 2 || result.Entries[0].Sandbox.Name != "local-box" || result.Entries[1].Sandbox.Name != "space" {
		t.Errorf("entries = %+v, want Local then GitHub sandboxes", result.Entries)
	}
	if len(result.Errors) != 1 || !strings.Contains(result.Errors[0].Error(), "Broken: backend down") {
		t.Errorf("errors = %v, want the provider-named failure", result.Errors)
	}
}

func TestRegistryValidateStopOwnsProviderFlags(t *testing.T) {
	local := &lifecycleFake{
		fakeProvider: fakeProvider{descriptor: Descriptor{ID: "local", Name: "Local"}},
		stopFlags:    []OptionFlag{{Name: "destroy-volume"}},
	}
	gh := &lifecycleFake{fakeProvider: fakeProvider{descriptor: Descriptor{ID: "github-codespaces", Name: "GitHub Codespaces"}}}
	registry := NewRegistry(local, gh)
	if err := registry.ValidateStop(local, &StopRequest{Options: map[string]string{"destroy-volume": "true"}}); err != nil {
		t.Errorf("owned stop flag: %v", err)
	}
	err := registry.ValidateStop(gh, &StopRequest{Options: map[string]string{"destroy-volume": "true"}})
	if err == nil || !strings.Contains(err.Error(), "--destroy-volume only applies to the Local provider") {
		t.Errorf("foreign stop flag err = %v, want the Local owner", err)
	}
	err = registry.ValidateStop(gh, &StopRequest{Options: map[string]string{"bogus": "true"}})
	if err == nil || !strings.Contains(err.Error(), "not a GitHub Codespaces stop flag") {
		t.Errorf("unknown stop flag err = %v", err)
	}
	if err := registry.ValidateStop(fakeProvider{descriptor: Descriptor{ID: "create-only", Name: "Create only"}}, &StopRequest{}); err == nil ||
		!strings.Contains(err.Error(), "does not support stopping") {
		t.Errorf("create-only err = %v, want unsupported stop", err)
	}
}

func TestSandboxMatchesPrimaryAndAlternateNames(t *testing.T) {
	sandbox := &Sandbox{Name: "pod-name", AlternateNames: []string{"claim-name"}}
	if !sandbox.MatchesName("pod-name") || !sandbox.MatchesName("claim-name") || sandbox.MatchesName("other") {
		t.Error("MatchesName does not cover exactly the primary and alternate names")
	}
}
