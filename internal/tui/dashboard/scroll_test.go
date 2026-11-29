package dashboard

import (
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
)

func scrolledShellModel() model {
	m := shellModel(140)
	m.focus = focusShell
	m.shellBack = 20
	m.watchingShell = true // the continuous poll is in flight
	return m
}

func shellScreenMsg(m model, scroll, back int, lines ...string) shellMsg {
	return shellMsg{pod: m.shellPod, term: m.activeTerm(m.shellPod), scroll: scroll, back: back, lines: lines}
}

// The wheel over the shell moves its viewport back through the scrollback
// and clamped at both ends.
func TestTheWheelScrollsTheShellBack(t *testing.T) {
	m := scrolledShellModel()

	up := tea.MouseWheelMsg{X: 120, Y: 10, Button: tea.MouseWheelUp}
	newM, _ := m.Update(up)
	if newM.shellScroll != 3 {
		t.Errorf("one wheel up: scroll = %d, want 3", newM.shellScroll)
	}
	for i := 0; i < 20; i++ {
		newM, _ = newM.Update(up)
	}
	if newM.shellScroll != newM.shellBack {
		t.Errorf("wheeling past the top: scroll = %d, want clamped to back %d", newM.shellScroll, newM.shellBack)
	}

	down := tea.MouseWheelMsg{X: 120, Y: 10, Button: tea.MouseWheelDown}
	for i := 0; i < 20; i++ {
		newM, _ = newM.Update(down)
	}
	if newM.shellScroll != 0 {
		t.Errorf("wheeling past the bottom: scroll = %d, want 0", newM.shellScroll)
	}
}

// Output arriving while scrolled up grows the scroll offset with the
// scrollback, so the rows in view stay put.
func TestNewOutputPinsTheScrolledViewport(t *testing.T) {
	m := scrolledShellModel()
	m.shellScroll = 5
	m.shellBack = 10

	msg := shellScreenMsg(m, 5, 12, "line a", "line b")
	newM, _ := m.Update(msg)
	if newM.shellScroll != 7 {
		t.Errorf("scroll = %d after the scrollback grew 10 -> 12, want 7", newM.shellScroll)
	}
	if newM.shellBack != 12 {
		t.Errorf("back = %d, want 12", newM.shellBack)
	}
	if len(newM.shellLines) != 2 || newM.shellLines[0] != "line a" {
		t.Errorf("lines = %v, want the render that answered the asked offset", newM.shellLines)
	}
}

// At the bottom the viewport follows the live screen; no pinning applies.
func TestTheBottomFollowsWithoutPinning(t *testing.T) {
	m := scrolledShellModel()
	m.shellBack = 10

	newM, _ := m.Update(shellScreenMsg(m, 0, 15, "live"))
	if newM.shellScroll != 0 {
		t.Errorf("scroll = %d at the bottom, want 0", newM.shellScroll)
	}
	if newM.shellBack != 15 {
		t.Errorf("back = %d, want 15", newM.shellBack)
	}
}

// A render that answered an offset the user has since left is stale: the
// screen keeps what it had.
func TestAStaleRenderDoesNotReplaceTheScreen(t *testing.T) {
	m := scrolledShellModel()
	m.shellScroll = 6
	m.shellBack = 10
	before := m.shellLines

	newM, _ := m.Update(shellScreenMsg(m, 3, 10, "stale rows"))
	if strings.Join(newM.shellLines, "|") != strings.Join(before, "|") {
		t.Errorf("lines = %v, want the screen untouched by the stale render", newM.shellLines)
	}
}

// Typing snaps the viewport back to the live screen.
func TestTypingSnapsTheShellToTheBottom(t *testing.T) {
	m := scrolledShellModel()
	m.shellScroll = 8

	newM, _ := m.updateShellKeys(tea.KeyPressMsg{Code: 'a', Text: "a"})
	if newM.shellScroll != 0 {
		t.Errorf("scroll = %d after typing, want 0", newM.shellScroll)
	}
	if len(newM.pending) != 0 || !newM.sending {
		t.Errorf("pending %v sending %v, want the typed key draining", newM.pending, newM.sending)
	}
}

// The scrolled-back indicator names how far the viewport is from the bottom.
func TestTheScrolledIndicatorIsOnScreen(t *testing.T) {
	m := scrolledShellModel()
	m.shellScroll = 7
	if view := m.View(); !strings.Contains(view, "7 lines back") {
		t.Errorf("no scroll indicator in:\n%s", view)
	}
	m.shellScroll = 0
	if view := m.View(); strings.Contains(view, "lines back") {
		t.Errorf("indicator still on screen at the bottom:\n%s", view)
	}
}

// The next poll after a scroll carries the new offset to the services.
func TestTheNextPollCarriesTheScrollOffset(t *testing.T) {
	m := scrolledShellModel()
	m.watchingShell = false
	m.shellScroll = 4

	cmd := m.watchShell()
	if cmd == nil {
		t.Fatal("no watch command")
	}
	msg := cmd()
	sm, ok := msg.(shellMsg)
	if !ok {
		t.Fatalf("watch answered %T, want shellMsg", msg)
	}
	if sm.scroll != 4 {
		t.Errorf("the poll carried scroll %d, want 4", sm.scroll)
	}
}
