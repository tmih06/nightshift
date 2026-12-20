package rolesview

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"

	v1 "github.com/tmih06/nightshift/api/v1"
	ghtheme "github.com/tmih06/nightshift/internal/ghdash/tui/theme"
)

// fakeAPI keeps the mapping it is set to, as the services do, and says what
// it was asked.
type fakeAPI struct {
	mu    sync.Mutex
	roles []v1.Role
	sets  [][]v1.Role
	err   error // SetRoles fails with it when set
}

func (f *fakeAPI) Roles(context.Context) ([]v1.Role, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]v1.Role(nil), f.roles...), nil
}

func (f *fakeAPI) SetRoles(_ context.Context, roles []v1.Role) ([]v1.Role, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return nil, f.err
	}
	f.roles = append([]v1.Role(nil), roles...)
	f.sets = append(f.sets, f.roles)
	return f.roles, nil
}

func newTab(t *testing.T, roles ...v1.Role) (Model, *fakeAPI) {
	t.Helper()
	api := &fakeAPI{roles: roles}
	m, cmd := New(*ghtheme.DefaultTheme, api).SetShown(true)
	m, _ = m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	return settle(t, m, cmd), api
}

// settle runs cmd and feeds its answer back, as the program would.
func settle(t *testing.T, m Model, cmd tea.Cmd) Model {
	t.Helper()
	for cmd != nil {
		done := make(chan tea.Msg, 1)
		go func() { done <- cmd() }()
		var msg tea.Msg
		select {
		case msg = <-done:
		case <-time.After(100 * time.Millisecond):
			return m // the notice's timer
		}
		if msg == nil {
			return m
		}
		m, cmd = m.Update(msg)
	}
	return m
}

func press(t *testing.T, m Model, keys ...string) Model {
	t.Helper()
	for _, k := range keys {
		var msg tea.KeyPressMsg
		switch k {
		case "enter":
			msg = tea.KeyPressMsg{Code: tea.KeyEnter}
		case "tab":
			msg = tea.KeyPressMsg{Code: tea.KeyTab}
		case "esc":
			msg = tea.KeyPressMsg{Code: tea.KeyEscape}
		default:
			r, _ := utf8.DecodeRuneInString(k)
			msg = tea.KeyPressMsg{Code: r, Text: k}
		}
		var cmd tea.Cmd
		m, cmd = m.Update(msg)
		m = settle(t, m, cmd)
	}
	return m
}

func typeText(t *testing.T, m Model, text string) Model {
	t.Helper()
	for _, r := range text {
		m = press(t, m, string(r))
	}
	return m
}

func taskRole() v1.Role {
	return v1.Role{Name: "task", Agent: "devin", Model: "swe-2-1", Effort: "max", Note: "a coding task"}
}

func reviewRole() v1.Role {
	return v1.Role{Name: "review", Agent: "devin", Model: "swe-2-1", Effort: "high"}
}

func TestTheMappingIsReadWhenTheTabIsFirstShown(t *testing.T) {
	m, _ := newTab(t, taskRole(), reviewRole())
	out := m.View()
	for _, want := range []string{"ROLE", "task", "review", "swe-2-1", "max", "high", "a coding task", "gets devin on swe-2-1-max", "So does a spawn that names no role"} {
		if !strings.Contains(out, want) {
			t.Errorf("the tab does not show %q:\n%s", want, out)
		}
	}
	if m.Count() != 2 {
		t.Errorf("Count = %d, want 2", m.Count())
	}
}

func TestARoleIsAddedFromTheForm(t *testing.T) {
	m, api := newTab(t, taskRole())
	m = press(t, m, "a")
	if !m.Capturing() {
		t.Fatal("the form does not hold the keyboard")
	}
	m = typeText(t, m, "Review")
	m = press(t, m, "enter")
	m = typeText(t, m, "devin")
	m = press(t, m, "enter")
	m = typeText(t, m, "swe-2-1")
	m = press(t, m, "enter")
	m = typeText(t, m, "high")
	m = press(t, m, "enter", "enter")
	if m.Capturing() {
		t.Fatalf("the form stayed open:\n%s", m.View())
	}
	if len(api.sets) != 1 || len(api.sets[0]) != 2 || api.sets[0][1].Name != "review" || api.sets[0][1].ModelID() != "swe-2-1-high" {
		t.Fatalf("saved %+v, want task then review on swe-2-1-high", api.sets)
	}
	if m.cursor != 1 || !strings.Contains(m.View(), "Added the review role") {
		t.Errorf("cursor = %d; view:\n%s", m.cursor, m.View())
	}
}

func TestARoleIsEditedInPlace(t *testing.T) {
	m, api := newTab(t, taskRole(), reviewRole())
	m = press(t, m, "j", "e")
	// Replace the effort: focus it, clear it, type a new one.
	m = m.focusField(fieldEffort)
	m.form.inputs[fieldEffort].SetValue("")
	m = typeText(t, m, "max")
	m = press(t, m, "enter", "enter")
	if len(api.sets) != 1 || api.sets[0][1].Name != "review" || api.sets[0][1].Effort != "max" || api.sets[0][0] != taskRole() {
		t.Fatalf("saved %+v, want review's effort changed and task left alone", api.sets)
	}
}

