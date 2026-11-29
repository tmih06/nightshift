package dashboard

import (
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	ghtheme "github.com/tmih06/nightshift/internal/ghdash/tui/theme"
)

func scrolledShellModel() model {
	m := shellModel(140)
	m.focus = focusShell
	m.shellBack = 20
	m.shellW, m.shellH = 80, 20
	m.watchingShell = true // the continuous poll is in flight
	return m
}

func shellScreenMsg(m model, scroll, back int, lines ...string) shellMsg {
	return shellMsg{pod: m.shellPod, term: m.activeTerm(m.shellPod), scroll: scroll, back: back, lines: lines}
}

// The wheel pins the viewport to an absolute document row and asks for it at
// once, instead of waiting out the long poll.
func TestTheWheelPinsTheViewportToRows(t *testing.T) {
	m := scrolledShellModel()

	up := tea.MouseWheelMsg{X: 120, Y: 10, Button: tea.MouseWheelUp}
	newM, cmd := m.Update(up)
	if !newM.shellPinned || newM.shellPin != 17 {
		t.Errorf("one wheel up: pinned %v pin %d, want pinned at 20-3 = 17", newM.shellPinned, newM.shellPin)
	}
	if cmd == nil {
		t.Error("the wheel fired no scroll probe: scrolling would wait for the long poll")
	}
	if !newM.scrollProbing {
		t.Error("no probe in flight after the wheel")
	}
	for i := 0; i < 20; i++ {
		newM, _ = newM.Update(up)
	}
	if !newM.shellPinned || newM.shellPin != 0 {
		t.Errorf("wheeling past the top: pinned %v pin %d, want clamped to row 0", newM.shellPinned, newM.shellPin)
	}

	down := tea.MouseWheelMsg{X: 120, Y: 10, Button: tea.MouseWheelDown}
	for i := 0; i < 20; i++ {
		newM, _ = newM.Update(down)
	}
	if newM.shellPinned {
		t.Errorf("wheeling to the bottom: pin = %d, want following the live screen", newM.shellPin)
	}
}

// Output arriving while pinned leaves the rows on screen alone: the pin is
// absolute, so the document growing below the viewport moves nothing, and
// the render that answer carries other rows is dropped instead of flickering.
func TestOutputBelowThePinMovesNothing(t *testing.T) {
	m := scrolledShellModel()
	m.shellPinned, m.shellPin = true, 5
	m.shellShownPin = 5
	m.shellBack = 10
	before := m.shellLines

	// The long poll answers scroll 5 under a grown scrollback: rows [7, ...)
	// where the pin wants rows [5, ...). Applying them would jump the view.
	newM, _ := m.Update(shellScreenMsg(m, 5, 12, "shifted rows"))
	if strings.Join(newM.shellLines, "|") != strings.Join(before, "|") {
		t.Errorf("lines = %v, want the pinned rows left alone", newM.shellLines)
	}
	if newM.shellPin != 5 {
		t.Errorf("pin = %d, want 5: pins do not drift", newM.shellPin)
	}
	if newM.shellBack != 12 {
		t.Errorf("back = %d, want 12 tracked", newM.shellBack)
	}
	if got := newM.shellScrollFor(); got != 7 {
		t.Errorf("scroll to ask for = %d, want 12-5 = 7: growth derives it", got)
	}
}

// At the bottom the viewport follows the live screen: growth applies as it
// comes.
func TestTheBottomFollowsTheLiveScreen(t *testing.T) {
	m := scrolledShellModel()
	m.shellBack = 10

	newM, _ := m.Update(shellScreenMsg(m, 0, 15, "live"))
	if newM.shellPinned {
		t.Errorf("pin = %d at the bottom, want following", newM.shellPin)
	}
	if len(newM.shellLines) != 1 || newM.shellLines[0] != "live" {
		t.Errorf("lines = %v, want the live rows applied", newM.shellLines)
	}
	if newM.shellScrollFor() != 0 {
		t.Errorf("scroll to ask for = %d, want 0 while following", newM.shellScrollFor())
	}
}

// A render answering exactly the pin's rows applies.
func TestARenderAtThePinApplies(t *testing.T) {
	m := scrolledShellModel()
	m.shellPinned, m.shellPin = true, 5
	m.shellBack = 12

	// Rows [7, ...) under back 12 are scroll 7: exactly the pin.
	newM, _ := m.Update(shellScreenMsg(m, 7, 12, "pin row", "next"))
	if len(newM.shellLines) != 2 || newM.shellLines[0] != "pin row" {
		t.Errorf("lines = %v, want the pin's rows applied", newM.shellLines)
	}
	if newM.shellShownPin != 5 {
		t.Errorf("shown pin = %d, want 5", newM.shellShownPin)
	}
}

// Typing snaps the viewport back to following the live screen.
func TestTypingSnapsTheShellToTheBottom(t *testing.T) {
	m := scrolledShellModel()
	m.shellPinned, m.shellPin = true, 8

	newM, _ := m.updateShellKeys(tea.KeyPressMsg{Code: 'a', Text: "a"})
	if newM.shellPinned {
		t.Errorf("pin = %d after typing, want following", newM.shellPin)
	}
	if len(newM.pending) != 0 || !newM.sending {
		t.Errorf("pending %v sending %v, want the typed key draining", newM.pending, newM.sending)
	}
}

// The scrolled-back indicator names how far the viewport is from the bottom.
func TestTheScrolledIndicatorIsOnScreen(t *testing.T) {
	m := scrolledShellModel()
	m.shellPinned, m.shellPin = true, 13 // back 20, so 7 lines back
	if view := m.View(); !strings.Contains(view, "7 lines back") {
		t.Errorf("no scroll indicator in:\n%s", view)
	}
	m.shellPinned = false
	if view := m.View(); strings.Contains(view, "lines back") {
		t.Errorf("indicator still on screen at the bottom:\n%s", view)
	}
}

