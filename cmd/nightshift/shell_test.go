package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/tmih06/nightshift/api/client"
	v1 "github.com/tmih06/nightshift/api/v1"
	"github.com/tmih06/nightshift/internal/sandbox/provider"
)

func TestShellKeyFromTea(t *testing.T) {
	for name, tc := range map[string]struct {
		msg  tea.KeyPressMsg
		want v1.Key
	}{
		"text":      {tea.KeyPressMsg{Code: 'a', Text: "a"}, v1.Key{Text: "a"}},
		"enter":     {tea.KeyPressMsg{Code: tea.KeyEnter}, v1.Key{Name: "Enter"}},
		"ctrl+c":    {tea.KeyPressMsg{Code: 'c', Mod: tea.ModCtrl}, v1.Key{Name: "C-c"}},
		"up":        {tea.KeyPressMsg{Code: tea.KeyUp}, v1.Key{Name: "Up"}},
		"backspace": {tea.KeyPressMsg{Code: tea.KeyBackspace}, v1.Key{Name: "BSpace"}},
		"tab":       {tea.KeyPressMsg{Code: tea.KeyTab}, v1.Key{Name: "Tab"}},
		"shift+tab": {tea.KeyPressMsg{Code: tea.KeyTab, Mod: tea.ModShift}, v1.Key{Name: "BTab"}},
	} {
		got, ok := shellKeyFromTea(tc.msg)
		if !ok || got != tc.want {
			t.Errorf("%s: key = %+v, %v; want %+v", name, got, ok, tc.want)
		}
	}
}

// fakeShellAPI is a terminal that shows one screen and records its keys.
type fakeShellAPI struct {
	screen     v1.Screen
	resizes    []bool
	cols       []int
	rows       []int
	inputs     [][]v1.Key
	inputAddrs []string
	terms      []v1.Terminal
	opened     []v1.TerminalRequest
	closed     []string
}

func (f *fakeShellAPI) Screen(_ context.Context, r client.ScreenRequest) (v1.Screen, error) {
	f.resizes = append(f.resizes, r.Resize)
	f.cols = append(f.cols, r.Cols)
	f.rows = append(f.rows, r.Rows)
	return f.screen, nil
}

func (f *fakeShellAPI) Input(_ context.Context, _, addr string, keys []v1.Key) error {
	f.inputs = append(f.inputs, append([]v1.Key(nil), keys...))
	f.inputAddrs = append(f.inputAddrs, addr)
	return nil
}

func (f *fakeShellAPI) Terminals(context.Context, string) ([]v1.Terminal, error) {
	return f.terms, nil
}

func (f *fakeShellAPI) OpenTerminal(_ context.Context, _ string, req v1.TerminalRequest) (v1.Terminal, error) {
	f.opened = append(f.opened, req)
	term := v1.Terminal{Address: "t9", Label: "new"}
	f.terms = append(f.terms, term)
	return term, nil
}

func (f *fakeShellAPI) CloseTerminal(_ context.Context, _, addr string) error {
	f.closed = append(f.closed, addr)
	for i := range f.terms {
		if f.terms[i].Address == addr {
			f.terms = slices.Delete(f.terms, i, i+1)
			break
		}
	}
	return nil
}

// asShell unwraps an Update result as the shell model.
func asShell(t *testing.T, next tea.Model) *shellModel {
	t.Helper()
	m, ok := next.(*shellModel)
	if !ok {
		t.Fatalf("model = %T, want *shellModel", next)
	}
	return m
}

// The attached shell draws the sandbox screen at this client's size (the
// first fetch resizes), forwards keys in the order they were typed even
// while a send is in flight, and ends when its terminal is gone.
func TestShellModelDrawsForwardsInOrderAndEnds(t *testing.T) {
	fake := &fakeShellAPI{
		screen: v1.Screen{Changed: true, Lines: []string{"$ hello"}},
		terms:  []v1.Terminal{{Address: "t1"}},
	}
	m := &shellModel{api: fake, sandbox: "sbx-1", addr: "t1"}

	next, cmd := m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	m = asShell(t, next)
	if cmd == nil {
		t.Fatal("sizing issued no screen fetch")
	}
	next, _ = m.Update(cmd())
	m = asShell(t, next)
	if !strings.Contains(m.View().Content, "$ hello") {
		t.Errorf("view = %q, want the sandbox screen", m.View().Content)
	}
	if len(fake.resizes) != 1 || !fake.resizes[0] {
		t.Errorf("resize flags = %v, want the first fetch to resize", fake.resizes)
	}

	// Two keys typed while the first send is still in flight.
	next, first := m.Update(tea.KeyPressMsg{Code: 'x', Text: "x"})
	m = asShell(t, next)
	next, second := m.Update(tea.KeyPressMsg{Code: 'y', Text: "y"})
	m = asShell(t, next)
	if first == nil {
		t.Fatal("the first key issued no send")
	}
	if second != nil {
		t.Fatal("a second send started while one was in flight")
	}
	next, cmd = m.Update(first())
	m = asShell(t, next)
	if cmd == nil {
		t.Fatal("the queued key was never sent")
	}
	next, _ = m.Update(cmd())
	m = asShell(t, next)
	var sent strings.Builder
	for _, batch := range fake.inputs {
		for _, k := range batch {
			sent.WriteString(k.Text)
		}
	}
	gotText := sent.String()
	if gotText != "xy" {
		t.Errorf("sent keys = %q (%v), want xy in order", gotText, fake.inputs)
	}

	// Our window is gone but another stands: the shell moves to it.
	next, cmd = m.Update(shellTermsMsg{terms: []v1.Terminal{{Address: "t2"}}})
	m = asShell(t, next)
	if m.addr != "t2" || cmd == nil {
		t.Fatalf("addr = %q, want a switch to t2", m.addr)
	}

	// No window stands: the session ended.
	next, cmd = m.Update(shellTermsMsg{})
	m = asShell(t, next)
	if cmd == nil || !m.ended {
		t.Fatal("an empty terminal list did not end the session")
	}
}