func TestTheServicesReasonShowsInTheDialog(t *testing.T) {
	m, api := newTab(t, taskRole())
	api.err = errors.New("role \"x\" runs on \"pi\", which cannot host a worker")
	m = press(t, m, "a")
	m = typeText(t, m, "x")
	m = press(t, m, "enter")
	m = typeText(t, m, "pi")
	m = press(t, m, "enter")
	m = typeText(t, m, "m")
	m = press(t, m, "enter", "enter", "enter")
	if !m.Capturing() || !strings.Contains(m.View(), "cannot host a worker") {
		t.Errorf("the service's reason is not in the open dialog:\n%s", m.View())
	}
}

func TestADialogNeedsANameAnAgentAndAModel(t *testing.T) {
	m, api := newTab(t, taskRole())
	m = press(t, m, "a", "enter", "enter", "enter", "enter", "enter")
	if len(api.sets) != 0 || !strings.Contains(m.View(), "needs a name, an agent, and a model") {
		t.Errorf("an empty form was sent or not refused:\n%s", m.View())
	}
}

func TestARoleIsRemovedOnlyOnYes(t *testing.T) {
	m, api := newTab(t, taskRole(), reviewRole())
	m = press(t, m, "x", "n")
	if len(api.sets) != 0 {
		t.Fatal("a role was removed without y")
	}
	press(t, m, "x", "y")
	if len(api.sets) != 1 || len(api.sets[0]) != 1 || api.sets[0][0].Name != "review" {
		t.Errorf("saved %+v, want only review left", api.sets)
	}
}

func TestTheSelectedRoleBecomesTheDefault(t *testing.T) {
	m, api := newTab(t, taskRole(), reviewRole())
	m = press(t, m, "j", "d")
	if len(api.sets) != 1 || api.sets[0][0].Name != "review" || api.sets[0][1].Name != "task" {
		t.Errorf("saved %+v, want review first", api.sets)
	}
	if m.cursor != 0 {
		t.Errorf("cursor = %d, want it on the role it moved to the top", m.cursor)
	}
}

// A read that was asked before a save and answers after it must not bring
// the old mapping back.
func TestAnOlderAnswerChangesNothing(t *testing.T) {
	m, _ := newTab(t, taskRole())
	m, _ = m.Update(answerMsg{n: m.applied + 5, roles: []v1.Role{reviewRole()}})
	m, _ = m.Update(answerMsg{n: 1, roles: []v1.Role{taskRole()}})
	if m.Count() != 1 || m.roles[0].Name != "review" {
		t.Errorf("roles = %+v, want the newer answer kept", m.roles)
	}
}

// A background read must not close a dialog the user is typing in.
func TestAReadDoesNotCloseTheDialog(t *testing.T) {
	m, _ := newTab(t, taskRole())
	m = press(t, m, "a")
	m, _ = m.Update(answerMsg{n: m.asked + 1, roles: []v1.Role{taskRole()}})
	if !m.Capturing() {
		t.Error("a read closed the form")
	}
}

func TestAnUnreadableMappingIsSaid(t *testing.T) {
	m, _ := newTab(t)
	m, _ = m.Update(answerMsg{n: m.asked + 1, err: errors.New("no route to the services")})
	if !strings.Contains(m.View(), "no route to the services") {
		t.Errorf("the failure is not on the screen:\n%s", m.View())
	}
}

func TestNothingIsReadUntilTheTabIsShown(t *testing.T) {
	api := &fakeAPI{roles: []v1.Role{taskRole()}}
	m := New(*ghtheme.DefaultTheme, api)
	if _, cmd := m.SetShown(false); cmd != nil {
		t.Error("hiding a hidden tab read the mapping")
	}
	if m.Capturing() || m.Count() != 0 {
		t.Error("a new tab holds state")
	}
}

// A style around a whole row ends at its first reset, so each part of the
// selected row carries the highlight's background itself.
func TestTheSelectedRowIsHighlightedToTheEnd(t *testing.T) {
	m, _ := newTab(t, taskRole(), reviewRole())
	var row string
	for _, line := range strings.Split(m.View(), "\n") {
		if strings.Contains(line, "a coding task") {
			row = line
		}
	}
	if row == "" {
		t.Fatalf("the selected row is not drawn:\n%s", m.View())
	}
	for _, part := range strings.Split(row, "\x1b[m") {
		if part != "" && !strings.Contains(part, "48;") {
			t.Errorf("part %q of the selected row has no background", part)
		}
	}
}

// The service's reason ends with the agents that would work, so a dialog that
// cuts it short hides the one thing the user needs to fix the role.
func TestALongReasonShowsInFullInTheDialog(t *testing.T) {
	m, api := newTab(t, taskRole())
	m, _ = m.Update(tea.WindowSizeMsg{Width: 80, Height: 30})
	api.err = errors.New("Invalid request: role \"bad\" runs on \"pi\", which cannot host a worker; the agents that can host one are devin, and devin alone (400 invalid)")
	m = press(t, m, "a")
	m = typeText(t, m, "bad")
	m = press(t, m, "enter")
	m = typeText(t, m, "pi")
	m = press(t, m, "enter")
	m = typeText(t, m, "m")
	m = press(t, m, "enter", "enter", "enter")
	view := m.View()
	for _, want := range []string{"cannot host", "a worker;", "devin", "invalid)"} {
		if !strings.Contains(view, want) {
			t.Errorf("the dialog lost %q from the service's reason:\n%s", want, view)
		}
	}
}
