// Package provider is the small contract every sandbox provider implements.
// The terminal owns selection and final reporting; a provider owns capability
// detection, provider-specific request validation, sandbox creation, and the
// attach mechanism. Adding a provider means adding one implementation and
// registering it with the terminal.
package provider

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
)

// Descriptor is what the picker shows for a provider.
type Descriptor struct {
	ID     string
	Name   string
	Detail string
}

// CreateRequest is the provider-independent part of `sbx new` plus an
// option bag for provider-specific flags. Options are present only when the
// user supplied them. The registry rejects flags another provider owns, so a
// provider's own validation only handles its semantics.
type CreateRequest struct {
	Repository    string
	Branch        string
	Keep          bool
	DestroyOnExit bool
	Options       map[string]string
}

// Option reads one provider-specific option.
func (r *CreateRequest) Option(name string) string {
	if r.Options == nil {
		return ""
	}
	return r.Options[name]
}

// HasOption is whether the user supplied one provider-specific option.
func (r *CreateRequest) HasOption(name string) bool {
	_, ok := r.Options[name]
	return ok
}

// Session is a sandbox handle passed to Attach. Create returns one; attach
// and stop-by-name flows reconstruct one from the provider catalogue. Cleanup
// destroys it when the user asked for destruction on exit and is nil when
// the sandbox stays running. The hints are the universal nsh commands shown
// after detach or shell exit.
type Session struct {
	Name         string
	Cleanup      func(context.Context) error
	ReattachHint string
	StopHint     string
}

// Sandbox is one existing sandbox in a provider-neutral list. Name is what
// the provider's attach and stop operations take; alternate names preserve
// provider aliases such as a Local claim name. Template, phase, and target
// are display fields rather than required semantics: a provider fills in the
// closest native machine/template, state, and repository or workload target.
type Sandbox struct {
	Name           string
	AlternateNames []string
	Template       string
	Phase          string
	Target         string
	Volume         string
	OwnerKind      string
	OwnerName      string
	ReattachHint   string
	StopHint       string
}

// MatchesName is whether name identifies this sandbox by its primary or an
// alternate provider-native name.
func (s *Sandbox) MatchesName(name string) bool {
	if s.Name == name {
		return true
	}
	return slices.Contains(s.AlternateNames, name)
}

// SandboxEntry attaches the owning provider to one listed sandbox.
type SandboxEntry struct {
	Provider Provider
	Sandbox  Sandbox
}

// ListResult is the merged result across providers. Errors are per-provider:
// one unavailable backend must not hide the sandboxes another provider can
// still manage.
type ListResult struct {
	Entries   []SandboxEntry
	Errors    []error
	Attempted int
}

// Lister is the optional provider capability behind `sbx ls` and name
// resolution for attach/stop.
type Lister interface {
	List(ctx context.Context) ([]Sandbox, error)
}

// StopRequest carries provider-specific stop options. The registry rejects
// flags owned by another provider before Stop runs. Interactive is true when
// the user picked the sandbox in a terminal and can answer provider-specific
// follow-up questions.
type StopRequest struct {
	Options     map[string]string
	Interactive bool
}

// ErrUserCancelled marks a provider-owned follow-up prompt dismissed by the
// user; the terminal prints the shared cancellation line.
var ErrUserCancelled = errors.New("cancelled")

// ErrNotConnected marks a provider whose account or backend was never
// connected. Unfiltered lifecycle commands treat that provider as absent;
// explicitly selecting it reports the provider's short connection guidance.
var ErrNotConnected = errors.New("provider is not connected")

// Stopper is the optional provider capability behind `sbx stop`.
type Stopper interface {
	StopFlags() []OptionFlag
	Stop(ctx context.Context, sandbox *Sandbox, req *StopRequest) error
}

// AttachOutcome is how an interactive attach ended. External SSH clients do
// not always distinguish a detach from a shell exit; they report Ended for
// every clean exit.
type AttachOutcome struct {
	Detached bool
	Ended    bool
}