// The tab bar names every window with the active one marked. Ctrl+b arms
// the Herdr chords: a digit jumps tabs, c opens a window (inheriting the
// active one's directory), x closes the active one onto the next, z
// zooms, ctrl+b again is a literal ctrl+b, and q detaches. An unknown
// chord is swallowed and the prefix clears.
func TestShellTabsSwitchOpenCloseDetach(t *testing.T) {
	fake := &fakeShellAPI{terms: []v1.Terminal{
		{Address: "t1", Label: "bash"},
		{Address: "t2", Label: "vim"},
	}}
	m := &shellModel{api: fake, sandbox: "sbx-1", addr: "t1", tabs: fake.terms, cols: 120, rows: 24}

	bar := strings.Split(m.View().Content, "\n")[0]
	if !strings.Contains(bar, "bash") || !strings.Contains(bar, "vim") || !strings.Contains(bar, " + ") {
		t.Errorf("tab bar = %q, want both windows and the +", bar)
	}
	if !strings.Contains(bar, "\x1b[1;7m") {
		t.Errorf("tab bar = %q, want the active tab marked", bar)
	}
	if !strings.Contains(bar, "ctrl+b") {
		t.Errorf("tab bar = %q, want the prefix hint", bar)
	}

	prefix := func(m *shellModel) *shellModel {
		next, _ := m.Update(tea.KeyPressMsg{Code: 'b', Mod: tea.ModCtrl})
		return asShell(t, next)
	}
	press := func(m *shellModel, code rune) (*shellModel, tea.Cmd) {
		next, cmd := m.Update(tea.KeyPressMsg{Code: code})
		return asShell(t, next), cmd
	}

	m = prefix(m)
	var cmd tea.Cmd
	m, cmd = press(m, '2')
	if m.addr != "t2" || cmd == nil {
		t.Fatalf("ctrl+b 2: addr = %q, want t2", m.addr)
	}

	m = prefix(m)
	m, cmd = press(m, 'c')
	if cmd == nil {
		t.Fatal("ctrl+b c issued no open")
	}
	next, _ := m.Update(cmd())
	m = asShell(t, next)
	if m.addr != "t9" || len(fake.opened) != 1 || fake.opened[0].From != "t2" {
		t.Fatalf("ctrl+b c: addr=%q opened=%+v, want t9 opened from t2", m.addr, fake.opened)
	}

	m = prefix(m)
	m, cmd = press(m, 'x')
	if cmd == nil {
		t.Fatal("ctrl+b x issued no close")
	}
	next, _ = m.Update(cmd())
	m = asShell(t, next)
	if len(fake.closed) != 1 || fake.closed[0] != "t9" || m.addr != "t1" {
		t.Fatalf("ctrl+b x: closed=%v addr=%q, want t9 closed onto t1", fake.closed, m.addr)
	}

	// ctrl+b ctrl+b is a literal ctrl+b for the program inside.
	m = prefix(m)
	next, cmd = m.Update(tea.KeyPressMsg{Code: 'b', Mod: tea.ModCtrl})
	m = asShell(t, next)
	if cmd == nil {
		t.Fatal("ctrl+b ctrl+b issued no key")
	}
	next, _ = m.Update(cmd())
	m = asShell(t, next)
	if len(fake.inputs) != 1 || len(fake.inputs[0]) != 1 || fake.inputs[0][0].Name != "C-b" {
		t.Fatalf("literal ctrl+b: inputs = %v, want one C-b key", fake.inputs)
	}

	// Zoom hides the tab bar; zooming again brings it back.
	m = prefix(m)
	m, _ = press(m, 'z')
	if !m.zoomed || strings.Contains(strings.Split(m.View().Content, "\n")[0], "bash") {
		t.Fatal("ctrl+b z did not zoom")
	}
	m = prefix(m)
	m, _ = press(m, 'z')
	if m.zoomed {
		t.Fatal("ctrl+b z did not unzoom")
	}

	// An unknown chord is swallowed and clears the prefix.
	m = prefix(m)
	m, cmd = press(m, '?')
	if cmd != nil {
		t.Fatal("an unknown chord reached the terminal")
	}
	next, cmd = m.Update(tea.KeyPressMsg{Code: 'a', Text: "a"})
	m = asShell(t, next)
	if cmd == nil {
		t.Fatal("the key after an unknown chord did not reach the terminal")
	}

	m = prefix(m)
	m, cmd = press(m, 'q')
	if !m.detached || cmd == nil {
		t.Fatal("ctrl+b q did not detach")
	}
}

// A sibling window's screen is prefetched in the background (attaching
// its viewer early), so switching to it shows its last screen at once
// while the fresh fetch lands.
func TestShellPrefetchCachesSiblingScreens(t *testing.T) {
	fake := &fakeShellAPI{
		screen: v1.Screen{Changed: true, Lines: []string{"$ sibling"}},
		terms: []v1.Terminal{
			{Address: "t1", Label: "bash"},
			{Address: "t2", Label: "vim"},
		},
	}
	m := &shellModel{api: fake, sandbox: "sbx-1", addr: "t1", tabs: fake.terms, cols: 120, rows: 24}

	cmd := m.prefetchCmd("t2")
	if cmd == nil {
		t.Fatal("no prefetch issued")
	}
	next, _ := m.Update(cmd())
	m = asShell(t, next)
	if got := m.cache["t2"]; len(got) != 1 || got[0] != "$ sibling" {
		t.Fatalf("cache[t2] = %v, want the prefetched screen", got)
	}

	if cmd := m.prefetchCmds(); cmd != nil {
		t.Error("prefetch re-issued for an already-cached window")
	}

	next, _ = m.selectAddr("t2")
	m = asShell(t, next)
	if len(m.lines) != 1 || m.lines[0] != "$ sibling" {
		t.Errorf("switch lines = %v, want the cached sibling screen at once", m.lines)
	}
}

