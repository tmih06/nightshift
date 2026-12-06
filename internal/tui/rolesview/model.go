// Package rolesview is the Roles tab: the user's own mapping from the roles a
// lead names to the agent, model, and effort that run them. It reaches the
// services only through the API, and a change it saves applies to the next
// spawn, with nothing restarted.
package rolesview

import (
	"context"
	"slices"
	"strings"
	"time"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"

	v1 "github.com/tmih06/nightshift/api/v1"
	ghtheme "github.com/tmih06/nightshift/internal/ghdash/tui/theme"
	"github.com/tmih06/nightshift/internal/tui/dialog"
)

// API is what the Roles tab asks of the Nightshift services. *client.Client
// satisfies it, and a test can stand in for it.
type API interface {
	Roles(ctx context.Context) ([]v1.Role, error)
	SetRoles(ctx context.Context, roles []v1.Role) ([]v1.Role, error)
}

const (
	requestWindow = 30 * time.Second
	noticeFor     = 6 * time.Second

	keyEsc   = "esc"
	keyEnter = "enter"
)

// The form's fields, in the order tab walks them.
const (
	fieldName = iota
	fieldAgent
	fieldModel
	fieldEffort
	fieldNote
	formFields
)

// form is the add-or-edit dialog. editing is the role being changed, or ""
// when a new one is being added.
type form struct {
	inputs  [formFields]textinput.Model
	focus   int
	editing string
	busy    bool
	err     string
}

// Model is the Roles tab.
type Model struct {
	svc   API
	theme ghtheme.Theme

	width, height int

	// shown is zero (hidden) until the tab is the active one, so a session
	// that never opens it never reads the mapping.
	shown bool

	roles  []v1.Role
	loaded bool
	err    string // why the mapping could not be read
	cursor int

	// asked numbers every request sent; applied is the newest answer taken.
	// An answer older than applied changes nothing, so a slow read cannot
	// undo a save that came after it.
	asked, applied int

	form    *form
	confirm bool // asking whether to remove the selected role

	notice    string
	noticeBad bool
	noticeSeq int
}

// New returns the tab over svc.
func New(theme ghtheme.Theme, svc API) Model {
	return Model{svc: svc, theme: theme}
}

// Count is the number of roles, for the tab label.
func (m Model) Count() int { return len(m.roles) }

// Capturing is whether the tab holds the keyboard, so tab belongs to it.
func (m Model) Capturing() bool { return m.form != nil || m.confirm }

type (
	answerMsg struct {
		n     int
		roles []v1.Role
		err   error
		saved string // the name of the role a save was about, or ""
		what  string // what the save did, for the notice
	}
	noteMsg struct{ seq int }
)

// Owns says whether msg is one this tab answers; the root model routes it
// here and nowhere else.
func Owns(msg tea.Msg) bool {
	switch msg.(type) {
	case answerMsg, noteMsg:
		return true
	}
	return false
}

// Init does nothing: the tab reads when it is first shown.
func (m Model) Init() tea.Cmd { return nil }

// SetShown shows or hides the tab. Showing it reads the mapping again, so it
// is never older than the last visit.
func (m Model) SetShown(shown bool) (Model, tea.Cmd) {
	if m.shown == shown {
		return m, nil
	}
	m.shown = shown
	if !shown {
		return m, nil
	}
	return m.read()
}

func (m Model) read() (Model, tea.Cmd) {
	m.asked++
	n, svc := m.asked, m.svc
	return m, func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), requestWindow)
		defer cancel()
		roles, err := svc.Roles(ctx)
		return answerMsg{n: n, roles: roles, err: err}
	}
}

// save sends the whole mapping, which replaces the one in the cluster.
func (m Model) save(roles []v1.Role, name, what string) (Model, tea.Cmd) {
	m.asked++
	n, svc := m.asked, m.svc
	roles = slices.Clone(roles)
	return m, func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), requestWindow)
		defer cancel()
		kept, err := svc.SetRoles(ctx, roles)
		return answerMsg{n: n, roles: kept, err: err, saved: name, what: what}
	}
}

func (m *Model) say(text string, bad bool) tea.Cmd {
	m.noticeSeq++
	seq := m.noticeSeq
	m.notice, m.noticeBad = text, bad
	return tea.Tick(noticeFor, func(time.Time) tea.Msg { return noteMsg{seq: seq} })
}

// Update handles one message.
func (m Model) Update(msg tea.Msg) (Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		return m, nil
	case tea.KeyPressMsg:
		return m.key(msg)
	case tea.PasteMsg:
		if m.form != nil && !m.form.busy {
			var cmd tea.Cmd
			m.form.inputs[m.form.focus], cmd = m.form.inputs[m.form.focus].Update(msg)
			return m, cmd
		}
		return m, nil
	case answerMsg:
		return m.answer(msg)
	case noteMsg:
		if msg.seq == m.noticeSeq {
			m.notice = ""
		}
		return m, nil
	}
	return m, nil
}

func (m Model) answer(msg answerMsg) (Model, tea.Cmd) {
	if msg.n < m.applied {
		return m, nil // an older answer than one already taken
	}
	if msg.err != nil {
		if msg.saved == "" {
			m.err = msg.err.Error() // a read: the screen says why it is empty
			return m, nil
		}
		if m.form != nil { // the service's reason, in the dialog it came from
			m.form.busy, m.form.err = false, msg.err.Error()
			return m, nil
		}
		cmd := m.say("Could not save: "+msg.err.Error(), true)
		return m, cmd
	}
	m.applied, m.err, m.loaded = msg.n, "", true
	m.roles = msg.roles
	if msg.saved != "" { // a save is done; a background read must not close a dialog
		m.form, m.confirm = nil, false
	}
	if i := slices.IndexFunc(m.roles, func(r v1.Role) bool { return r.Name == msg.saved }); i >= 0 {
		m.cursor = i
	}
	m.cursor = max(0, min(m.cursor, len(m.roles)-1))
	if msg.what == "" {
		return m, nil
	}
	cmd := m.say(msg.what, false)
	return m, cmd
}