// OptionFlag is one provider-specific command-line flag. Bool flags accept
// both `--name` and `--name=true`; every other value is passed to the
// provider as a string so the provider owns its validation. Default is shown
// in help but deliberately not supplied in CreateRequest.Options: an absent
// option means the provider applies its own default.
type OptionFlag struct {
	Name    string
	Usage   string
	Default string
	Bool    bool
}

// Provider is one sandbox backend. Available returns nil when the backend is
// configured well enough to use; its error is shown when the user explicitly
// asks for that backend. Create must not attach. Attach owns the interactive
// terminal until the session ends.
type Provider interface {
	Descriptor() Descriptor
	CreateFlags() []OptionFlag
	Available(ctx context.Context) error
	ValidateCreate(req *CreateRequest) error
	Create(ctx context.Context, req *CreateRequest) (*Session, error)
	Attach(ctx context.Context, session *Session) (AttachOutcome, error)
}

// Registry is the terminal's ordered provider catalogue.
type Registry struct {
	providers []Provider
}

func NewRegistry(providers ...Provider) *Registry {
	return &Registry{providers: append([]Provider(nil), providers...)}
}

// Lookup finds a provider by canonical ID without probing its health.
func (r *Registry) Lookup(id string) (Provider, bool) {
	for _, p := range r.providers {
		if p.Descriptor().ID == id {
			return p, true
		}
	}
	return nil, false
}

// Catalogue is every registered provider, whether currently configured or not.
func (r *Registry) Catalogue() []Provider {
	return append([]Provider(nil), r.providers...)
}

// CreateFlags is the catalogue's provider-specific flags in provider order.
// The terminal rejects duplicate registrations when it binds them.
func (r *Registry) CreateFlags() []OptionFlag {
	var out []OptionFlag
	for _, p := range r.providers {
		out = append(out, p.CreateFlags()...)
	}
	return out
}

// StopFlags is the catalogue's provider-specific stop flags in provider order.
func (r *Registry) StopFlags() []OptionFlag {
	var out []OptionFlag
	for _, p := range r.providers {
		if stopper, ok := p.(Stopper); ok {
			out = append(out, stopper.StopFlags()...)
		}
	}
	return out
}

// ListSandboxes lists every provider that supports listing, concurrently and
// in catalogue order. A provider's failure is recorded beside the successes
// instead of failing the whole gateway.
func (r *Registry) ListSandboxes(ctx context.Context) ListResult {
	entries := make([][]Sandbox, len(r.providers))
	errs := make([]error, len(r.providers))
	attempted := 0
	var wg sync.WaitGroup
	for i, p := range r.providers {
		lister, ok := p.(Lister)
		if !ok {
			continue
		}
		attempted++
		wg.Add(1)
		go func() {
			defer wg.Done()
			listed, err := lister.List(ctx)
			if err != nil {
				errs[i] = fmt.Errorf("%s: %w", p.Descriptor().Name, err)
				return
			}
			entries[i] = listed
		}()
	}
	wg.Wait()
	out := ListResult{Attempted: attempted}
	for i, p := range r.providers {
		if errs[i] != nil {
			out.Errors = append(out.Errors, errs[i])
		}
		for j := range entries[i] {
			out.Entries = append(out.Entries, SandboxEntry{Provider: p, Sandbox: entries[i][j]})
		}
	}
	return out
}

// Available lists providers whose backends are configured, in catalogue order.
// Probes run concurrently, so the wait is the slowest probe rather than their sum.
func (r *Registry) Available(ctx context.Context) []Provider {
	ok := make([]bool, len(r.providers))
	var wg sync.WaitGroup
	for i, p := range r.providers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ok[i] = p.Available(ctx) == nil
		}()
	}
	wg.Wait()
	var out []Provider
	for i, p := range r.providers {
		if ok[i] {
			out = append(out, p)
		}
	}
	return out
}