// While ctrl+b is armed the hint on the tab bar is reversed, so the next
// key's audience is visible — as a compact marker when the full hint does
// not fit, and at the head of the screen when zoomed (no tab bar there).
func TestShellPrefixHighlightShowsWhenArmed(t *testing.T) {
	m := &shellModel{
		sandbox: "sbx-1", addr: "t1",
		tabs: []v1.Terminal{{Address: "t1", Label: "bash"}},
		cols: 120, rows: 24,
	}
	if strings.Contains(m.View().Content, "\x1b[1;7mctrl+b") {
		t.Fatal("the hint is highlighted before the prefix is armed")
	}
	m.prefix = true
	if !strings.Contains(m.View().Content, "\x1b[1;7mctrl+b: c new") {
		t.Errorf("armed: content = %q, want the reversed hint", m.View().Content)
	}
	m.cols = 20
	if !strings.Contains(m.View().Content, "\x1b[1;7mctrl+b\x1b[0m") {
		t.Errorf("armed narrow: content = %q, want the compact reversed marker", m.View().Content)
	}
	m.cols = 120
	m.zoomed = true
	if content := m.View().Content; !strings.HasPrefix(content, "\x1b[1;7mctrl+b\x1b[0m ") {
		t.Errorf("armed zoomed: content = %q, want the marker at its head", content)
	}
}

// A screen answer from before a switch is stale and dropped, and keys
// typed into a window are sent to that window even when a switch lands
// while their batch is still queued.
func TestShellStaleScreenIgnoredAndKeysStayWithTheirWindow(t *testing.T) {
	fake := &fakeShellAPI{terms: []v1.Terminal{
		{Address: "t1", Label: "bash"},
		{Address: "t2", Label: "vim"},
	}}
	m := &shellModel{api: fake, sandbox: "sbx-1", addr: "t1", tabs: fake.terms, cols: 120, rows: 24}

	next, _ := m.Update(shellScreenMsg{
		addr: "t2", gen: 99,
		screen: v1.Screen{Changed: true, Lines: []string{"stale"}},
	})
	m = asShell(t, next)
	if len(m.lines) != 0 || m.addr != "t1" {
		t.Fatalf("stale screen landed: lines=%v addr=%q", m.lines, m.addr)
	}

	next, first := m.Update(tea.KeyPressMsg{Code: 'a', Text: "a"})
	m = asShell(t, next)
	if first == nil {
		t.Fatal("the first key issued no send")
	}
	next, _ = m.Update(tea.KeyPressMsg{Code: 'b', Mod: tea.ModCtrl})
	m = asShell(t, next)
	next, _ = m.Update(tea.KeyPressMsg{Code: '2'})
	m = asShell(t, next)
	if m.addr != "t2" {
		t.Fatalf("ctrl+b 2: addr = %q, want t2", m.addr)
	}
	next, second := m.Update(tea.KeyPressMsg{Code: 'b', Text: "b"})
	m = asShell(t, next)
	if second != nil {
		t.Fatal("a second send started while one was in flight")
	}

	next, cmd := m.Update(first())
	m = asShell(t, next)
	if cmd == nil {
		t.Fatal("the queued key was never sent")
	}
	next, _ = m.Update(cmd())
	asShell(t, next)
	if len(fake.inputs) != 2 || fake.inputAddrs[0] != "t1" || fake.inputAddrs[1] != "t2" ||
		fake.inputs[0][0].Text != "a" || fake.inputs[1][0].Text != "b" {
		t.Errorf("inputs = %v at %v, want a→t1 then b→t2", fake.inputs, fake.inputAddrs)
	}
}

// The terminal cursor from the screen answer is placed in the view below
// the tab bar (at its own cell when zoomed), and neither a hidden cursor
// nor one outside the screen is shown.
func TestShellCursorShown(t *testing.T) {
	m := &shellModel{sandbox: "sbx-1", addr: "t1", cols: 80, rows: 24, cache: map[string][]string{}}
	apply := func(screen v1.Screen) {
		next, _ := m.Update(shellScreenMsg{addr: "t1", screen: screen})
		m = asShell(t, next)
	}

	apply(v1.Screen{Changed: true, Lines: []string{"$ hi"}, CursorX: 4, CursorY: 0})
	if c := m.View().Cursor; c == nil || c.X != 4 || c.Y != 1 {
		t.Errorf("cursor = %+v, want (4,1) below the tab bar", c)
	}

	m.zoomed = true
	if c := m.View().Cursor; c == nil || c.X != 4 || c.Y != 0 {
		t.Errorf("zoomed cursor = %+v, want (4,0)", c)
	}
	m.zoomed = false

	apply(v1.Screen{CursorX: 4, CursorY: 0, CursorHidden: true})
	if m.View().Cursor != nil {
		t.Error("a hidden cursor was shown")
	}
	apply(v1.Screen{CursorX: 4, CursorY: 99})
	if m.View().Cursor != nil {
		t.Error("an out-of-screen cursor was shown")
	}
}

