package session

import (
	"fmt"
	"strings"
	"testing"

	"github.com/charmbracelet/x/vt"
)

// filledEmulator is a small screen whose output has already scrolled lines
// into its scrollback: 9 lines into a 10x4 screen, so line1..line5 have
// scrolled off the top and the last lines are live (the tests account for
// the final newline scrolling one more).
func filledEmulator(t *testing.T) *vt.Emulator {
	t.Helper()
	e := vt.NewEmulator(10, 4)
	e.SetScrollbackSize(100)
	for i := 1; i <= 9; i++ {
		if _, err := fmt.Fprintf(e, "line%d\r\n", i); err != nil {
			t.Fatal(err)
		}
	}
	return e
}

func plainRows(view View) []string {
	out := make([]string, len(view.Lines))
	for i, l := range view.Lines {
		out[i] = strings.TrimRight(stripSGR(l), " ")
	}
	return out
}

func stripSGR(s string) string {
	for {
		i := strings.Index(s, "\x1b[")
		if i < 0 {
			return s
		}
		j := strings.IndexByte(s[i:], 'm')
		if j < 0 {
			return s
		}
		s = s[:i] + s[i+j+1:]
	}
}

func TestTheViewportIsTheLiveScreenUntilScrolled(t *testing.T) {
	e := filledEmulator(t) // 5 lines scroll off, 4 rows live
	if e.ScrollbackLen() == 0 {
		t.Fatal("no scrollback accumulated")
	}
	live := plainRows(viewport(e, 4, 0))
	// The newline after line9 scrolls line6 off too, so the live screen is
	// line7..line9 and the row the cursor sits on.
	want := []string{"line7", "line8", "line9", ""}
	if strings.Join(live, "|") != strings.Join(want, "|") {
		t.Errorf("scroll 0 = %v, want the live screen %v", live, want)
	}

	scrolled := plainRows(viewport(e, 4, 2))
	want = []string{"line5", "line6", "line7", "line8"}
	if strings.Join(scrolled, "|") != strings.Join(want, "|") {
		t.Errorf("scroll 2 = %v, want %v", scrolled, want)
	}

	top := plainRows(viewport(e, 4, e.ScrollbackLen()))
	if !strings.HasPrefix(strings.Join(top, "|"), "line1|") {
		t.Errorf("scrolled to the top = %v, want the first lines", top)
	}

	if got := plainRows(viewport(e, 4, 999)); strings.Join(got, "|") != strings.Join(top, "|") {
		t.Errorf("scroll past the top = %v, want clamped to %v", got, top)
	}
}

func TestTheViewportKeepsColorsInScrollback(t *testing.T) {
	e := vt.NewEmulator(10, 2)
	e.SetScrollbackSize(100)
	if _, err := e.WriteString("\x1b[31mred\x1b[0m\r\n"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.WriteString("push1\r\npush2\r\n"); err != nil { // scrolls "red" off the top
		t.Fatal(err)
	}
	view := viewport(e, 2, 2)
	if len(view.Lines) == 0 || !strings.Contains(view.Lines[0], "\x1b[31m") {
		t.Errorf("the scrolled-off line lost its color: %q", view.Lines)
	}
	if view.Back == 0 {
		t.Error("Back = 0 with a line in scrollback")
	}
}

// The viewport reports where the cursor sits within it — after typing,
// after a cursor move, and scrolled — and whether the program hid it.
func TestTheViewportReportsTheCursor(t *testing.T) {
	e := vt.NewEmulator(10, 3)
	if _, err := e.WriteString("hi"); err != nil {
		t.Fatal(err)
	}
	view := viewport(e, 3, 0)
	if view.CursorX != 2 || view.CursorY != 0 || view.CursorHidden {
		t.Errorf("after %q: cursor = (%d,%d hidden=%t), want (2,0 visible)", "hi", view.CursorX, view.CursorY, view.CursorHidden)
	}
	if _, err := e.WriteString("\x1b[2;5H"); err != nil { // row 2, column 5 (1-based)
		t.Fatal(err)
	}
	view = viewport(e, 3, 0)
	if view.CursorX != 4 || view.CursorY != 1 {
		t.Errorf("after CUP: cursor = (%d,%d), want (4,1)", view.CursorX, view.CursorY)
	}
	if _, err := e.WriteString("\x1b[?25l"); err != nil { // hide the cursor
		t.Fatal(err)
	}
	if view := viewport(e, 3, 0); !view.CursorHidden {
		t.Error("a hidden cursor must report CursorHidden")
	}

	filled := filledEmulator(t) // cursor on the last live row
	if view := viewport(filled, 4, 0); view.CursorY != 3 {
		t.Errorf("live cursor row = %d, want 3", view.CursorY)
	}
	if view := viewport(filled, 4, 2); view.CursorY != 5 {
		t.Errorf("scrolled cursor row = %d, want 5 (below the viewport)", view.CursorY)
	}
}

func TestScrollingDoesNotWaitForOutput(t *testing.T) {
	v := &viewer{screen: filledEmulator(t)}
	if !v.scrollChanged(3) {
		t.Fatal("a new scroll offset must render at once")
	}
	v.lastScroll = 3
	if v.scrollChanged(3) {
		t.Fatal("the answered offset must wait for output again")
	}
	if !v.scrollChanged(0) {
		t.Fatal("scrolling back to the bottom must render at once")
	}
}

// A zero-wait scroll probe asks for the current viewport at once, even when
// the server last answered the same scroll offset (e.g. after a long poll or
// dropped render), so probes never spin returning empty views.
func TestZeroWaitProbeAlwaysRendersAtSameScroll(t *testing.T) {
	const pod = "zero-wait-probe-test"
	v := &viewer{
		term:       "t1",
		dirty:      make(chan struct{}, 1),
		done:       make(chan struct{}),
		screen:     filledEmulator(t),
		lastScroll: 2,
	}
	c := &podConn{
		pod:      pod,
		done:     make(chan struct{}),
		channels: map[uint32]*viewer{1: v},
		viewers:  map[string]*viewer{viewerKey("t1", "v1"): v},
	}
	conns.Lock()
	conns.byPod[pod] = c
	conns.Unlock()
	t.Cleanup(func() {
		conns.Lock()
		delete(conns.byPod, pod)
		conns.Unlock()
	})

	view, err := WatchScreenFor(Watch{Pod: pod, Term: "t1", Viewer: "v1", W: 10, H: 4, Wait: 0, Scroll: 2})
	if err != nil {
		t.Fatalf("WatchScreenFor(wait=0): %v", err)
	}
	if len(view.Lines) != 4 || view.Back == 0 {
		t.Errorf("zero-wait probe returned empty view (lines=%d back=%d), want rendered viewport", len(view.Lines), view.Back)
	}
}
