// Package dialog draws nightshift's dialogs and cards in gh-dash's look: a
// rounded box over the screen holding a title, a few faint lines, and a
// menu to pick from.
package dialog

import (
	"image/color"
	"strings"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	ghtheme "github.com/tmih06/nightshift/internal/ghdash/tui/theme"
)

// Option is one choice in a menu. A dangerous one is painted as an error.
type Option struct {
	Text   string
	Danger bool
}

// Field is an optional single-line text input drawn above the menu's options.
type Field struct {
	Label   string
	View    string // rendered input line; may contain ANSI styling
	Focused bool
	Err     string
}

// Menu is a dialog that asks for one of its options.
type Menu struct {
	Title        string
	Lines        []string
	Field        *Field
	OptionsLabel string
	Options      []Option
	// Details are faint lines of explanation below the options.
	Details []string
	Cursor  int
	Hint    string
	Dimmed  bool
}

// Move steps the cursor by delta, wrapping round.
func (m *Menu) Move(delta int) {
	if n := len(m.Options); n > 0 {
		m.Cursor = ((m.Cursor+delta)%n + n) % n
	}
}

// Placed is a menu laid out in the middle of a width×height area.
type Placed struct {
	Box        string
	X, Y, W, H int
	optionTop  int
	options    int
	hasField   bool
	fieldY     int
}

// Inside is whether x, y falls on the box.
func (p Placed) Inside(x, y int) bool {
	return x >= p.X && x < p.X+p.W && y >= p.Y && y < p.Y+p.H
}

// FieldY is the row of the menu's text field.
func (p Placed) FieldY() int { return p.fieldY }

// OnField is whether x, y falls on the menu's text field.
func (p Placed) OnField(x, y int) bool {
	return p.hasField && p.Inside(x, y) && y == p.fieldY
}

// OptionY is the row of option i.
func (p Placed) OptionY(i int) int { return p.optionTop + i }

// OptionAt is the option on row y, if x, y falls on one.
func (p Placed) OptionAt(x, y int) (int, bool) {
	i := y - p.optionTop
	return i, p.Inside(x, y) && i >= 0 && i < p.options
}

// At returns a copy of p positioned at x, y, shifting its option and field
// coordinates to match.
func (p Placed) At(x, y int) Placed {
	dy := y - p.Y
	p.X = x
	p.Y = y
	p.optionTop += dy
	p.fieldY += dy
	return p
}