// captureFinishText runs fn with stdout captured and returns what it wrote.
func captureFinishText(t *testing.T, fn func()) string {
	t.Helper()
	old := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe stdout: %v", err)
	}
	os.Stdout = w
	fn()
	if err := w.Close(); err != nil {
		t.Fatalf("close stdout pipe: %v", err)
	}
	os.Stdout = old
	raw, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("read stdout pipe: %v", err)
	}
	if err := r.Close(); err != nil {
		t.Fatalf("close stdout reader: %v", err)
	}
	return string(raw)
}

func finishTestSession(cleanup func(context.Context) error, outcome provider.AttachOutcome) error {
	return finishProviderSession(context.Background(), &provider.Session{
		Name:         "sbx-1",
		Cleanup:      cleanup,
		ReattachHint: "nsh sbx ssh sbx-1",
		StopHint:     "nsh sbx stop sbx-1",
	}, outcome, nil)
}

// Detaching (or the shell ending) preserves the sandbox and everything
// running in it; only an explicit cleanup ends it.
func TestFinishShellPreservesOnDetach(t *testing.T) {
	called := false
	var cleanupErr error
	cleanup := func(context.Context) error { called = true; return cleanupErr }

	var ferr error
	out := captureFinishText(t, func() {
		ferr = finishTestSession(cleanup, provider.AttachOutcome{Detached: true})
	})
	if ferr != nil {
		t.Fatal(ferr)
	}
	if called {
		t.Error("detach ran the cleanup: every task would be destroyed")
	}
	if !strings.Contains(out, "detached from sbx-1") || !strings.Contains(out, "nsh sbx ssh sbx-1") {
		t.Errorf("out = %q, want the detached message with the reattach command", out)
	}

	out = captureFinishText(t, func() {
		ferr = finishTestSession(cleanup, provider.AttachOutcome{})
	})
	if ferr != nil {
		t.Fatal(ferr)
	}
	if !called || !strings.Contains(out, "destroyed sbx-1") {
		t.Errorf("called=%t out=%q, want the cleanup to run", called, out)
	}

	cleanupErr = errors.New("boom")
	out = captureFinishText(t, func() {
		ferr = finishTestSession(cleanup, provider.AttachOutcome{})
	})
	if ferr == nil || !strings.Contains(ferr.Error(), "boom") {
		t.Errorf("ferr = %v out=%q, want the cleanup error joined", ferr, out)
	}
}

// A terminal that has not reported a size yet is still fetched from, at a
// plain 80×24, rather than never being asked at all.
func TestShellFetchDefaultsTheSize(t *testing.T) {
	fake := &fakeShellAPI{screen: v1.Screen{Changed: true, Lines: []string{"$ "}}}
	m := &shellModel{api: fake, sandbox: "sbx-1", addr: "t1"}
	cmd := m.fetchCmd()
	if cmd == nil {
		t.Fatal("a sizeless model issued no fetch")
	}
	msg := cmd()
	sc, ok := msg.(shellScreenMsg)
	if !ok || sc.err != nil {
		t.Fatalf("fetch = %+v, want a screen", msg)
	}
	if len(fake.cols) != 1 || fake.cols[0] != 80 || fake.rows[0] != 23 {
		t.Errorf("asked at %dx%d, want 80x23 (24 less the tab bar row)", fake.cols[0], fake.rows[0])
	}
}

// When the shell exits, the screen answer is a server error ("hc viewer
// closed"), not a NotFound. The verdict comes from the terminal list: gone
// is a clean exit, still there reports the error.
func TestShellScreenErrorIsCleanWhenTheTerminalIsGone(t *testing.T) {
	fake := &fakeShellAPI{}
	m := &shellModel{api: fake, sandbox: "sbx-1", addr: "t1"}

	next, cmd := m.Update(shellScreenMsg{err: errors.New("get screen: hc viewer closed"), addr: "t1"})
	m = asShell(t, next)
	if cmd == nil {
		t.Fatal("a screen error issued no verdict check")
	}
	next, cmd = m.Update(cmd())
	m = asShell(t, next)
	if cmd == nil || m.err != nil {
		t.Errorf("gone terminal: cmd=%v err=%v, want a clean quit", cmd != nil, m.err)
	}

	fake.terms = []v1.Terminal{{Address: "t1"}}
	next, cmd = m.Update(shellScreenMsg{err: errors.New("boom"), addr: "t1"})
	m = asShell(t, next)
	next, cmd = m.Update(cmd())
	m = asShell(t, next)
	if m.err != nil || cmd == nil {
		t.Fatalf("live terminal: err=%v cmd=%v, want a retry, not an exit", m.err, cmd != nil)
	}
	next, cmd = m.Update(cmd())
	m = asShell(t, next)
	if m.err != nil || cmd == nil {
		t.Errorf("retry: err=%v, want a fresh fetch issued", m.err)
	}

	// Our window is gone but another survives (a close racing its screen
	// error): move to the survivor instead of ending the session.
	m.err = nil
	m.ended = false
	fake.terms = []v1.Terminal{{Address: "t2"}}
	next, cmd = m.Update(shellScreenMsg{err: errors.New("hc viewer closed"), addr: "t1"})
	m = asShell(t, next)
	next, cmd = m.Update(cmd())
	m = asShell(t, next)
	if m.err != nil || m.ended || m.addr != "t2" || cmd == nil {
		t.Errorf("survivor: addr=%q err=%v ended=%t, want a clean switch to t2", m.addr, m.err, m.ended)
	}
}

// shellAPIServer serves the fleet and records claim/sandbox deletions.
type shellAPIServer struct {
	claimDeleted   string
	sandboxDeleted string
	volumeDeleted  bool
}

