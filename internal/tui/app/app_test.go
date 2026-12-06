package app

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/tmih06/nightshift/api/client"
	v1 "github.com/tmih06/nightshift/api/v1"
	"github.com/tmih06/nightshift/internal/ghdash/config"
	ghtheme "github.com/tmih06/nightshift/internal/ghdash/tui/theme"
)

// fakePRs stands in for gh-dash: it records what reaches it and can claim
// the keyboard like a focused search bar.
type fakePRs struct {
	capturing    bool
	keys         []string
	mice         []tea.Mouse
	other        int
	views        int
	switchedView []config.ViewType
}

func (f *fakePRs) Init() tea.Cmd { return nil }

func (f *fakePRs) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.KeyPressMsg:
		f.keys = append(f.keys, msg.String())
	case tea.MouseMsg:
		f.mice = append(f.mice, msg.Mouse())
	case tea.WindowSizeMsg:
	default:
		f.other++
	}
	return f, nil
}

func (f *fakePRs) View() tea.View {
	f.views++
	view := tea.NewView("GH-DASH BODY")
	view.Cursor = tea.NewCursor(3, 2)
	return view
}

func (f *fakePRs) Capturing() bool { return f.capturing }

func (f *fakePRs) SwitchView(view config.ViewType) tea.Cmd {
	f.switchedView = append(f.switchedView, view)
	return nil
}

func sized(m Model, w, h int) Model {
	next, _ := m.Update(tea.WindowSizeMsg{Width: w, Height: h})
	return modelOf(next)
}

// fakeAccounts stands in for the Nightshift services: it answers the Pods tab
// with an empty fleet and the Credentials tab with one account, and counts reads.
type fakeAccounts struct {
	fetches, lists int
	// ended receives when a followed thread's stream is cancelled.
	ended chan struct{}
}

func (f *fakeAccounts) Sessions(context.Context) ([]v1.Session, error) {
	f.lists++
	return []v1.Session{{Parent: "lead-7", Workers: 1, Active: 1}}, nil
}

func (f *fakeAccounts) FollowThread(ctx context.Context, parent, _ string, fn func(v1.SessionThread) error) error {
	err := fn(v1.SessionThread{
		Version: v1.ThreadVersion, Parent: parent, Next: "1",
		Participants: []v1.ThreadParticipant{{ID: parent, Role: v1.RoleLead}, {ID: "w1", Role: v1.RoleWorker, State: v1.RunWorking}},
		Entries:      []v1.ThreadEntry{{ID: "w1@1", Thread: "w1", From: parent, To: "w1", Kind: v1.EntryMessage, Text: "fix the parser"}},
	})
	if err != nil {
		return err
	}
	<-ctx.Done()
	select {
	case f.ended <- struct{}{}:
	default:
	}
	return ctx.Err()
}

func (f *fakeAccounts) Accounts(context.Context) (v1.Accounts, error) {
	f.fetches++
	return v1.Accounts{
		Providers: []v1.Provider{{ID: "claude", Name: "Claude Code"}},
		Accounts:  []v1.Account{{Name: "claude-a.json", Provider: "claude", Email: "a@example.com", Active: true, State: v1.AccountOK}},
	}, nil
}
func (*fakeAccounts) StartLogin(context.Context, string, string) (v1.Login, error) {
	return v1.Login{}, nil
}
func (*fakeAccounts) CompleteLogin(context.Context, v1.Login, string) (v1.LoginProgress, error) {
	return v1.LoginProgress{Done: true}, nil
}
func (*fakeAccounts) CancelLogin(context.Context, v1.Login) error      { return nil }
func (*fakeAccounts) SetDisabled(context.Context, string, bool) error  { return nil }
func (*fakeAccounts) RemoveAccount(context.Context, string) error      { return nil }
func (*fakeAccounts) RefreshAccount(context.Context, string) error     { return nil }
func (*fakeAccounts) SetActive(context.Context, string, string) error  { return nil }
func (*fakeAccounts) SetChain(context.Context, string, []string) error { return nil }
func (*fakeAccounts) Publish(context.Context) (string, error)          { return "", nil }
func (*fakeAccounts) RefreshQuotas(context.Context) error              { return nil }
func (*fakeAccounts) SetMapping(context.Context, string, v1.CustomMappingInput) error {
	return nil
}
func (*fakeAccounts) RemoveMapping(context.Context, string) error { return nil }

func (*fakeAccounts) Roles(context.Context) ([]v1.Role, error) {
	return []v1.Role{{Name: "task", Agent: "devin", Model: "swe-2-1", Effort: "max"}}, nil
}
func (*fakeAccounts) SetRoles(_ context.Context, roles []v1.Role) ([]v1.Role, error) {
	return roles, nil
}