// Render builds m's framed box clamped to maxWidth columns, positioned at (0, 0).
func (m Menu) Render(th ghtheme.Theme, maxWidth int) Placed {
	inner := lipgloss.Width(m.Title)
	widthLines := append([]string{m.Hint, m.OptionsLabel}, m.Lines...)
	widthLines = append(widthLines, m.Details...)
	widthLines = append(widthLines, optionTexts(m.Options)...)
	for _, s := range widthLines {
		inner = max(inner, lipgloss.Width(s))
	}
	if m.Field != nil {
		inner = max(inner, 44, lipgloss.Width(m.Field.Label), lipgloss.Width(m.Field.View), lipgloss.Width(m.Field.Err))
	}
	inner = min(inner, max(1, maxWidth-4))

	plain := lipgloss.NewStyle()
	titleColor := th.PrimaryText
	if m.Dimmed {
		titleColor = th.SecondaryText
	}
	lines := []string{Line(plain.Foreground(titleColor).Bold(true), m.Title, inner)}
	for _, l := range m.Lines {
		lines = append(lines, Line(plain.Foreground(th.FaintText), l, inner))
	}
	lines = append(lines, "")

	fieldRow := 0
	if m.Field != nil {
		labelStyle := plain.Foreground(th.FaintText)
		if m.Field.Focused && !m.Dimmed {
			labelStyle = plain.Foreground(th.SuccessText).Bold(true)
		}
		lines = append(lines, Line(labelStyle, m.Field.Label, inner))
		fieldRow = len(lines)
		lines = append(lines, Line(plain, m.Field.View, inner))
		if m.Field.Err != "" {
			lines = append(lines, Line(plain.Foreground(th.ErrorText), m.Field.Err, inner))
		}
		lines = append(lines, "")
	}
	if m.OptionsLabel != "" {
		labelStyle := plain.Foreground(th.FaintText)
		if !m.Dimmed && (m.Field == nil || !m.Field.Focused) {
			labelStyle = plain.Foreground(th.SuccessText).Bold(true)
		}
		lines = append(lines, Line(labelStyle, m.OptionsLabel, inner))
	}

	optRow := len(lines)
	for i, o := range m.Options {
		s := plain.Foreground(th.PrimaryText)
		if m.Dimmed {
			s = plain.Foreground(th.SecondaryText)
		}
		if o.Danger {
			s = s.Foreground(th.ErrorText)
		}
		if i == m.Cursor {
			s = s.Background(th.SelectedBackground).Bold(true)
			if m.Dimmed && !o.Danger {
				s = s.Foreground(th.PrimaryText)
			}
		}
		lines = append(lines, Line(s, o.Text, inner))
	}
	if len(m.Details) > 0 {
		lines = append(lines, "")
		for _, l := range m.Details {
			lines = append(lines, Line(plain.Foreground(th.FaintText), l, inner))
		}
	}
	if m.Hint != "" {
		lines = append(lines, "", Line(plain.Foreground(th.FaintText), m.Hint, inner))
	}
	borderColor := color.Color(th.SecondaryBorder)
	if m.Dimmed {
		borderColor = th.PrimaryBorder
	}
	box := BoxWithBorder(borderColor, lines)
	w, h := lipgloss.Width(box), lipgloss.Height(box)
	return Placed{
		Box:       box,
		W:         w,
		H:         h,
		optionTop: 1 + optRow,
		options:   len(m.Options),
		hasField:  m.Field != nil,
		fieldY:    1 + fieldRow,
	}
}

// Place lays m out in the middle of a width×height area.
func (m Menu) Place(th ghtheme.Theme, width, height int) Placed {
	p := m.Render(th, width)
	return p.At(max(0, (width-p.W)/2), max(0, (height-p.H)/2))
}

// Cascade is a parent menu, its optional right-side submenu, and the fork
// connector between the parent's selected row and that submenu.
type Cascade struct {
	Parent  Placed
	Sub     Placed
	HasSub  bool
	Bridge  string
	BridgeX int
	BridgeY int
}

// Fork centers parent in width×height and, when sub is non-nil, forks it out
// beside the parent's selected option. parent and sub come from Render and so
// start at (0, 0); the result carries their screen positions.
func (parent Placed) Fork(th ghtheme.Theme, sub *Placed, selected, width, height int) Cascade {
	if sub == nil {
		return Cascade{Parent: parent.At(max(0, (width-parent.W)/2), max(0, (height-parent.H)/2))}
	}

	parentX, subX := cascadeColumns(parent.W, sub.W, width)
	placedParent := parent.At(parentX, max(0, (height-parent.H)/2))
	anchorY := placedParent.OptionY(selected)
	subY := max(0, min(anchorY-1, max(0, height-sub.H)))
	placedSub := sub.At(subX, subY)

	res := Cascade{Parent: placedParent, Sub: placedSub, HasSub: true}
	res.Bridge, res.BridgeX, res.BridgeY = forkBridge(th, placedParent, placedSub, anchorY)
	return res
}

// cascadeColumns picks the parent's and submenu's columns so the cascade fits
// width: side-by-side with a one-column gap when it fits, flush when it does
// not, overlapping the parent's right edge on a narrow terminal.
func cascadeColumns(parentW, subW, width int) (parentX, subX int) {
	const gap = 1
	switch {
	case parentW+gap+subW <= width:
		parentX = max(0, (width-parentW)/2)
		if parentX+parentW+gap+subW > width {
			parentX = max(0, width-parentW-gap-subW)
		}
		return parentX, parentX + parentW + gap
	case parentW+subW <= width:
		parentX = max(0, (width-parentW-subW)/2)
		return parentX, parentX + parentW
	default:
		return 0, max(0, width-subW)
	}
}