func newShellAPIServer(t *testing.T) (*httptest.Server, *shellAPIServer) {
	t.Helper()
	rec := &shellAPIServer{}
	fleetJSON, err := json.Marshal(v1.Fleet{Pods: []v1.Pod{
		{Name: "base-pool-x1", Role: v1.RoleClaimed, Template: "base-template", Phase: "Running",
			Owner: v1.OwnerRef{Kind: "SandboxClaim", Name: "claim-1"}},
		{Name: "pr-box", Role: v1.RoleClaimed, Template: "base-template", Phase: "Running",
			Volume: "pr-acme-rocket-7",
			Target: &v1.Target{Kind: v1.TargetPullRequest, Repo: "acme/rocket", Number: 7}},
		{Name: "base-pool-warm", Role: v1.RoleWarm, Template: "base-template", Phase: "Running"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("GET /v1/fleet", func(w http.ResponseWriter, _ *http.Request) {
		if _, err := w.Write(fleetJSON); err != nil {
			return
		}
	})
	mux.HandleFunc("DELETE /v1/claims/{name}", func(w http.ResponseWriter, r *http.Request) {
		rec.claimDeleted = r.PathValue("name")
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("DELETE /v1/sandboxes/{name}", func(w http.ResponseWriter, r *http.Request) {
		rec.sandboxDeleted = r.PathValue("name")
		rec.volumeDeleted = r.URL.Query().Get("deleteVolume") == "true"
		w.WriteHeader(http.StatusNoContent)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv, rec
}

func TestShellListShowsClaimedSandboxesOnly(t *testing.T) {
	srv, _ := newShellAPIServer(t)
	out, err := captureStdout(t, func() error {
		return runShellList(options{api: srv.URL, token: "t"}, nil)
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"base-pool-x1", "pr-box", "acme/rocket#7"} {
		if !strings.Contains(out, want) {
			t.Errorf("ls = %q, want it to show %q", out, want)
		}
	}
	if strings.Contains(out, "base-pool-warm") {
		t.Errorf("ls = %q, want no warm standby", out)
	}
}

func TestShellStopEndsTheClaimOrSandbox(t *testing.T) {
	srv, rec := newShellAPIServer(t)
	o := options{api: srv.URL, token: "t"}

	// By claim name: the claim goes, and with it its sandbox.
	out, err := captureStdout(t, func() error { return runShellStop(o, []string{"claim-1"}) })
	if err != nil {
		t.Fatal(err)
	}
	if rec.claimDeleted != "claim-1" || !strings.Contains(out, "stopped base-pool-x1") {
		t.Errorf("claimDeleted=%q out=%q, want claim-1 stopped", rec.claimDeleted, out)
	}

	// A checkout sandbox: ending it keeps the volume unless asked.
	out, err = captureStdout(t, func() error { return runShellStop(o, []string{"pr-box", "--destroy-volume"}) })
	if err != nil {
		t.Fatal(err)
	}
	if rec.sandboxDeleted != "pr-box" || !rec.volumeDeleted {
		t.Errorf("sandboxDeleted=%q volume=%t, want pr-box with its volume", rec.sandboxDeleted, rec.volumeDeleted)
	}
	if !strings.Contains(out, "stopped pr-box") {
		t.Errorf("out = %q, want stopped pr-box", out)
	}

	if err := runShellStop(o, []string{"no-such-box"}); err == nil {
		t.Fatal("stopping an unknown sandbox succeeded")
	}
	if err := runShellStop(o, []string{"base-pool-warm"}); err == nil {
		t.Fatal("stopping a warm standby succeeded")
	}
}

// The sbx namespace dispatches to the same commands, and refuses an
// attach that names no sandbox before any terminal is needed.
func TestSBXDispatches(t *testing.T) {
	srv, rec := newShellAPIServer(t)
	o := options{api: srv.URL, token: "t"}
	out, err := captureStdout(t, func() error { return runSBX(o, []string{"ls"}) })
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "base-pool-x1") {
		t.Errorf("sbx ls = %q, want the claimed sandbox", out)
	}
	if _, err := captureStdout(t, func() error { return runSBX(o, []string{"stop", "claim-1"}) }); err != nil {
		t.Fatal(err)
	}
	if rec.claimDeleted != "claim-1" {
		t.Errorf("sbx stop deleted claim %q, want claim-1", rec.claimDeleted)
	}
	// Bare sbx (and sbx --help) show the help screen, exit 0.
	out, err = captureStdout(t, func() error { return runSBX(o, nil) })
	if err != nil || !strings.Contains(out, "Usage:") || !strings.Contains(out, "attach") {
		t.Errorf("bare sbx: err=%v out=%q, want the help screen", err, out)
	}
	for _, args := range [][]string{{"attach"}, {"ssh"}, {"attach", "a", "b"}, {"bogus"}} {
		if err := runSBX(o, args); err == nil {
			t.Errorf("sbx %v succeeded, want a usage error", args)
		}
	}
}

// The help screens name the commands and flags, and an unknown topic
// says so instead of printing a flag dump.
func TestHelpScreens(t *testing.T) {
	out, err := captureStdout(t, printTopHelp)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Usage:", "sbx", "workers", "roles", "-api"} {
		if !strings.Contains(out, want) {
			t.Errorf("top help lacks %q:\n%s", want, out)
		}
	}
	out, err = captureStdout(t, func() error { return printHelpTopic([]string{"sbx", "new"}) })
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"sbx new", "--pool", "ctrl+b c"} {
		if !strings.Contains(out, want) {
			t.Errorf("sbx new help lacks %q:\n%s", want, out)
		}
	}
	out, err = captureStdout(t, func() error { return printHelpTopic([]string{"sbx", "ssh"}) })
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "sbx ssh") {
		t.Errorf("sbx ssh help lacks its usage:\n%s", out)
	}
	out, err = captureStdout(t, func() error { return runShellList(options{}, []string{"--help"}) })
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "sbx ls") {
		t.Errorf("sbx ls --help = %q, want its usage", out)
	}
	if err := printHelpTopic([]string{"bogus"}); err == nil || !strings.Contains(err.Error(), "unknown help topic") {
		t.Errorf("bogus topic: err = %v, want an unknown-topic error", err)
	}
}

// The picker moves with arrows and j/k (clamped at the ends), picks on
// enter, and cancels on esc.
func TestPickerModelKeys(t *testing.T) {
	m := &pickerModel{title: "Stop which sandbox?", items: []pickerRow{
		{name: "a-box"}, {name: "b-box"}, {name: "c-box"},
	}}
	press := func(m *pickerModel, msg tea.KeyPressMsg) *pickerModel {
		next, _ := m.Update(msg)
		got, ok := next.(*pickerModel)
		if !ok {
			t.Fatalf("model = %T, want *pickerModel", next)
		}
		return got
	}
	m = press(m, tea.KeyPressMsg{Code: tea.KeyDown})
	m = press(m, tea.KeyPressMsg{Code: 'j', Text: "j"})
	m = press(m, tea.KeyPressMsg{Code: 'j', Text: "j"})
	if m.cursor != 2 {
		t.Fatalf("cursor = %d, want 2 (clamped at the end)", m.cursor)
	}
	m = press(m, tea.KeyPressMsg{Code: tea.KeyUp})
	if m.cursor != 1 {
		t.Fatalf("cursor = %d, want 1", m.cursor)
	}
	next, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = asPicker(t, next)
	if cmd == nil || !m.picked || m.chosen != 1 {
		t.Errorf("enter: chosen=%d picked=%t cmd=%v, want b-box", m.chosen, m.picked, cmd != nil)
	}

	next, _ = (&pickerModel{items: []pickerRow{{name: "a-box"}}}).Update(tea.KeyPressMsg{Code: tea.KeyEscape})
	if got := asPicker(t, next); !got.cancelled {
		t.Error("esc did not cancel the picker")
	}
	if view := (&pickerModel{title: "T", items: []pickerRow{{name: "a-box", detail: "base-template · Running"}}}).View().Content; !strings.Contains(view, "a-box") || !strings.Contains(view, "enter select") {
		t.Errorf("picker view = %q, want the item and the hint", view)
	}
}

func asPicker(t *testing.T, next tea.Model) *pickerModel {
	t.Helper()
	m, ok := next.(*pickerModel)
	if !ok {
		t.Fatalf("model = %T, want *pickerModel", next)
	}
	return m
}

// The confirm prompt defaults to No, toggles with arrows, confirms with
// enter or y, and cancels on esc.
func TestConfirmModelKeys(t *testing.T) {
	press := func(m *confirmModel, msg tea.KeyPressMsg) (*confirmModel, tea.Cmd) {
		next, cmd := m.Update(msg)
		got, ok := next.(*confirmModel)
		if !ok {
			t.Fatalf("model = %T, want *confirmModel", next)
		}
		return got, cmd
	}
	m, cmd := press(&confirmModel{prompt: "Delete it?"}, tea.KeyPressMsg{Code: tea.KeyEnter})
	if cmd == nil || m.answer || m.cancelled {
		t.Errorf("enter: answer=%t cancelled=%t, want a plain No", m.answer, m.cancelled)
	}
	m, cmd = press(&confirmModel{prompt: "Delete it?"}, tea.KeyPressMsg{Code: tea.KeyRight})
	if cmd != nil || !m.answer {
		t.Fatalf("right: answer=%t cmd=%v, want Yes highlighted, no quit yet", m.answer, cmd != nil)
	}
	m, cmd = press(m, tea.KeyPressMsg{Code: tea.KeyEnter})
	if cmd == nil || !m.answer {
		t.Errorf("enter after right: answer=%t, want Yes confirmed", m.answer)
	}
	m, cmd = press(&confirmModel{prompt: "Delete it?"}, tea.KeyPressMsg{Code: 'y', Text: "y"})
	if cmd == nil || !m.answer {
		t.Errorf("y: answer=%t, want Yes", m.answer)
	}
	m, cmd = press(&confirmModel{prompt: "Delete it?"}, tea.KeyPressMsg{Code: tea.KeyEscape})
	if cmd == nil || !m.cancelled {
		t.Errorf("esc: cancelled=%t, want true", m.cancelled)
	}
}

// sbx stop with no name and nothing claimed says so without a terminal;
// with sandboxes claimed it needs one to pick from.
func TestStopWithoutName(t *testing.T) {
	empty := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if _, err := io.WriteString(w, `{"pods":[],"pools":[]}`); err != nil {
			return
		}
	}))
	defer empty.Close()
	out, err := captureStdout(t, func() error {
		return runShellStop(options{api: empty.URL, token: "t"}, nil)
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "no sandboxes") {
		t.Errorf("out = %q, want the nothing-to-stop message", out)
	}

	if _, _, err := pickRows("Stop which sandbox?", []pickerRow{{name: "sbx-1"}}, false); err == nil ||
		!strings.Contains(err.Error(), "terminal is needed") {
		t.Errorf("err = %v, want the interactive-terminal hint", err)
	}
}

// Bad combinations are refused before any terminal or connection is needed.
func TestRunShellRejectsBadCombinations(t *testing.T) {
	for _, args := range [][]string{
		{"--attach", "sbx-1", "acme/rocket"},
		{"--destroy-volume"},
		{"not-a-repo"},
		{"a/b/c"},
		{"acme/rocket", "second/repo"},
	} {
		if err := runShell(options{}, args); err == nil {
			t.Errorf("shell %v succeeded, want a usage error", args)
		}
	}
}

// The picker clamps at the top, scrolls its window past one screen of
// items in both directions, and shows a bare name when a sandbox has no
// detail to show beside it.
func TestPickerModelWindowsAndBareNames(t *testing.T) {
	if (&pickerModel{}).Init() != nil {
		t.Error("picker Init issued a command, want nil")
	}
	items := make([]pickerRow, 15)
	for i := range items {
		items[i] = pickerRow{name: "box"}
	}
	m := &pickerModel{items: items}
	next, cmd := m.Update(struct{}{})
	if got := asPicker(t, next); got != m || cmd != nil {
		t.Errorf("a non-key message: model changed or cmd = %v, want the same model and no command", cmd)
	}
	press := func(msg tea.KeyPressMsg) {
		next, _ := m.Update(msg)
		m = asPicker(t, next)
	}
	press(tea.KeyPressMsg{Code: tea.KeyUp})
	if m.cursor != 0 || m.offset != 0 {
		t.Fatalf("up at the top: cursor=%d offset=%d, want both clamped at 0", m.cursor, m.offset)
	}
	for range 11 {
		press(tea.KeyPressMsg{Code: tea.KeyDown})
	}
	if m.cursor != 11 || m.offset != 2 {
		t.Fatalf("down past one window: cursor=%d offset=%d, want 11 and 2", m.cursor, m.offset)
	}
	for range 11 {
		press(tea.KeyPressMsg{Code: tea.KeyUp})
	}
	if m.cursor != 0 || m.offset != 0 {
		t.Fatalf("back up: cursor=%d offset=%d, want both 0", m.cursor, m.offset)
	}
	if got := pickerLine(pickerRow{name: "a-box"}, false); got != "  a-box" {
		t.Errorf("bare picker line = %q, want %q", got, "  a-box")
	}
}

// The confirm prompt highlights a side, takes left back to No, and its
// view names both choices with the highlighted one reversed.
func asConfirm(t *testing.T, next tea.Model) *confirmModel {
	t.Helper()
	m, ok := next.(*confirmModel)
	if !ok {
		t.Fatalf("model = %T, want *confirmModel", next)
	}
	return m
}

func TestConfirmModelLeftAndView(t *testing.T) {
	m := &confirmModel{prompt: "Delete it?"}
	if m.Init() != nil {
		t.Fatal("confirm Init issued a command, want nil")
	}
	next, cmd := m.Update(struct{}{})
	got, ok := next.(*confirmModel)
	if !ok || got != m || cmd != nil {
		t.Errorf("a non-key message: model changed or cmd = %v, want the same model and no command", cmd)
	}
	next, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyRight})
	m = asConfirm(t, next)
	next, cmd = m.Update(tea.KeyPressMsg{Code: tea.KeyLeft})
	m = asConfirm(t, next)
	if cmd != nil || m.answer {
		t.Errorf("left after right: answer=%t cmd=%v, want No highlighted again and no quit", m.answer, cmd != nil)
	}
	if view := (&confirmModel{prompt: "Delete it?"}).View().Content; !strings.Contains(view, "Delete it?") ||
		!strings.Contains(view, "\x1b[1;7m No \x1b[0m") {
		t.Errorf("view = %q, want the prompt with No highlighted", view)
	}
	if view := (&confirmModel{prompt: "Delete it?", answer: true}).View().Content; !strings.Contains(view, "\x1b[1;7m Yes \x1b[0m") {
		t.Errorf("view = %q, want Yes highlighted", view)
	}
	if got := confirmOpt("No", false); got != " No " {
		t.Errorf("plain option = %q, want %q", got, " No ")
	}
}

