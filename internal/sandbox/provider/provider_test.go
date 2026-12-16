package provider

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"
)

type fakeProvider struct {
	descriptor Descriptor
	available  error
	flags      []CreateFlag
	delay      time.Duration
}

func (f fakeProvider) Descriptor() Descriptor { return f.descriptor }
func (f fakeProvider) CreateFlags() []CreateFlag {
	return append([]CreateFlag(nil), f.flags...)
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
func (f fakeProvider) ValidateCreate(*CreateRequest) error { return nil }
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
		flags:      []CreateFlag{{Name: "one"}},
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
