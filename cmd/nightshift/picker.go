package main

import (
	"errors"
	"fmt"
	"strings"

	tea "charm.land/bubbletea/v2"
)

// pickerWindow is how many rows a picker shows at once.
const pickerWindow = 10

// Key names the picker, confirm, and shell key handling all spell.
const (
	keyEnter  = "enter"
	keyEscape = "esc"
	keyDown   = "down"
	keyCtrlC  = "ctrl+c"
	keyLeft   = "left"
	keyRight  = "right"
)

// pickerModel is an arrow-key list: the claimed sandboxes, newest choice
// under the cursor, enter to pick, esc to cancel.
type pickerModel struct {
	title     string
	items     []pickerRow
	cursor    int
	offset    int
	chosen    int
	picked    bool
	cancelled bool
}

// pickerRow is one selectable row. Name is the machine/actionable identity;
// detail is only display text.
type pickerRow struct {
	name   string
	detail string
}

func (m *pickerModel) Init() tea.Cmd { return nil }

func (m *pickerModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	key, ok := msg.(tea.KeyPressMsg)
	if !ok {
		return m, nil
	}
	switch key.String() {
	case "up", "k":
		m.move(-1)
	case keyDown, "j":
		m.move(1)
	case keyEnter:
		if len(m.items) > 0 {
			m.chosen = m.cursor
			m.picked = true
		}
		return m, tea.Quit
	case keyEscape, keyCtrlC, "q":
		m.cancelled = true
		return m, tea.Quit
	}
	return m, nil
}

func (m *pickerModel) move(dir int) {
	if len(m.items) == 0 {
		return
	}
	m.cursor += dir
	if m.cursor < 0 {
		m.cursor = 0
	}
	if m.cursor >= len(m.items) {
		m.cursor = len(m.items) - 1
	}
	if m.cursor < m.offset {
		m.offset = m.cursor
	}
	if m.cursor >= m.offset+pickerWindow {
		m.offset = m.cursor - pickerWindow + 1
	}
}

func (m *pickerModel) View() tea.View {
	var b strings.Builder
	b.WriteString(bold(m.title) + "\n\n")
	end := min(len(m.items), m.offset+pickerWindow)
	for i := m.offset; i < end; i++ {
		b.WriteString(pickerLine(m.items[i], i == m.cursor) + "\n")
	}
	b.WriteString("\n" + dim("↑/↓ move · enter select · esc cancel") + "\n")
	return tea.NewView(b.String())
}

// pickerLine is one row: the actionable name, then what it runs and what it
// keeps, dimmed.
func pickerLine(row pickerRow, selected bool) string {
	marker := "  "
	name := row.name
	if selected {
		marker = "› "
		name = bold(name)
	}
	if row.detail == "" {
		return marker + name
	}
	return marker + name + "  " + dim(row.detail)
}

// pickRows shows rows in the arrow-key picker. It returns -1, false, nil
// when there is nothing to pick, and -1, true, nil when the user cancels.
func pickRows(title string, rows []pickerRow, interactive bool) (chosen int, cancelled bool, err error) {
	if len(rows) == 0 {
		return -1, false, nil
	}
	if !interactive {
		return -1, false, errors.New("a terminal is needed to pick interactively; " +
			"pass a sandbox name (see 'nsh sbx ls')")
	}
	m := &pickerModel{title: title, items: rows}
	final, err := newCLIProgram(m).Run()
	if err != nil {
		return -1, false, fmt.Errorf("pick a sandbox: %w", err)
	}
	picked, ok := final.(*pickerModel)
	if !ok {
		return -1, false, errors.New("pick a sandbox: unexpected model")
	}
	if !picked.picked {
		return -1, picked.cancelled, nil
	}
	return picked.chosen, false, nil
}

// confirmModel is a yes/no prompt with No preselected: y confirms at
// once, enter takes the highlighted choice, esc cancels.
type confirmModel struct {
	prompt    string
	answer    bool // false = No (the default), true = Yes
	cancelled bool
}

func (m *confirmModel) Init() tea.Cmd { return nil }

func (m *confirmModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	key, ok := msg.(tea.KeyPressMsg)
	if !ok {
		return m, nil
	}
	switch key.String() {
	case "y", "Y":
		m.answer = true
		return m, tea.Quit
	case "n", "N", keyEnter:
		return m, tea.Quit
	case keyLeft, "h":
		m.answer = false
	case keyRight, "l":
		m.answer = true
	case keyEscape, keyCtrlC:
		m.cancelled = true
		return m, tea.Quit
	}
	return m, nil
}

func (m *confirmModel) View() tea.View {
	return tea.NewView(bold(m.prompt) + "\n\n  " + confirmOpt("No", !m.answer) + "   " +
		confirmOpt("Yes", m.answer) + "   " + dim("y/n · enter · esc") + "\n")
}

func confirmOpt(label string, selected bool) string {
	if selected {
		return "\x1b[1;7m " + label + " \x1b[0m"
	}
	return " " + label + " "
}

// pickConfirm asks one yes/no question. Enter takes the highlighted
// choice (No by default); esc cancels.
func pickConfirm(prompt string) (answer, cancelled bool, err error) {
	m := &confirmModel{prompt: prompt}
	final, err := newCLIProgram(m).Run()
	if err != nil {
		return false, false, fmt.Errorf("ask: %w", err)
	}
	asked, ok := final.(*confirmModel)
	if !ok {
		return false, false, errors.New("ask: unexpected model")
	}
	return asked.answer, asked.cancelled, nil
}