// forkBridge is the connector between the parent's selected row and the
// submenu, drawn only when they sit side-by-side with a one-column gap and
// the row faces the submenu's frame.
func forkBridge(th ghtheme.Theme, parent, sub Placed, anchorY int) (text string, x, y int) {
	const gap = 1
	facesParent := anchorY > parent.Y && anchorY < parent.Y+parent.H-1
	inside := anchorY > sub.Y && anchorY < sub.Y+sub.H-1
	edge := anchorY == sub.Y || anchorY == sub.Y+sub.H-1
	if sub.X != parent.X+parent.W+gap || !facesParent || (!inside && !edge) {
		return "", 0, 0
	}
	text = lipgloss.NewStyle().Foreground(th.PrimaryBorder).Render("├") +
		lipgloss.NewStyle().Foreground(th.SecondaryBorder).Render("─")
	if inside {
		text += lipgloss.NewStyle().Foreground(th.SecondaryBorder).Render("┤")
	}
	return text, parent.X + parent.W - 1, anchorY
}

// Overlay composites the cascade over base: the parent below the submenu,
// with the fork connector on top.
func (c Cascade) Overlay(base string, height int) string {
	layers := []*lipgloss.Layer{
		lipgloss.NewLayer(c.Parent.Box).X(c.Parent.X).Y(c.Parent.Y).Z(1),
	}
	if c.HasSub {
		layers = append(layers, lipgloss.NewLayer(c.Sub.Box).X(c.Sub.X).Y(c.Sub.Y).Z(2))
		if c.Bridge != "" {
			layers = append(layers, lipgloss.NewLayer(c.Bridge).X(c.BridgeX).Y(c.BridgeY).Z(3))
		}
	}
	return OverlayLayers(base, height, layers...)
}

func optionTexts(opts []Option) []string {
	out := make([]string, len(opts))
	for i, o := range opts {
		out[i] = o.Text
	}
	return out
}

// Line is text in style, cut or padded to width.
func Line(style lipgloss.Style, text string, width int) string {
	return style.Width(width).MaxWidth(width).Render(ansi.Truncate(text, width, ""))
}

// Box frames lines as gh-dash frames its popups.
func Box(th ghtheme.Theme, lines []string) string {
	return BoxWithBorder(th.SecondaryBorder, lines)
}

// BoxWithBorder frames lines in a rounded box with the given border color.
func BoxWithBorder(border color.Color, lines []string) string {
	return lipgloss.NewStyle().
		Border(lipgloss.RoundedBorder()).
		BorderForeground(border).
		Padding(0, 1).
		Render(strings.Join(lines, "\n"))
}

// Overlay draws box over base at x, y, first padding base to height rows so
// the frame keeps its size whatever is under the box.
func Overlay(base, box string, x, y, height int) string {
	return OverlayLayers(base, height, lipgloss.NewLayer(box).X(x).Y(y).Z(1))
}

// OverlayLayers composites one or more positioned layers over base, first
// padding base to height rows so the frame keeps its size.
func OverlayLayers(base string, height int, layers ...*lipgloss.Layer) string {
	if height > 0 && lipgloss.Width(base) == 0 {
		// lipgloss.Compositor ignores zero-width rectangles when unioning bounds;
		// anchor (0, 0) with a single space so layers positioned at x>0, y>0 are
		// not shifted or clipped when base is blank.
		base = " " + base
	}
	if missing := height - lipgloss.Height(base); missing > 0 {
		base += strings.Repeat("\n", missing)
	}
	all := make([]*lipgloss.Layer, 0, 1+len(layers))
	all = append(all, lipgloss.NewLayer(base))
	all = append(all, layers...)
	return lipgloss.NewCompositor(all...).Render()
}
