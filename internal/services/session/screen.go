package session

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/charmbracelet/x/vt"
)

// View is what a terminal shows one viewer: the rows of its viewport, and how
// many scrollback lines lie above the live screen. Nil Lines mean nothing
// changed before the wait elapsed. CursorX/CursorY is where the terminal's
// cursor sits within the viewport (0-based), even when nothing changed;
// CursorHidden says the program hid it.
type View struct {
	Lines        []string
	Back         int
	CursorX      int
	CursorY      int
	CursorHidden bool
}

// WatchScreen waits for output on one terminal inside pod, then renders the
// viewer's terminal screen. A nil screen means nothing changed before wait
// elapsed.
func WatchScreen(pod, term string, w, h int, resize bool, wait time.Duration) ([]string, error) {
	view, err := WatchScreenFor(Watch{Pod: pod, Term: term, W: w, H: h, Resize: resize, Wait: wait})
	return view.Lines, err
}

// Watch is what one viewer asks of a terminal's screen. Each Viewer sees its
// own changes, so frontends on different machines can watch the same terminal,
// each at its own size; "" is the shared viewer that input goes through.
// Scroll is how many lines back from the live screen's bottom the viewport
// sits: 0 is the live screen, like a terminal's own scrollbar.
type Watch struct {
	Pod, Term, Viewer string
	W, H              int
	Resize            bool
	Wait              time.Duration
	Scroll            int
}

// WatchScreenFor is WatchScreen for one viewer among several.
func WatchScreenFor(r Watch) (View, error) {
	pod, term, who, w, h, resize, wait := r.Pod, r.Term, r.Viewer, r.W, r.H, r.Resize, r.Wait
	scroll := max(0, r.Scroll)
	if w < 1 || h < 1 || w > 65535 || h > 65535 {
		return View{}, fmt.Errorf("invalid terminal size %dx%d", w, h)
	}
	v, err := getViewerAs(pod, term, who, w, h)
	if err != nil {
		return View{}, err
	}
	if resize {
		if err := v.resize(w, h); err != nil {
			return View{}, err
		}
	} else if wait > 0 && !v.scrollChanged(scroll) {
		changed, err := v.awaitChange(wait)
		if err != nil || !changed {
			x, y, hidden := v.cursorAt(scroll)
			return View{CursorX: x, CursorY: y, CursorHidden: hidden}, err
		}
	}
	v.screenMu.Lock()
	defer v.screenMu.Unlock()
	v.lastScroll = scroll
	return viewport(v.screen, h, scroll), nil
}

// awaitChange waits up to wait for the terminal to change.
func (v *viewer) awaitChange(wait time.Duration) (bool, error) {
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-v.dirty:
		return true, nil
	case <-v.done:
		return false, errors.New("hc viewer closed")
	case <-timer.C:
		return false, nil
	}
}

// scrollChanged reports whether scroll differs from what the last render
// answered. A changed scroll must render at once: the viewport moved even
// when the terminal did not.
func (v *viewer) scrollChanged(scroll int) bool {
	v.screenMu.Lock()
	defer v.screenMu.Unlock()
	return v.lastScroll != scroll
}

// cursorAt is the terminal cursor's viewport coordinates at scroll, and
// whether the program hid it.
func (v *viewer) cursorAt(scroll int) (x, y int, hidden bool) {
	v.screenMu.Lock()
	defer v.screenMu.Unlock()
	return cursorOf(v.screen, scroll)
}

// cursorOf is cursorAt for a bare emulator: the cursor's document row
// (scrollback plus its live row) mapped into the viewport at scroll.
func cursorOf(screen *vt.Emulator, scroll int) (x, y int, hidden bool) {
	back := screen.ScrollbackLen()
	scroll = min(scroll, back)
	pos := screen.CursorPosition()
	return pos.X, pos.Y + scroll, screen.CursorHidden()
}

// viewport renders the rows scroll lines back from the bottom of the
// terminal's document — its scrollback, then its live rows — keeping the
// styles of each. scroll 0 is exactly the live screen.
func viewport(screen *vt.Emulator, h, scroll int) View {
	back := screen.ScrollbackLen()
	scroll = min(scroll, back)
	rows := strings.Split(screen.Render(), "\n")
	end := back + h - scroll // one past the viewport's last document row
	start := end - h
	lines := make([]string, 0, end-start)
	for i := start; i < end; i++ {
		if i < back {
			lines = append(lines, screen.Scrollback().Line(i).Render())
		} else if row := i - back; row < len(rows) {
			lines = append(lines, rows[row])
		} else {
			lines = append(lines, "")
		}
	}
	x, y, hidden := cursorOf(screen, scroll)
	return View{Lines: lines, Back: back, CursorX: x, CursorY: y, CursorHidden: hidden}
}