func (*fakeAccounts) Fleet(context.Context, ...string) (v1.Fleet, error) { return v1.Fleet{}, nil }
func (*fakeAccounts) PodLogs(context.Context, string, string, int) ([]string, error) {
	return nil, nil
}
func (*fakeAccounts) Claim(context.Context, string) (v1.Claim, error) { return v1.Claim{}, nil }
func (*fakeAccounts) WaitClaim(context.Context, string, time.Duration) (v1.Claim, error) {
	return v1.Claim{}, nil
}
func (*fakeAccounts) DeleteClaim(context.Context, string) error         { return nil }
func (*fakeAccounts) DeleteSandbox(context.Context, string, bool) error { return nil }
func (*fakeAccounts) Checkout(context.Context, v1.CheckoutRequest) (v1.Checkout, error) {
	return v1.Checkout{}, nil
}
func (*fakeAccounts) FollowCheckout(context.Context, string, func(v1.CheckoutEvent) error) error {
	return nil
}
func (*fakeAccounts) Terminals(context.Context, string) ([]v1.Terminal, error) { return nil, nil }
func (*fakeAccounts) OpenTerminal(context.Context, string, v1.TerminalRequest) (v1.Terminal, error) {
	return v1.Terminal{}, nil
}
func (*fakeAccounts) CloseTerminal(context.Context, string, string) error { return nil }
func (*fakeAccounts) Screen(context.Context, client.ScreenRequest) (v1.Screen, error) {
	return v1.Screen{}, nil
}
func (*fakeAccounts) Input(context.Context, string, string, []v1.Key) error { return nil }

func newModel(t *testing.T) (Model, *fakePRs) {
	t.Helper()
	m, f, _ := newModelWithAccounts(t)
	return m, f
}

func newModelWithAccounts(t *testing.T) (Model, *fakePRs, *fakeAccounts) {
	t.Helper()
	f, acc := &fakePRs{}, &fakeAccounts{ended: make(chan struct{}, 1)}
	return sized(New(*ghtheme.DefaultTheme, f, nil, acc), 120, 40), f, acc
}

func key(s string) tea.KeyPressMsg {
	switch s {
	case "tab":
		return tea.KeyPressMsg{Code: tea.KeyTab}
	case "shift+tab":
		return tea.KeyPressMsg{Code: tea.KeyTab, Mod: tea.ModShift}
	}
	return tea.KeyPressMsg{Code: rune(s[0]), Text: s}
}

func press(m Model, keys ...string) Model {
	for _, k := range keys {
		next, _ := m.Update(key(k))
		m = modelOf(next)
	}
	return m
}

func frame(m Model) []string { return strings.Split(ansi.Strip(m.render()), "\n") }

func TestActiveTabRendersOnceWithItsCursor(t *testing.T) {
	m, tab := newModel(t)
	view := press(m, "tab").View()
	if tab.views != 1 || !strings.Contains(view.Content, "GH-DASH BODY") {
		t.Fatalf("view used %d frames from active tab", tab.views)
	}
	if view.Cursor == nil || view.Cursor.X != 3 || view.Cursor.Y != 2+barHeight {
		t.Errorf("cursor = %+v, want active tab's cursor below the tab bar", view.Cursor)
	}
}

func TestTabCyclesTheTabsBothWays(t *testing.T) {
	m, _ := newModel(t)
	steps := []struct {
		key  string
		want Tab
	}{
		{"tab", TabGitHub},
		{"tab", TabAccounts},
		{"tab", TabSessions},
		{"tab", TabRoles},
		{"tab", TabSandboxes},
		{"shift+tab", TabRoles},
		{"shift+tab", TabSessions},
		{"shift+tab", TabAccounts},
		{"shift+tab", TabGitHub},
		{"shift+tab", TabSandboxes},
	}
	for _, s := range steps {
		m = press(m, s.key)
		if m.active != s.want {
			t.Fatalf("%s landed on tab %d, want %d", s.key, m.active, s.want)
		}
	}
}

func TestTheBarIsGhDashsViewSwitcher(t *testing.T) {
	m, _ := newModel(t)
	rows := frame(m)
	if len(rows) != 40 {
		t.Fatalf("frame is %d rows, want 40", len(rows))
	}
	for _, want := range []string{"Pods", "GitHub", "Credentials", "NIGHTSHIFT", "│"} {
		if !strings.Contains(rows[0], want) {
			t.Errorf("bar %q is missing %q", rows[0], want)
		}
	}
	if w := ansi.StringWidth(strings.Split(m.render(), "\n")[0]); w != 120 {
		t.Errorf("bar is %d wide, want 120", w)
	}
	// The active view is bold and the idle one is not.
	bar := strings.Split(m.renderBar(), "GitHub")[0]
	if !strings.Contains(bar, "1;") && !strings.Contains(bar, ";1m") && !strings.Contains(bar, "[1m") {
		t.Errorf("active tab is not bold: %q", bar)
	}
}

