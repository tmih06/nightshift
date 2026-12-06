package rolesview

import (
	"image/color"
	"strings"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/tmih06/nightshift/internal/tui/dialog"
)

// View draws the tab: the mapping as a table, what the selected row means,
// and the keys.
func (m Model) View() string {
	if m.width <= 0 || m.height <= 0 {
		return ""
	}
	th := m.theme
	title := lipgloss.NewStyle().Foreground(th.PrimaryText).Bold(true)
	faint := lipgloss.NewStyle().Foreground(th.FaintText)
	body, footer := m.body(), m.footer()
	lines := make([]string, 0, 3+len(body)+len(footer))
	lines = append(lines, title.Render("Roles")+faint.Render("  what runs the role a lead names when it spawns a worker"), "")
	lines = append(lines, body...)
	lines = append(lines, "")
	lines = append(lines, footer...)
	out := fit(lines, m.width, m.height)
	if m.form != nil {
		box := m.formBox()
		x := max(0, (m.width-lipgloss.Width(box))/2)
		y := max(0, (m.height-lipgloss.Height(box))/2)
		out = dialog.Overlay(out, box, x, y, m.height)
	}
	return out
}

// fit cuts each line to width and the whole to height, and pads it to both,
// so the tab fills the frame under the bar.
func fit(lines []string, width, height int) string {
	for len(lines) < height {
		lines = append(lines, "")
	}
	lines = lines[:height]
	for i, l := range lines {
		l = ansi.Truncate(l, width, "")
		lines[i] = l + strings.Repeat(" ", max(0, width-lipgloss.Width(l)))
	}
	return strings.Join(lines, "\n")
}

func (m Model) body() []string {
	faint := lipgloss.NewStyle().Foreground(m.theme.FaintText)
	switch {
	case m.err != "":
		return []string{lipgloss.NewStyle().Foreground(m.theme.ErrorText).Render(ansi.Truncate(m.err, m.width, "…")), "", faint.Render("r tries again")}
	case !m.loaded:
		return []string{faint.Render("reading the mapping…")}
	case len(m.roles) == 0:
		return []string{faint.Render("no roles: a lead could spawn nothing"), "", faint.Render("a adds one")}
	}
	cols := [...]string{"ROLE", "AGENT", "MODEL", "EFFORT"}
	widths := [len(cols)]int{}
	cells := make([][len(cols)]string, len(m.roles))
	for i, r := range m.roles {
		cells[i] = [len(cols)]string{r.Name, r.Agent, r.Model, r.Effort}
	}
	for c, name := range cols {
		widths[c] = lipgloss.Width(name)
		for i := range cells {
			widths[c] = max(widths[c], lipgloss.Width(cells[i][c]))
		}
	}
	var head strings.Builder
	head.WriteString("  ")
	for c, name := range cols {
		head.WriteString(pad(name, widths[c]) + "  ")
	}
	out := []string{faint.Render(head.String() + "NOTE")}
	for i, r := range m.roles {
		out = append(out, m.row(i, cells[i][:], widths[:], r.Note))
	}
	return append(out, "", m.detail())
}

func pad(s string, width int) string {
	return s + strings.Repeat(" ", max(0, width-lipgloss.Width(s)))
}

// row draws one role. A selected row gives every part the highlight's own
// background, since a style around the whole row ends at the first reset.
func (m Model) row(i int, cells []string, widths []int, note string) string {
	th := m.theme
	style := func(fg color.Color) lipgloss.Style {
		s := lipgloss.NewStyle().Foreground(fg)
		if i == m.cursor {
			s = s.Background(th.SelectedBackground)
		}
		return s
	}
	mark := style(th.FaintText).Render("  ")
	if i == 0 {
		mark = style(th.SuccessText).Render("● ") // the role a spawn that names none gets
	}
	var b strings.Builder
	b.WriteString(mark)
	for c, cell := range cells {
		fg := th.SecondaryText
		if c == 0 {
			fg = th.PrimaryText
		}
		s := style(fg)
		if c == 0 {
			s = s.Bold(true)
		}
		b.WriteString(s.Render(pad(cell, widths[c])) + style(fg).Render("  "))
	}
	b.WriteString(style(th.FaintText).Render(note))
	used := lipgloss.Width(b.String())
	b.WriteString(style(th.FaintText).Render(strings.Repeat(" ", max(0, m.width-used))))
	return b.String()
}

// detail says what the selected row does, in the lead's terms.
func (m Model) detail() string {
	r, ok := m.selected()
	if !ok {
		return ""
	}
	text := "A lead that names " + r.Name + " gets " + r.Agent + " on " + r.ModelID() + "."
	if m.cursor == 0 {
		text += " So does a spawn that names no role."
	}
	return lipgloss.NewStyle().Foreground(m.theme.SecondaryText).Render(text)
}

func (m Model) footer() []string {
	faint := lipgloss.NewStyle().Foreground(m.theme.FaintText)
	switch {
	case m.confirm:
		r, _ := m.selected()
		return []string{lipgloss.NewStyle().Foreground(m.theme.WarningText).Render("Remove the " + r.Name + " role? y to remove, any other key keeps it")}
	case m.notice != "":
		fg := m.theme.SuccessText
		if m.noticeBad {
			fg = m.theme.ErrorText
		}
		return []string{lipgloss.NewStyle().Foreground(fg).Render(m.notice)}
	}
	return []string{faint.Render("↑↓ select • a add • e edit • x remove • d make default • r reload • changes apply to the next spawn")}
}

// formWidth is the width of the dialog's inputs, and of what wraps under them.
func formWidth(screen int) int { return min(60, max(24, screen-16)) }

// formBox is the add-or-edit dialog.
func (m Model) formBox() string {
	th := m.theme
	f := m.form
	title := lipgloss.NewStyle().Foreground(th.PrimaryText).Bold(true)
	faint := lipgloss.NewStyle().Foreground(th.FaintText)
	label := func(text string, field int) string {
		if f.focus == field {
			return lipgloss.NewStyle().Foreground(th.SuccessText).Bold(true).Render(text)
		}
		return faint.Render(text)
	}
	heading := "Add a role"
	if f.editing != "" {
		heading = "Edit the " + f.editing + " role"
	}
	lines := []string{
		title.Render(heading), "",
		label("Role", fieldName), f.inputs[fieldName].View(), "",
		label("Agent", fieldAgent), f.inputs[fieldAgent].View(), "",
		label("Model", fieldModel), f.inputs[fieldModel].View(), "",
		label("Effort (optional)", fieldEffort), f.inputs[fieldEffort].View(), "",
		label("Note (optional)", fieldNote), f.inputs[fieldNote].View(), "",
	}
	switch {
	case f.busy:
		lines = append(lines, faint.Render("saving…"))
	case f.err != "":
		bad := lipgloss.NewStyle().Foreground(th.ErrorText)
		// The whole reason, wrapped: its tail names the agents that would work.
		for _, l := range strings.Split(ansi.Wrap(f.err, formWidth(m.width), ""), "\n") {
			lines = append(lines, bad.Render(l))
		}
		lines = append(lines, "", faint.Render("⏎ fix • esc cancel"))
	default:
		lines = append(lines, faint.Render("⏎ next field, save on the last • tab moves • esc cancel"))
	}
	return dialog.Box(th, lines)
}
