package dialog

import (
	"strings"
	"testing"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	ghtheme "github.com/tmih06/nightshift/internal/ghdash/tui/theme"
)

func TestRenderAtAndOverlayLayers(t *testing.T) {
	th := *ghtheme.DefaultTheme
	parent := Menu{
		Title:        "Parent",
		Lines:        []string{"subtitle"},
		OptionsLabel: "Pool",
		Options:      []Option{{Text: " 1  codex-pool  › "}, {Text: " 2  pi-pool     › "}},
		Cursor:       1,
		Dimmed:       true,
	}.Render(th, 80).At(4, 3)

	if parent.X != 4 || parent.Y != 3 {
		t.Fatalf("parent pos = (%d, %d), want (4, 3)", parent.X, parent.Y)
	}
	if !parent.Inside(parent.X+2, parent.OptionY(1)) {
		t.Fatal("OptionY(1) fell outside parent box")
	}
	if idx, ok := parent.OptionAt(parent.X+2, parent.OptionY(1)); !ok || idx != 1 {
		t.Fatalf("OptionAt = (%d, %v), want (1, true)", idx, ok)
	}

	sub := Menu{
		Title:        "Pi",
		Lines:        []string{"pi-pool · pi"},
		OptionsLabel: "Model",
		Options:      []Option{{Text: " 1  anthropic/claude-sonnet "}},
		Cursor:       0,
	}.Render(th, 80).At(parent.X+parent.W+1, parent.OptionY(1)-1)

	out := OverlayLayers("", 20,
		lipgloss.NewLayer(parent.Box).X(parent.X).Y(parent.Y).Z(1),
		lipgloss.NewLayer(sub.Box).X(sub.X).Y(sub.Y).Z(2),
	)
	rows := strings.Split(out, "\n")
	if len(rows) != 20 {
		t.Errorf("overlay height = %d, want 20", len(rows))
	}
	plain := ansi.Strip(out)
	for _, want := range []string{"Parent", "pi-pool", "Pi", "anthropic/claude-sonnet"} {
		if !strings.Contains(plain, want) {
			t.Errorf("overlay missing %q:\n%s", want, plain)
		}
	}
}

func cascadeMenus() (parent, sub Menu) {
	parent = Menu{
		Title:        "Parent",
		OptionsLabel: "Pool",
		Options:      []Option{{Text: " 1  codex-pool  › "}, {Text: " 2  pi-pool     › "}, {Text: " 3  agy-pool    › "}},
		Cursor:       1,
	}
	sub = Menu{
		Title:        "Pi",
		OptionsLabel: "Model",
		Options:      []Option{{Text: " 1  anthropic/claude-sonnet "}, {Text: " 2  anthropic/claude-opus "}},
		Cursor:       0,
	}
	return parent, sub
}

func TestMenuRendersDetailsBelowTheOptions(t *testing.T) {
	th := *ghtheme.DefaultTheme
	box := Menu{
		Title:   "Sign in to Claude Code",
		Options: []Option{{Text: " 1  browser "}},
		Details: []string{"Approve, then paste the code."},
		Hint:    "⏎ sign in",
	}.Render(th, 80).Box
	plain := ansi.Strip(box)
	option := strings.Index(plain, "browser")
	detail := strings.Index(plain, "Approve, then paste the code.")
	hint := strings.Index(plain, "⏎ sign in")
	if detail < 0 {
		t.Fatalf("the details are missing:\n%s", plain)
	}
	if option >= detail || detail >= hint {
		t.Errorf("details should sit between the options and the hint:\n%s", plain)
	}
}

func TestForkCentersTheParentWithoutASubmenu(t *testing.T) {
	th := *ghtheme.DefaultTheme
	parentMenu, _ := cascadeMenus()
	parent := parentMenu.Render(th, 100)
	c := parent.Fork(th, nil, 1, 100, 30)
	if c.HasSub {
		t.Fatal("a nil submenu is not placed")
	}
	if c.Parent.X != (100-parent.W)/2 || c.Parent.Y != (30-parent.H)/2 {
		t.Errorf("parent at (%d, %d), want centered (%d, %d)", c.Parent.X, c.Parent.Y, (100-parent.W)/2, (30-parent.H)/2)
	}
}

func TestForkLaysTheSubmenuOutBesideTheSelectedRow(t *testing.T) {
	th := *ghtheme.DefaultTheme
	parentMenu, subMenu := cascadeMenus()
	parent := parentMenu.Render(th, 100)
	sub := subMenu.Render(th, 100)
	c := parent.Fork(th, &sub, 1, 100, 30)
	if !c.HasSub {
		t.Fatal("the submenu is not placed")
	}
	if c.Sub.X != c.Parent.X+c.Parent.W+1 {
		t.Errorf("submenu X=%d, want one column past the parent's right edge %d", c.Sub.X, c.Parent.X+c.Parent.W)
	}
	anchor := c.Parent.OptionY(1)
	if c.Sub.Y != anchor-1 {
		t.Errorf("submenu Y=%d, want one above the selected row %d", c.Sub.Y, anchor)
	}
	if c.Bridge != "├─┤" && !strings.Contains(c.Bridge, "├") {
		t.Errorf("bridge = %q, want the fork connector", c.Bridge)
	}
	if c.BridgeX != c.Parent.X+c.Parent.W-1 || c.BridgeY != anchor {
		t.Errorf("bridge at (%d, %d), want (%d, %d)", c.BridgeX, c.BridgeY, c.Parent.X+c.Parent.W-1, anchor)
	}
	if !strings.Contains(ansi.Strip(c.Overlay("", 30)), "anthropic/claude-sonnet") {
		t.Error("the overlay lost the submenu")
	}
}

