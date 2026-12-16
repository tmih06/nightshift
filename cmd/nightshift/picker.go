package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/tmih06/nightshift/api/client"
	v1 "github.com/tmih06/nightshift/api/v1"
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
	items     []v1.Pod
	cursor    int
	offset    int
	chosen    *v1.Pod
	cancelled bool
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
			m.chosen = &m.items[m.cursor]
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
		b.WriteString(pickerLine(&m.items[i], i == m.cursor) + "\n")
	}
	b.WriteString("\n" + dim("↑/↓ move · enter select · esc cancel") + "\n")
	return tea.NewView(b.String())
}

// pickerLine is one sandbox row: the name (what ssh and stop take),
// then what it runs and what it keeps, dimmed.
func pickerLine(p *v1.Pod, selected bool) string {
	marker := "  "
	name := p.Name
	if selected {
		marker = "› "
		name = bold(name)
	}
	detail := sandboxDetail(p)
	if detail == "" {
		return marker + name
	}
	return marker + name + "  " + dim(detail)
}

// sandboxDetail is a pod's template, phase, and volume target as one
// dimmed suffix for picker rows.
func sandboxDetail(p *v1.Pod) string {
	var parts []string
	if p.Template != "" {
		parts = append(parts, p.Template)
	}
	if p.Phase != "" {
		parts = append(parts, p.Phase)
	}
	if p.Target != nil {
		parts = append(parts, targetText(p.Target))
	}
	return strings.Join(parts, " · ")
}

// pickSandbox lists the claimed sandboxes and lets the user pick one
// with the arrow keys. It returns (nil, false, nil) when there is
// nothing to pick, and (nil, true, nil) when the user cancels.
func pickSandbox(ctx context.Context, api *client.Client, title string) (pod *v1.Pod, cancelled bool, err error) {
	return pickSandboxFrom(ctx, api, title, isTerminal(os.Stdin))
}

// pickSandboxFrom is pickSandbox with the interactivity decided by the
// caller: a terminal picker needs one, and says so instead of blocking.
func pickSandboxFrom(ctx context.Context, api *client.Client, title string, interactive bool) (pod *v1.Pod, cancelled bool, err error) {
	fleet, err := api.Fleet(ctx)
	if err != nil {
		return nil, false, fmt.Errorf("list the sandboxes: %w", err)
	}
	items := claimedPods(&fleet)
	if len(items) == 0 {
		return nil, false, nil
	}
	if !interactive {
		return nil, false, errors.New("a terminal is needed to pick interactively; " +
			"pass a sandbox name (see 'nsh sbx ls')")
	}
	m := &pickerModel{title: title, items: items}
	final, err := tea.NewProgram(m).Run()
	if err != nil {
		return nil, false, fmt.Errorf("pick a sandbox: %w", err)
	}
	picked, ok := final.(*pickerModel)
	if !ok {
		return nil, false, errors.New("pick a sandbox: unexpected model")
	}
	return picked.chosen, picked.cancelled, nil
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
	final, err := tea.NewProgram(m).Run()
	if err != nil {
		return false, false, fmt.Errorf("ask: %w", err)
	}
	asked, ok := final.(*confirmModel)
	if !ok {
		return false, false, errors.New("ask: unexpected model")
	}
	return asked.answer, asked.cancelled, nil
}
