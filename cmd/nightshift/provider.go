package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"strconv"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/tmih06/nightshift/internal/sandbox/provider"
	"github.com/tmih06/nightshift/internal/sandbox/provider/githubcodespaces"
)

// sandboxProviderAliases are the spellings `sbx new --provider` accepts.
// Canonical IDs stay small and stable; friendly aliases can grow without
// touching provider implementations.
func sandboxProviderAliases() map[string]string {
	return map[string]string{
		"github":     githubcodespaces.ProviderID,
		"codespace":  githubcodespaces.ProviderID,
		"codespaces": githubcodespaces.ProviderID,
	}
}

// newSandboxProviderRegistry is the terminal's provider catalogue. Adding a
// provider is one implementation under internal/sandbox/provider plus one
// entry here; the selection, validation, create, attach, and cleanup flow is
// already generic.
func newSandboxProviderRegistry(w *workerOptions) *provider.Registry {
	return provider.NewRegistry(
		newLocalSandboxProvider(w),
		githubcodespaces.New(),
	)
}

// providerFlagValue adapts a provider's declarative flag to flag.Value. The
// stored form is always a string; Bool only changes whether the flag may be
// used without `=true`.
type providerFlagValue struct {
	value string
	bool  bool
}

func (v *providerFlagValue) String() string { return v.value }

func (v *providerFlagValue) Set(text string) error {
	if !v.bool {
		v.value = text
		return nil
	}
	parsed, err := strconv.ParseBool(text)
	if err != nil {
		return fmt.Errorf("parse boolean provider flag: %w", err)
	}
	v.value = strconv.FormatBool(parsed)
	return nil
}

func (v *providerFlagValue) IsBoolFlag() bool { return v.bool }

// registerProviderFlags binds every provider's declared flags. Duplicates are
// a catalogue error: silently merging them would make one flag mean two
// different things.
func registerProviderFlags(fs *flag.FlagSet, specs []provider.CreateFlag) (map[string]*providerFlagValue, error) {
	values := map[string]*providerFlagValue{}
	for _, spec := range specs {
		if _, exists := values[spec.Name]; exists {
			return nil, fmt.Errorf("provider catalog registers --%s twice", spec.Name)
		}
		value := &providerFlagValue{value: spec.Default, bool: spec.Bool}
		fs.Var(value, spec.Name, spec.Usage)
		values[spec.Name] = value
	}
	return values, nil
}

// suppliedOptions reads only flags the user changed. Defaults stay absent so
// provider validation can tell "not supplied" apart from an explicit value.
func suppliedOptions(fs *flag.FlagSet, values map[string]*providerFlagValue) map[string]string {
	out := map[string]string{}
	fs.Visit(func(f *flag.Flag) {
		if value, ok := values[f.Name]; ok {
			out[f.Name] = value.value
		}
	})
	return out
}

// selectSandboxProvider resolves --provider, or asks even when Local is the
// only choice: the provider is now an explicit part of sandbox creation.
func selectSandboxProvider(ctx context.Context, requested string, registry *provider.Registry) (provider.Provider, bool, error) {
	if requested != "" {
		selected, err := registry.Require(ctx, requested, sandboxProviderAliases())
		if err != nil {
			if strings.HasPrefix(err.Error(), "unknown provider") {
				return nil, false, fmt.Errorf("%w (want one of: %s)", err, strings.Join(registry.IDs(), ", "))
			}
			return nil, false, fmt.Errorf("resolve provider %q: %w", requested, err)
		}
		return selected, false, nil
	}
	choice, cancelled, err := pickProvider(registry.Available(ctx))
	if err != nil || cancelled || choice == nil {
		return nil, cancelled, err
	}
	return choice, false, nil
}

// providerPickerModel is an arrow-key list of sandbox providers.
type providerPickerModel struct {
	items     []provider.Provider
	cursor    int
	chosen    provider.Provider
	cancelled bool
}

func (m *providerPickerModel) Init() tea.Cmd { return nil }