// The probe fires while the screen does not show what the scroll state
// wants, and stops once a fresh render lands.
func TestTheProbeConvergesOnThePin(t *testing.T) {
	m := scrolledShellModel()
	m.shellPinned, m.shellPin = true, 5
	m.shellNeedRender = true
	m.scrollProbing = false

	cmd := m.watchScrollProbe()
	if cmd == nil {
		t.Fatal("no probe while the pin is not on screen")
	}
	if !m.scrollProbing {
		t.Error("probe did not mark itself in flight")
	}

	m.scrollProbing = false
	m.shellNeedRender = false
	if cmd := m.watchScrollProbe(); cmd != nil {
		t.Error("probe kept firing after the screen caught up")
	}
}

// The snap back to the bottom on input fetches the live screen at once
// instead of waiting out the long poll.
func TestTheSnapToTheBottomProbesAtOnce(t *testing.T) {
	m := scrolledShellModel()
	m.shellPinned, m.shellPin = true, 8
	m.shellNeedRender = false

	newM, _ := m.updateShellKeys(tea.KeyPressMsg{Code: 'a', Text: "a"})
	if !newM.shellNeedRender {
		t.Error("the snap did not mark the screen as needing the live rows")
	}
	// Already following: typing again does not re-probe.
	newM.shellNeedRender = false
	followM, _ := newM.updateShellKeys(tea.KeyPressMsg{Code: 'b', Text: "b"})
	if followM.shellNeedRender {
		t.Error("typing while already at the bottom asked for a render again")
	}
}

// A fresh render clears the need flag; a stale one keeps it.
func TestAFreshRenderClearsTheNeedFlag(t *testing.T) {
	m := scrolledShellModel()
	m.shellPinned, m.shellPin = true, 5
	m.shellBack = 12
	m.shellNeedRender = true

	newM, _ := m.Update(shellScreenMsg(m, 7, 12, "pin row")) // rows [5, ...): the pin
	if newM.shellNeedRender {
		t.Error("the pin's render did not clear the need flag")
	}

	m.shellNeedRender = true
	newM, _ = m.Update(shellScreenMsg(m, 2, 12, "other rows")) // rows [10, ...): not the pin
	if !newM.shellNeedRender {
		t.Error("a stale render cleared the need flag")
	}
}

// The long poll carries the pin's derived offset too.
func TestTheNextPollCarriesTheScrollOffset(t *testing.T) {
	m := scrolledShellModel()
	m.watchingShell = false
	m.shellPinned, m.shellPin = true, 14 // back 20, so scroll 6

	cmd := m.watchShell()
	if cmd == nil {
		t.Fatal("no watch command")
	}
	msg := cmd()
	sm, ok := msg.(shellMsg)
	if !ok {
		t.Fatalf("watch answered %T, want shellMsg", msg)
	}
	if sm.scroll != 6 {
		t.Errorf("the poll carried scroll %d, want 6", sm.scroll)
	}
}

// While pinned and converged, a stream of output must not fire probes: the
// pinned rows are static, so nothing needs re-rendering.
func TestNoProbeStormWhilePinned(t *testing.T) {
	m := scrolledShellModel()
	m.shellPinned, m.shellPin = true, 5
	m.shellShownPin = 5
	m.shellNeedRender = false
	m.shellBack = 10

	for i := 0; i < 20; i++ {
		newM, _ := m.Update(shellScreenMsg(m, 5, 10+i, "shifted"))
		if newM.scrollProbing {
			t.Fatal("a probe fired while converged and pinned")
		}
		m = newM
	}
	if m.shellNeedRender {
		t.Error("need render set while converged")
	}
}

// A burst of wheel ticks moves the pin once per tick but keeps one probe in
// flight; the answer that lands carries the latest pin.
func TestProbesCoalesceWheelBursts(t *testing.T) {
	m := scrolledShellModel()
	up := tea.MouseWheelMsg{X: 120, Y: 10, Button: tea.MouseWheelUp}

	newM, _ := m.Update(up)
	if !newM.scrollProbing {
		t.Fatal("first wheel fired no probe")
	}
	for i := 0; i < 9; i++ {
		newM, _ = newM.Update(up)
	}
	if newM.shellPin != 0 {
		t.Errorf("pin = %d after a burst, want clamped 0", newM.shellPin)
	}
	if !newM.scrollProbing {
		t.Error("the probe did not survive the burst")
	}
}

// A fresh model follows the live screen, so the first wheel up pins rows:
// the zero value must be the follow state, or wheel-up clamps to the pin it
// already holds and scrolling never moves (the sentinel -1 bug).
func TestAFreshShellFollowsAndScrolls(t *testing.T) {
	m := New(*ghtheme.DefaultTheme, &fakeAPI{})
	m.width, m.height = 140, 30
	m.loaded = true
	m.selected = "agent-pool-bkl2p"
	m.boxes = testBoxes()
	m.sessions["agent-pool-bkl2p"] = true
	m.focus = focusShell
	if m.shellPinned {
		t.Fatal("a fresh shell is pinned, want following the live screen")
	}
	m.shellBack = 20
	m.shellW, m.shellH = 80, 20 // set once the first screen read sizes the terminal
	newM, cmd := m.Update(tea.MouseWheelMsg{X: 120, Y: 10, Button: tea.MouseWheelUp})
	if !newM.shellPinned || newM.shellPin != 17 {
		t.Errorf("first wheel up on a fresh shell: pinned %v pin %d, want pinned at 17", newM.shellPinned, newM.shellPin)
	}
	if cmd == nil {
		t.Error("first wheel up fired no probe")
	}
}