func (m Model) key(msg tea.KeyPressMsg) (Model, tea.Cmd) {
	switch {
	case m.form != nil:
		return m.keyForm(msg)
	case m.confirm:
		return m.keyConfirm(msg)
	}
	switch msg.String() {
	case "up", "k":
		m.cursor = max(0, m.cursor-1)
	case "down", "j":
		m.cursor = max(0, min(len(m.roles)-1, m.cursor+1))
	case "a":
		return m.openForm(v1.Role{}, ""), nil
	case "e", keyEnter:
		if r, ok := m.selected(); ok {
			return m.openForm(r, r.Name), nil
		}
	case "x":
		if _, ok := m.selected(); ok {
			m.confirm = true
		}
	case "d":
		return m.makeDefault()
	case "r":
		return m.read()
	}
	return m, nil
}

func (m Model) selected() (v1.Role, bool) {
	if m.cursor < 0 || m.cursor >= len(m.roles) {
		return v1.Role{}, false
	}
	return m.roles[m.cursor], true
}

// makeDefault moves the selected role first: it is the one a spawn that
// names none gets.
func (m Model) makeDefault() (Model, tea.Cmd) {
	r, ok := m.selected()
	if !ok || m.cursor == 0 {
		return m, nil
	}
	roles := slices.Clone(m.roles)
	roles = slices.Insert(slices.Delete(roles, m.cursor, m.cursor+1), 0, r)
	return m.save(roles, r.Name, r.Name+" is now the default role")
}

func (m Model) keyConfirm(msg tea.KeyPressMsg) (Model, tea.Cmd) {
	m.confirm = false
	if msg.String() != "y" {
		return m, nil
	}
	r, ok := m.selected()
	if !ok {
		return m, nil
	}
	roles := slices.Delete(slices.Clone(m.roles), m.cursor, m.cursor+1)
	return m.save(roles, "", "Removed the "+r.Name+" role")
}

// openForm opens the dialog over role; editing is its current name, or "" to
// add one.
func (m Model) openForm(role v1.Role, editing string) Model {
	f := &form{editing: editing}
	f.inputs[fieldName] = dialog.TextInput(m.theme, "▸ ", "review", 100)
	f.inputs[fieldAgent] = dialog.TextInput(m.theme, "▸ ", "an agent that can host a worker", 100)
	f.inputs[fieldModel] = dialog.TextInput(m.theme, "▸ ", "swe-2-1", 100)
	f.inputs[fieldEffort] = dialog.TextInput(m.theme, "▸ ", "max; empty keeps the model as it is", 32)
	f.inputs[fieldNote] = dialog.TextInput(m.theme, "▸ ", "what the role is for", 200)
	for i, v := range [formFields]string{role.Name, role.Agent, role.Model, role.Effort, role.Note} {
		f.inputs[i].SetValue(v)
		f.inputs[i].SetWidth(formWidth(m.width))
	}
	f.inputs[fieldName].Focus()
	m.form = f
	return m
}

func (m Model) focusField(i int) Model {
	for j := range m.form.inputs {
		if j == i {
			m.form.inputs[j].Focus()
		} else {
			m.form.inputs[j].Blur()
		}
	}
	m.form.focus = i
	return m
}

func (m Model) keyForm(msg tea.KeyPressMsg) (Model, tea.Cmd) {
	f := m.form
	if f.busy {
		return m, nil
	}
	switch msg.String() {
	case keyEsc, "ctrl+c":
		m.form = nil
		return m, nil
	case "tab", "down":
		return m.focusField((f.focus + 1) % formFields), nil
	case "shift+tab", "up":
		return m.focusField((f.focus + formFields - 1) % formFields), nil
	case keyEnter:
		if f.focus < formFields-1 {
			return m.focusField(f.focus + 1), nil
		}
		return m.submit()
	}
	var cmd tea.Cmd
	f.inputs[f.focus], cmd = f.inputs[f.focus].Update(msg)
	return m, cmd
}

// submit sends the form's role in the mapping. The service checks everything
// the form does not, such as whether the agent can host a worker, and its
// reason comes back in the dialog.
func (m Model) submit() (Model, tea.Cmd) {
	f := m.form
	role := v1.Role{
		Name:   v1.NormalRoleName(f.inputs[fieldName].Value()),
		Agent:  strings.TrimSpace(f.inputs[fieldAgent].Value()),
		Model:  strings.TrimSpace(f.inputs[fieldModel].Value()),
		Effort: strings.TrimSpace(f.inputs[fieldEffort].Value()),
		Note:   strings.TrimSpace(f.inputs[fieldNote].Value()),
	}
	for _, c := range [...]struct {
		field int
		empty bool
	}{{fieldName, role.Name == ""}, {fieldAgent, role.Agent == ""}, {fieldModel, role.Model == ""}} {
		if c.empty {
			f.err = "the role needs a name, an agent, and a model"
			return m.focusField(c.field), nil
		}
	}
	roles := slices.Clone(m.roles)
	at := slices.IndexFunc(roles, func(r v1.Role) bool { return r.Name == f.editing })
	what := "Added the " + role.Name + " role"
	if f.editing != "" && at >= 0 {
		roles[at] = role
		what = "Saved the " + role.Name + " role"
	} else {
		roles = append(roles, role)
	}
	f.busy, f.err = true, ""
	return m.save(roles, role.Name, what)
}