func (m *providerPickerModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	key, ok := msg.(tea.KeyPressMsg)
	if !ok {
		return m, nil
	}
	switch key.String() {
	case "up", "k":
		if m.cursor > 0 {
			m.cursor--
		}
	case keyDown, "j":
		if m.cursor+1 < len(m.items) {
			m.cursor++
		}
	case keyEnter:
		if len(m.items) > 0 {
			m.chosen = m.items[m.cursor]
		}
		return m, tea.Quit
	case keyEscape, keyCtrlC, "q":
		m.cancelled = true
		return m, tea.Quit
	}
	return m, nil
}

func (m *providerPickerModel) View() tea.View {
	var b strings.Builder
	b.WriteString(bold("Create a sandbox where?") + "\n\n")
	for i, item := range m.items {
		descriptor := item.Descriptor()
		marker, name := "  ", descriptor.Name
		if i == m.cursor {
			marker = "› "
			name = bold(name)
		}
		b.WriteString(marker + green("✓") + " " + name + "  " + dim(descriptor.Detail) + "\n")
	}
	b.WriteString("\n" + dim("↑/↓ move · enter select · esc cancel") + "\n")
	return tea.NewView(b.String())
}

func pickProvider(items []provider.Provider) (choice provider.Provider, cancelled bool, err error) {
	m := &providerPickerModel{items: items}
	final, err := newCLIProgram(m).Run()
	if err != nil {
		return nil, false, fmt.Errorf("pick a provider: %w", err)
	}
	picked, ok := final.(*providerPickerModel)
	if !ok {
		return nil, false, errors.New("pick a provider: unexpected model")
	}
	return picked.chosen, picked.cancelled, nil
}

// createRequest converts the parsed CLI flags into the provider-neutral
// request. Provider-specific values stay in Options, so adding another
// provider does not change this type.
func (so *shellArgs) createRequest() *provider.CreateRequest {
	options := make(map[string]string, len(so.options))
	for name, value := range so.options {
		options[name] = value
	}
	return &provider.CreateRequest{
		Repository:    so.repo,
		Branch:        so.branch,
		Keep:          so.keep,
		DestroyOnExit: so.destroyOnExit,
		Options:       options,
	}
}

// runProviderSandbox is the generic lifecycle every provider shares: validate,
// create, attach, then either clean up or print the provider-native way back.
func runProviderSandbox(ctx context.Context, registry *provider.Registry, selected provider.Provider, req *provider.CreateRequest) error {
	if err := registry.ValidateCreate(selected, req); err != nil {
		return fmt.Errorf("validate the create request: %w", err)
	}
	session, err := selected.Create(ctx, req)
	if err != nil {
		return fmt.Errorf("create the sandbox: %w", err)
	}
	outcome, attachErr := selected.Attach(ctx, session)
	return finishProviderSession(ctx, session, outcome, attachErr)
}

// finishProviderSession ends a created sandbox when cleanup is set, and joins
// its error with the attach error. Without cleanup the sandbox keeps running;
// the provider's own hints say how to reattach and stop it.
func finishProviderSession(ctx context.Context, session *provider.Session, outcome provider.AttachOutcome, attachErr error) error {
	// Detaching always preserves: it is the user saying "leave it running",
	// even under --destroy-on-exit.
	if outcome.Detached && attachErr == nil {
		return sayf("detached from %s — it keeps running.\n  SSH back: %s\n  Stop:     %s\n",
			bold(session.Name), bold(session.ReattachHint), bold(session.StopHint))
	}
	if session.Cleanup != nil {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		if err := session.Cleanup(ctx); err != nil {
			return errors.Join(attachErr, fmt.Errorf("end the sandbox: %w", err))
		}
		if attachErr != nil {
			return attachErr
		}
		return sayf("✓ destroyed %s\n", bold(session.Name))
	}
	if attachErr != nil {
		return attachErr
	}
	if outcome.Ended {
		return sayf("shell ended; %s keeps running.\n  SSH back: %s\n  Stop:     %s\n",
			bold(session.Name), bold(session.ReattachHint), bold(session.StopHint))
	}
	return nil
}