// ValidateCreate rejects flags owned by another provider before delegating to
// the selected provider's own validation. Ownership lives in the catalogue, so
// providers do not need to know one another's flags.
func (r *Registry) ValidateCreate(selected Provider, req *CreateRequest) error {
	if err := r.validateOptionOwnership(selected, req); err != nil {
		return err
	}
	if err := selected.ValidateCreate(req); err != nil {
		return fmt.Errorf("validate %s create request: %w", selected.Descriptor().ID, err)
	}
	return nil
}

func (r *Registry) validateOptionOwnership(selected Provider, req *CreateRequest) error {
	name, foreign := firstForeignOption(selected.CreateFlags(), req.Options)
	if !foreign {
		return nil
	}
	if owner := r.flagOwner(name, selected); owner != "" {
		return fmt.Errorf("--%s only applies to the %s provider", name, owner)
	}
	return fmt.Errorf("--%s is not a %s create flag", name, selected.Descriptor().Name)
}

// ValidateStop rejects flags owned by another provider before delegating the
// stop itself. Stop flag ownership uses the same catalogue rule as creation.
func (r *Registry) ValidateStop(selected Provider, req *StopRequest) error {
	stopper, ok := selected.(Stopper)
	if !ok {
		return fmt.Errorf("%s does not support stopping sandboxes", selected.Descriptor().Name)
	}
	name, foreign := firstForeignOption(stopper.StopFlags(), req.Options)
	if !foreign {
		return nil
	}
	if owner := r.stopFlagOwner(name, selected); owner != "" {
		return fmt.Errorf("--%s only applies to the %s provider", name, owner)
	}
	return fmt.Errorf("--%s is not a %s stop flag", name, selected.Descriptor().Name)
}

func firstForeignOption(specs []OptionFlag, options map[string]string) (string, bool) {
	owned := map[string]bool{}
	for _, spec := range specs {
		owned[spec.Name] = true
	}
	var foreign []string
	for name := range options {
		if !owned[name] {
			foreign = append(foreign, name)
		}
	}
	if len(foreign) == 0 {
		return "", false
	}
	slices.Sort(foreign)
	return foreign[0], true
}

func (r *Registry) flagOwner(name string, selected Provider) string {
	for _, p := range r.providers {
		if p.Descriptor().ID == selected.Descriptor().ID {
			continue
		}
		for _, spec := range p.CreateFlags() {
			if spec.Name == name {
				return p.Descriptor().Name
			}
		}
	}
	return ""
}

func (r *Registry) stopFlagOwner(name string, selected Provider) string {
	for _, p := range r.providers {
		if p.Descriptor().ID == selected.Descriptor().ID {
			continue
		}
		stopper, ok := p.(Stopper)
		if !ok {
			continue
		}
		for _, spec := range stopper.StopFlags() {
			if spec.Name == name {
				return p.Descriptor().Name
			}
		}
	}
	return ""
}

// Require resolves an explicitly requested provider ID and verifies that the
// backend is configured. Several friendly spellings can share one canonical
// ID through Matches.
func (r *Registry) Require(ctx context.Context, id string, aliases map[string]string) (Provider, error) {
	canonical := strings.ToLower(strings.TrimSpace(id))
	if aliases != nil {
		if mapped, ok := aliases[canonical]; ok {
			canonical = mapped
		}
	}
	for _, p := range r.providers {
		if p.Descriptor().ID == canonical {
			if err := p.Available(ctx); err != nil {
				if errors.Is(err, ErrNotConnected) {
					return nil, fmt.Errorf("%s: %w", p.Descriptor().Name, err)
				}
				return nil, fmt.Errorf("%s is unavailable: %w", canonical, err)
			}
			return p, nil
		}
	}
	return nil, fmt.Errorf("unknown provider %q", id)
}

// IDs names the registered providers, for errors and completion.
func (r *Registry) IDs() []string {
	ids := make([]string, 0, len(r.providers))
	for _, p := range r.providers {
		ids = append(ids, p.Descriptor().ID)
	}
	return ids
}