func TestClickingATabSwitchesToIt(t *testing.T) {
	m, _ := newModel(t)
	s := tabSpans(m.counts())[TabGitHub]
	next, _ := m.Update(tea.MouseClickMsg{X: s.from + 2, Y: 0, Button: tea.MouseLeft})
	if got := modelOf(next).active; got != TabGitHub {
		t.Errorf("click on the GitHub tab landed on %d", got)
	}
}

func TestThePullRequestTabIsGhDash(t *testing.T) {
	m, f := newModel(t)
	m = press(m, "tab", "j")
	if body := strings.Join(frame(m)[barHeight:], "\n"); !strings.Contains(body, "GH-DASH BODY") {
		t.Errorf("pull request tab body = %q", body)
	}
	if len(f.keys) != 1 || f.keys[0] != "j" {
		t.Errorf("gh-dash got keys %v, want [j]", f.keys)
	}

	// Mouse events reach gh-dash shifted under the bar, so its zones line up.
	next, _ := m.Update(tea.MouseClickMsg{X: 7, Y: 9, Button: tea.MouseLeft})
	m = modelOf(next)
	if len(f.mice) != 1 || f.mice[0].Y != 9-barHeight || f.mice[0].X != 7 {
		t.Errorf("gh-dash got mice %v, want one at (7, %d)", f.mice, 9-barHeight)
	}

	// Releasing a drag over the tab bar still notifies the active tab.
	m.Update(tea.MouseReleaseMsg{X: 7, Y: 0, Button: tea.MouseLeft})
	if len(f.mice) != 2 || f.mice[1].Y != -barHeight {
		t.Errorf("gh-dash did not receive MouseReleaseMsg over tab bar: %v", f.mice)
	}
}

func TestTabStaysInsideAGhDashTextBox(t *testing.T) {
	m, f := newModel(t)
	m = press(m, "tab")
	f.capturing = true
	m = press(m, "tab")
	if m.active != TabGitHub {
		t.Errorf("tab in a focused search bar switched to tab %d", m.active)
	}
	if len(f.keys) != 1 || f.keys[0] != "tab" {
		t.Errorf("gh-dash got keys %v, want the tab", f.keys)
	}
}

func TestSandboxMessagesSkipGhDash(t *testing.T) {
	m, f := newModel(t)
	type unknownMsg struct{}
	next, _ := m.Update(unknownMsg{})
	if f.other != 1 {
		t.Fatalf("an unknown message reached gh-dash %d times, want 1", f.other)
	}
	_ = next
}

func TestWithoutGhDashThePullRequestTabSaysWhy(t *testing.T) {
	m := sized(New(*ghtheme.DefaultTheme, nil, errors.New("not logged in"), &fakeAccounts{}), 100, 30)
	m = press(m, "tab")
	body := strings.Join(frame(m), "\n")
	if !strings.Contains(body, "not logged in") || !strings.Contains(body, "gh auth login") {
		t.Errorf("unavailable tab = %q, want the error and the way out", body)
	}
	if _, cmd := m.Update(key("q")); cmd == nil {
		t.Error("q on the unavailable tab does not quit")
	}
}

// asModel narrows what Update returns back to the root model.
// modelOf is the Model inside what Update returns.
func modelOf(next tea.Model) Model {
	if m, ok := next.(Model); ok {
		return m
	}
	return Model{}
}

func asModel(t *testing.T, m tea.Model) Model {
	t.Helper()
	root, ok := m.(Model)
	if !ok {
		t.Fatalf("Update returned %T, want the root Model", m)
	}
	return root
}

// run executes cmd and feeds what it returns back into m, as the program
// would. A command that blocks, like a poll timer, is dropped after a moment.
func run(t *testing.T, m Model, cmd tea.Cmd) Model {
	t.Helper()
	if cmd == nil {
		return m
	}
	done := make(chan tea.Msg, 1)
	go func() { done <- cmd() }()
	var msg tea.Msg
	select {
	case msg = <-done:
	case <-time.After(80 * time.Millisecond):
		return m
	}
	if batch, ok := msg.(tea.BatchMsg); ok {
		for _, c := range batch {
			m = run(t, m, c)
		}
		return m
	}
	if msg == nil {
		return m
	}
	next, c := m.Update(msg)
	return run(t, asModel(t, next), c)
}