// A character device that is not /dev/null counts as a terminal;
// /dev/null and a regular file do not.
func TestIsTerminalCharacterDevices(t *testing.T) {
	ptmx, err := os.OpenFile("/dev/ptmx", os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := ptmx.Close(); err != nil {
			t.Error(err)
		}
	}()
	if !isTerminal(ptmx) {
		t.Error("a ptmx character device was not taken for a terminal")
	}
	null, err := os.OpenFile("/dev/null", os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := null.Close(); err != nil {
			t.Error(err)
		}
	}()
	if isTerminal(null) {
		t.Error("/dev/null was taken for a terminal")
	}
	regular, err := os.OpenFile("shell.go", os.O_RDONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := regular.Close(); err != nil {
			t.Error(err)
		}
	}()
	if isTerminal(regular) {
		t.Error("a regular file was taken for a terminal")
	}
}

// --help on each shell command prints that command's screen instead of
// a flag error.
func TestShellCommandHelpFlags(t *testing.T) {
	for _, tc := range []struct {
		name string
		fn   func() error
		want string
	}{
		{"new", func() error { return runShell(options{}, []string{"--help"}) }, "--pool"},
		{"ssh", func() error { return runShellAttach(options{}, []string{"--help"}) }, "sbx ssh"},
		{"stop", func() error { return runShellStop(options{}, []string{"--help"}) }, "sbx stop"},
	} {
		out, err := captureStdout(t, tc.fn)
		if err != nil {
			t.Errorf("sbx %s --help: err = %v, want its screen", tc.name, err)
			continue
		}
		if !strings.Contains(out, tc.want) {
			t.Errorf("sbx %s --help = %q, want it to mention %q", tc.name, out, tc.want)
		}
	}
}