func TestForkFlushesTheSubmenuWhenTheGapDoesNotFit(t *testing.T) {
	th := *ghtheme.DefaultTheme
	parentMenu, subMenu := cascadeMenus()
	parent := parentMenu.Render(th, 100)
	sub := subMenu.Render(th, 100)
	width := parent.W + sub.W // fits flush, not with the one-column gap
	c := parent.Fork(th, &sub, 1, width, 30)
	if c.Sub.X != c.Parent.X+c.Parent.W {
		t.Errorf("submenu X=%d, want flush against the parent's right edge %d", c.Sub.X, c.Parent.X+c.Parent.W)
	}
	if c.Bridge != "" {
		t.Errorf("bridge = %q, want none without the gap", c.Bridge)
	}
}

func TestForkOverlapsTheRightEdgeOnANarrowTerminal(t *testing.T) {
	th := *ghtheme.DefaultTheme
	parentMenu, subMenu := cascadeMenus()
	parent := parentMenu.Render(th, 100)
	sub := subMenu.Render(th, 100)
	width := parent.W + sub.W - 2 // too narrow even flush
	c := parent.Fork(th, &sub, 1, width, 30)
	if c.Parent.X != 0 {
		t.Errorf("parent X=%d, want 0 on a narrow terminal", c.Parent.X)
	}
	if c.Sub.X != width-sub.W {
		t.Errorf("submenu X=%d, want the right edge %d", c.Sub.X, width-sub.W)
	}
	if c.Sub.X+sub.W > width {
		t.Errorf("submenu right edge %d escapes width %d", c.Sub.X+sub.W, width)
	}
}

func TestForkClampsTheSubmenuIntoTheViewport(t *testing.T) {
	th := *ghtheme.DefaultTheme
	parentMenu, subMenu := cascadeMenus()
	parent := parentMenu.Render(th, 100)
	sub := subMenu.Render(th, 100)
	c := parent.Fork(th, &sub, 2, 100, sub.H+2) // short viewport, bottom row selected
	if c.Sub.Y+c.Sub.H > sub.H+2 {
		t.Errorf("submenu bottom %d escapes height %d", c.Sub.Y+c.Sub.H, sub.H+2)
	}
	if c.Sub.Y < 0 {
		t.Errorf("submenu Y=%d is negative", c.Sub.Y)
	}
}

func TestForkBridge(t *testing.T) {
	th := *ghtheme.DefaultTheme
	parent := Placed{X: 10, Y: 2, W: 20, H: 12, optionTop: 4, options: 3}
	gapX := parent.X + parent.W + 1

	t.Run("inside the submenu gets both tees", func(t *testing.T) {
		sub := Placed{X: gapX, Y: 3, W: 18, H: 8}
		text, x, y := forkBridge(th, parent, sub, 5)
		if !strings.Contains(text, "├") || !strings.Contains(text, "┤") {
			t.Errorf("bridge = %q, want ├─┤", ansi.Strip(text))
		}
		if x != parent.X+parent.W-1 || y != 5 {
			t.Errorf("bridge at (%d, %d), want (%d, 5)", x, y, parent.X+parent.W-1)
		}
	})

	t.Run("on the submenu's edge drops the right tee", func(t *testing.T) {
		sub := Placed{X: gapX, Y: 5, W: 18, H: 8} // anchor 5 is the sub's top row
		text, _, _ := forkBridge(th, parent, sub, 5)
		plain := ansi.Strip(text)
		if !strings.Contains(plain, "├") || strings.Contains(plain, "┤") {
			t.Errorf("bridge = %q, want ├─", plain)
		}
	})

	t.Run("off the submenu draws nothing", func(t *testing.T) {
		sub := Placed{X: gapX, Y: 8, W: 18, H: 3} // rows 8..10, anchor 5 faces none
		if text, _, _ := forkBridge(th, parent, sub, 5); text != "" {
			t.Errorf("bridge = %q, want none", ansi.Strip(text))
		}
	})

	t.Run("off the parent's rows draws nothing", func(t *testing.T) {
		sub := Placed{X: gapX, Y: 1, W: 18, H: 8}
		if text, _, _ := forkBridge(th, parent, sub, 2); text != "" { // 2 is the parent's border
			t.Errorf("bridge = %q, want none", ansi.Strip(text))
		}
	})

	t.Run("without the gap draws nothing", func(t *testing.T) {
		sub := Placed{X: parent.X + parent.W, Y: 3, W: 18, H: 8}
		if text, _, _ := forkBridge(th, parent, sub, 5); text != "" {
			t.Errorf("bridge = %q, want none", ansi.Strip(text))
		}
	})
}