func TestTheAccountsTabReadsTheClusterOnlyOnceOpened(t *testing.T) {
	m, _, acc := newModelWithAccounts(t)
	if acc.fetches != 0 {
		t.Fatalf("fetched %d times before the tab was opened", acc.fetches)
	}
	next, cmd := m.Update(key("tab"))
	m = run(t, asModel(t, next), cmd) // GitHub
	if acc.fetches != 0 {
		t.Fatalf("fetched %d times on the way past", acc.fetches)
	}
	next, cmd = m.Update(key("tab"))
	m = run(t, asModel(t, next), cmd) // Accounts
	if acc.fetches != 1 {
		t.Errorf("opening the Credentials tab fetched %d times, want 1", acc.fetches)
	}
	if body := strings.Join(frame(m)[barHeight:], "\n"); !strings.Contains(body, "a@example.com") {
		t.Errorf("the Credentials tab does not show the account:\n%s", body)
	}
	if !strings.Contains(frame(m)[0], "Credentials (1)") {
		t.Errorf("the tab bar must count the accounts: %q", frame(m)[0])
	}
}

func TestLeavingTheAccountsTabStopsItsPolling(t *testing.T) {
	m, _, acc := newModelWithAccounts(t)
	m = run(t, m, func() tea.Msg { return nil })
	m = press(m, "tab")
	next, cmd := m.Update(key("tab")) // Accounts
	m = run(t, asModel(t, next), cmd)
	before := acc.fetches
	next, cmd = m.Update(key("shift+tab")) // GitHub
	m = run(t, asModel(t, next), cmd)
	if m.active != TabGitHub {
		t.Fatalf("active = %d", m.active)
	}
	if got := m.accounts.Capturing(); got {
		t.Error("a hidden tab must not hold the keyboard")
	}
	if acc.fetches != before {
		t.Errorf("leaving the tab read the cluster %d more times", acc.fetches-before)
	}
}

func TestTabBelongsToTheAccountsDialogWhileItIsOpen(t *testing.T) {
	m, _, _ := newModelWithAccounts(t)
	m = press(m, "tab")
	next, cmd := m.Update(key("tab")) // Accounts
	m = run(t, asModel(t, next), cmd)
	m = press(m, "a") // the sign-in dialog opens
	if !m.capturing() {
		t.Fatal("the dialog must hold the keyboard")
	}
	m = press(m, "tab")
	if m.active != TabAccounts {
		t.Errorf("tab left the Credentials tab while its dialog was open (active = %d)", m.active)
	}
}

func TestTheSessionsTabShowsAThreadOnceOpened(t *testing.T) {
	m, _, svc := newModelWithAccounts(t)
	if svc.lists != 0 {
		t.Fatalf("listed sessions %d times before the tab was opened", svc.lists)
	}
	m = press(m, "shift+tab")               // Roles
	next, cmd := m.Update(key("shift+tab")) // Sessions
	m = run(t, asModel(t, next), cmd)
	if m.active != TabSessions || svc.lists != 1 {
		t.Fatalf("active = %d after %d listings", m.active, svc.lists)
	}
	body := strings.Join(frame(m)[barHeight:], "\n")
	for _, want := range []string{"lead-7", "w1", "LEAD  to w1", "fix the parser"} {
		if !strings.Contains(body, want) {
			t.Errorf("the Sessions tab does not show %q:\n%s", want, body)
		}
	}
	next, cmd = m.Update(key("tab")) // Roles, which ends the stream
	if got := run(t, asModel(t, next), cmd); got.active != TabRoles {
		t.Errorf("tab left the Sessions tab for %d", got.active)
	}
	select {
	case <-svc.ended:
	case <-time.After(5 * time.Second):
		t.Error("the stream stayed open behind another tab")
	}
}

func TestTheRolesTabShowsTheMappingOnceOpened(t *testing.T) {
	m, _ := newModel(t)
	next, cmd := m.Update(key("shift+tab")) // Roles
	m = run(t, asModel(t, next), cmd)
	if m.active != TabRoles {
		t.Fatalf("active = %d, want the Roles tab", m.active)
	}
	body := strings.Join(frame(m)[barHeight:], "\n")
	for _, want := range []string{"task", "devin", "swe-2-1", "max", "a add"} {
		if !strings.Contains(body, want) {
			t.Errorf("the Roles tab does not show %q:\n%s", want, body)
		}
	}
	// Its dialog holds the keyboard, so tab walks the form, not the tab bar.
	m = press(m, "a")
	if m = press(m, "tab"); m.active != TabRoles {
		t.Errorf("tab left the Roles tab while its dialog was open (active = %d)", m.active)
	}
}