// Attach and stop refuse their bad shapes before a terminal or a picker
// is needed, and say so when the fleet cannot even be listed.
func TestShellAttachAndStopRejections(t *testing.T) {
	if err := runShellStop(options{}, []string{"a", "b"}); err == nil ||
		!strings.Contains(err.Error(), "usage: nightshift sbx stop") {
		t.Errorf("stop a b: err = %v, want the usage error", err)
	}
	if err := runShellAttach(options{}, []string{"sbx-1"}); err == nil {
		t.Fatal("ssh with no terminal available succeeded, want a refusal")
	}

	t.Setenv("PATH", t.TempDir())
	dead := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {}))
	deadURL := dead.URL
	dead.Close()
	if err := runShellStop(options{api: deadURL, token: "t"}, nil); err == nil {
		t.Error("stop from a dead fleet succeeded, want the provider list error")
	}

	empty := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if _, err := io.WriteString(w, `{"pods":[],"pools":[]}`); err != nil {
			return
		}
	}))
	defer empty.Close()
	out, err := captureStdout(t, func() error {
		return runShellStop(options{api: empty.URL, token: "t"}, nil)
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "no sandboxes") {
		t.Errorf("stop with nothing claimed = %q, want the nothing-to-stop message", out)
	}

}

// A shell that simply ends (its last window exited) leaves the sandbox
// running and says how to rejoin it.
func TestFinishShellEndedKeepsRunning(t *testing.T) {
	var ferr error
	out := captureFinishText(t, func() {
		ferr = finishTestSession(nil, provider.AttachOutcome{Ended: true})
	})
	if ferr != nil {
		t.Fatal(ferr)
	}
	if !strings.Contains(out, "shell ended") || !strings.Contains(out, "sbx-1 keeps running") ||
		!strings.Contains(out, "nsh sbx ssh sbx-1") {
		t.Errorf("out = %q, want the ended message with the reattach command", out)
	}
}

