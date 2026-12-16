// Package provider is the small contract every sandbox provider implements.
// The terminal owns selection and final reporting; a provider owns capability
// detection, provider-specific request validation, sandbox creation, and the
// attach mechanism. Adding a provider means adding one implementation and
// registering it with the terminal.
package provider

import (
	"context"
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

// Session is a created sandbox handle. Cleanup destroys it when the user
// asked for destruction on exit; it is nil when the sandbox stays running.
// The hints are provider-native commands shown after detach or shell exit.
type Session struct {
	Name         string
	Cleanup      func(context.Context) error
	ReattachHint string
	StopHint     string
}

// AttachOutcome is how an interactive attach ended. External SSH clients do
// not always distinguish a detach from a shell exit; they report Ended for
// every clean exit.
type AttachOutcome struct {
	Detached bool
	Ended    bool
}

// CreateFlag is one provider-specific command-line flag. Bool flags accept
// both `--name` and `--name=true`; every other value is passed to the
// provider as a string so the provider owns its validation. Default is shown
// in help but deliberately not supplied in CreateRequest.Options: an absent
// option means the provider applies its own default.
type CreateFlag struct {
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
	CreateFlags() []CreateFlag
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

// Catalogue is every registered provider, whether currently configured or not.
func (r *Registry) Catalogue() []Provider {
	return append([]Provider(nil), r.providers...)
}

// CreateFlags is the catalogue's provider-specific flags in provider order.
// The terminal rejects duplicate registrations when it binds them.
func (r *Registry) CreateFlags() []CreateFlag {
	var out []CreateFlag
	for _, p := range r.providers {
		out = append(out, p.CreateFlags()...)
	}
	return out
}

// Available lists providers whose backends are configured, in catalogue order.
// Probes run concurrently so one slow external account cannot delay the rest.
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
	name, foreign := firstForeignOption(selected, req)
	if !foreign {
		return nil
	}
	if owner := r.flagOwner(name, selected); owner != "" {
		return fmt.Errorf("--%s only applies to the %s provider", name, owner)
	}
	return fmt.Errorf("--%s is not a %s create flag", name, selected.Descriptor().Name)
}

func firstForeignOption(selected Provider, req *CreateRequest) (string, bool) {
	owned := map[string]bool{}
	for _, spec := range selected.CreateFlags() {
		owned[spec.Name] = true
	}
	var foreign []string
	for name := range req.Options {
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
