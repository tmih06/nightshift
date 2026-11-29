package session

import (
	"fmt"
	"strings"
	"testing"

	"github.com/charmbracelet/x/vt"
)

// filledEmulator is a small screen whose output has already scrolled lines
// into its scrollback: back1..backN off the top, live1.. on screen.
func filledEmulator(t *testing.T, w, h, lines int) *vt.Emulator {
	t.Helper()
	e := vt.NewEmulator(w, h)
	e.SetScrollbackSize(100)
	for i := 1; i <= lines; i++ {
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
	e := filledEmulator(t, 10, 4, 9) // 5 lines scroll off, 4 rows live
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

func TestScrollingDoesNotWaitForOutput(t *testing.T) {
	v := &viewer{screen: filledEmulator(t, 10, 4, 9)}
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