// Progress that cannot be written fails the claim instead of claiming
// silently: stdout read-only makes the first progress line fail.
func TestClaimShellSandboxUnwritableProgress(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.NotFound(w, r)
			return
		}
		if _, err := io.WriteString(w, `{"name":"claim-1","pool":"base-pool"}`); err != nil {
			return
		}
	}))
	defer srv.Close()
	api, cleanup, err := connect(context.Background(), options{api: srv.URL, token: "t"})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()

	restore := unwritableStdout(t)
	defer restore()
	if _, _, err := claimShellSandbox(context.Background(), api, "base-pool"); err == nil ||
		!strings.Contains(err.Error(), "write") {
		t.Errorf("claim with unwritable progress: err = %v, want the write failure", err)
	}
}

func TestShellListHidesUnconnectedGitHub(t *testing.T) {
	installFakeGH(t)
	t.Setenv("NIGHTSHIFT_CMD_FAKE_GH_AUTH_FAIL", "1")
	srv, _ := newShellAPIServer(t)
	var out string
	var err error
	warning := captureStderr(t, func() {
		out, err = captureStdout(t, func() error {
			return runShellList(options{api: srv.URL, token: "t"}, nil)
		})
	})
	if err != nil {
		t.Fatal(err)
	}
	if warning != "" {
		t.Errorf("stderr = %q, want no warning for a provider that was never connected", warning)
	}
	if !strings.Contains(out, "base-pool-x1") || strings.Contains(out, "GitHub Codespaces") {
		t.Errorf("out = %q, want only the connected Local sandboxes", out)
	}

	err = runShellList(options{api: srv.URL, token: "t"}, []string{"--provider", "github"})
	if err == nil || !strings.Contains(err.Error(), "provider is not connected: run `gh auth login -s codespace`") ||
		strings.Contains(err.Error(), "To get started") {
		t.Errorf("explicit github err = %q, want one short connection line", err)
	}
}

func TestShellListMergesLocalAndGitHubSandboxes(t *testing.T) {
	installFakeGH(t)
	srv, _ := newShellAPIServer(t)
	out, err := captureStdout(t, func() error {
		return runShellList(options{api: srv.URL, token: "t"}, nil)
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"PROVIDER", "Local", "GitHub Codespaces", "base-pool-x1", "fake-space-7", "Available", "octocat/demo"} {
		if !strings.Contains(out, want) {
			t.Errorf("merged ls lacks %q:\n%s", want, out)
		}
	}
}

func TestShellStopRoutesACodespaceToGH(t *testing.T) {
	installFakeGH(t)
	srv, rec := newShellAPIServer(t)
	out, err := captureStdout(t, func() error {
		return runShellStop(options{api: srv.URL, token: "t"}, []string{"fake-space-7"})
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "stopped fake-space-7") {
		t.Errorf("out = %q, want the codespace stop confirmation", out)
	}
	if rec.claimDeleted != "" || rec.sandboxDeleted != "" {
		t.Errorf("Local deletions = %q/%q, want the Codespaces stop not to touch Local", rec.claimDeleted, rec.sandboxDeleted)
	}
}

func TestShellStopProviderFilterUsesAliases(t *testing.T) {
	installFakeGH(t)
	out, err := captureStdout(t, func() error {
		return runShellStop(options{}, []string{"fake-space-7", "--provider", "github"})
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "stopped fake-space-7") {
		t.Errorf("out = %q, want the filtered codespace stop", out)
	}
}

func TestShellStopRejectsALocalOnlyFlagForCodespaces(t *testing.T) {
	installFakeGH(t)
	srv, _ := newShellAPIServer(t)
	err := runShellStop(options{api: srv.URL, token: "t"}, []string{"fake-space-7", "--destroy-volume"})
	if err == nil || !strings.Contains(err.Error(), "--destroy-volume only applies to the Local provider") {
		t.Errorf("err = %v, want the Local-only stop flag rejection", err)
	}
}

func TestShellListProviderFilterNeedsNoLocalAPI(t *testing.T) {
	installFakeGH(t)
	out, err := captureStdout(t, func() error {
		return runShellList(options{}, []string{"--provider", "github"})
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "fake-space-7") || strings.Contains(out, "Local") {
		t.Errorf("filtered ls = %q, want only the GitHub row and no Local dependency", out)
	}
}
