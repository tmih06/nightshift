package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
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
func registerProviderFlags(fs *flag.FlagSet, specs []provider.OptionFlag) (map[string]*providerFlagValue, error) {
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
	if requested == "" {
		return pickAvailableSandboxProvider(ctx, registry)
	}
	selected, err := registry.Require(ctx, requested, sandboxProviderAliases())
	if err == nil {
		return selected, false, nil
	}
	if strings.HasPrefix(err.Error(), "unknown provider") {
		return nil, false, fmt.Errorf("%w (want one of: %s)", err, strings.Join(registry.IDs(), ", "))
	}
	if errors.Is(err, provider.ErrNotConnected) {
		// Require already formatted the provider-facing guidance. Preserve that
		// one concise line instead of prefixing it with resolver plumbing.
		return nil, false, fmt.Errorf("%w", err)
	}
	return nil, false, fmt.Errorf("resolve provider %q: %w", requested, err)
}

func pickAvailableSandboxProvider(ctx context.Context, registry *provider.Registry) (provider.Provider, bool, error) {
	available := registry.Available(ctx)
	if len(available) == 0 {
		return nil, false, errors.New("no healthy sandbox providers; connect a provider or start the local services")
	}
	choice, cancelled, err := pickProvider(available)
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

// lifecycleProviders resolves an optional provider filter without probing
// health. Listing is itself the health probe: a backend that cannot list is
// reported beside the providers that still answer.
func lifecycleProviders(registry *provider.Registry, requested string) ([]provider.Provider, error) {
	if requested == "" {
		return registry.Catalogue(), nil
	}
	canonical := strings.ToLower(strings.TrimSpace(requested))
	if id, ok := sandboxProviderAliases()[canonical]; ok {
		canonical = id
	}
	selected, ok := registry.Lookup(canonical)
	if !ok {
		return nil, fmt.Errorf("unknown provider %q (want one of: %s)", requested, strings.Join(registry.IDs(), ", "))
	}
	return []provider.Provider{selected}, nil
}

func listProviderSandboxes(ctx context.Context, registry *provider.Registry, requested string) (provider.ListResult, error) {
	providers, err := lifecycleProviders(registry, requested)
	if err != nil {
		return provider.ListResult{}, err
	}
	result := provider.NewRegistry(providers...).ListSandboxes(ctx)
	if requested == "" {
		before := len(result.Errors)
		result.Errors = actionableListErrors(result.Errors)
		result.Attempted -= before - len(result.Errors)
	}
	return result, nil
}

// actionableListErrors hides providers that were never connected when the
// user asked for the merged catalogue. An optional provider must not spam gh
// onboarding text into Local commands; explicitly selecting it keeps the
// short connection guidance.
func actionableListErrors(errs []error) []error {
	actionable := make([]error, 0, len(errs))
	for _, err := range errs {
		if !errors.Is(err, provider.ErrNotConnected) {
			actionable = append(actionable, err)
		}
	}
	return actionable
}

func providerListFailure(result provider.ListResult) error {
	if result.Attempted == 0 {
		return errors.New("the selected providers do not support listing sandboxes")
	}
	if len(result.Errors) == result.Attempted {
		return errors.Join(result.Errors...)
	}
	return nil
}

func matchingSandboxEntries(entries []provider.SandboxEntry, name string) []provider.SandboxEntry {
	var matches []provider.SandboxEntry
	for i := range entries {
		if entries[i].Sandbox.MatchesName(name) {
			matches = append(matches, entries[i])
		}
	}
	return matches
}

// selectSandboxEntry resolves name across the provider catalogue, or asks
// with the generic arrow-key picker when name is empty. A nil entry with no
// cancellation means there is simply nothing to select.
func selectSandboxEntry(ctx context.Context, registry *provider.Registry, requestedProvider, name, title string) (*provider.SandboxEntry, bool, error) {
	result, err := listProviderSandboxes(ctx, registry, requestedProvider)
	if err != nil {
		return nil, false, err
	}
	if err := providerListFailure(result); err != nil {
		return nil, false, err
	}
	if name != "" {
		entry, err := sandboxEntryByName(result, name)
		return entry, false, err
	}
	if len(result.Errors) > 0 {
		if err := printListWarnings(result.Errors); err != nil {
			return nil, false, err
		}
	}
	if len(result.Entries) == 0 {
		return nil, false, nil
	}
	rows := make([]pickerRow, 0, len(result.Entries))
	for i := range result.Entries {
		rows = append(rows, pickerRow{name: result.Entries[i].Sandbox.Name, detail: sandboxEntryDetail(&result.Entries[i])})
	}
	chosen, cancelled, err := pickRows(title, rows, isTerminal(os.Stdin))
	if err != nil || cancelled || chosen < 0 {
		return nil, cancelled, err
	}
	return &result.Entries[chosen], false, nil
}

func sandboxEntryByName(result provider.ListResult, name string) (*provider.SandboxEntry, error) {
	matches := matchingSandboxEntries(result.Entries, name)
	switch len(matches) {
	case 1:
		return &matches[0], nil
	case 0:
		if len(result.Errors) > 0 {
			return nil, fmt.Errorf("unknown sandbox %q; some providers failed to list: %w", name, errors.Join(result.Errors...))
		}
		return nil, fmt.Errorf("unknown sandbox %q (try: nightshift sbx ls)", name)
	default:
		return nil, fmt.Errorf("sandbox %q exists on more than one provider; pass --provider", name)
	}
}

func sandboxEntryDetail(entry *provider.SandboxEntry) string {
	parts := []string{entry.Provider.Descriptor().Name}
	for _, part := range []string{entry.Sandbox.Template, entry.Sandbox.Phase, entry.Sandbox.Target} {
		if part != "" {
			parts = append(parts, part)
		}
	}
	return strings.Join(parts, " · ")
}

func closeSandboxProviders(registry *provider.Registry) {
	for _, p := range registry.Catalogue() {
		if closer, ok := p.(interface{ Close() }); ok {
			closer.Close()
		}
	}
}

// sandboxSelectionEndMessage gives cancellation precedence over emptiness:
// a dismissed picker has no selected entry, but it is not an empty catalogue.
func sandboxSelectionEndMessage(entry *provider.SandboxEntry, cancelled bool) (message string, done bool) {
	if cancelled {
		return "cancelled\n", true
	}
	if entry == nil {
		return "no sandboxes\n", true
	}
	return "", false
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
// create, attach, then either clean up or print the universal way back.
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

// attachProviderSandbox reattaches to an existing sandbox through the provider
// that listed it. Reattach never destroys anything, so cleanup is nil.
func attachProviderSandbox(ctx context.Context, entry *provider.SandboxEntry) error {
	session := &provider.Session{
		Name:         entry.Sandbox.Name,
		ReattachHint: entry.Sandbox.ReattachHint,
		StopHint:     entry.Sandbox.StopHint,
	}
	outcome, attachErr := entry.Provider.Attach(ctx, session)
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
