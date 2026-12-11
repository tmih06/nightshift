package main

import (
	"bytes"
	"os"
	"strings"
	"testing"
)

// unwritableStdout points stdout at a pipe's read end, whose writes
// always fail, and restores the real stdout when the returned func runs.
func unwritableStdout(t *testing.T) func() {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := r.Close(); err != nil {
			t.Error(err)
		}
	})
	old := os.Stdout
	os.Stdout = r
	return func() { os.Stdout = old }
}

// Every help topic prints its own screen; an unknown one (at either
// level) is an error naming the topic tried.
func TestEveryHelpTopicPrintsItsScreen(t *testing.T) {
	for _, tc := range []struct {
		topics []string
		want   string
	}{
		{nil, "Usage:"},
		{[]string{"workers"}, "nsh workers"},
		{[]string{"roles"}, "nsh roles"},
		{[]string{"shell"}, "sbx new"},
		{[]string{"sbx"}, "sbx <command>"},
		{[]string{"sbx", "new"}, "sbx new"},
		{[]string{"sbx", "ls"}, "sbx ls"},
		{[]string{"sbx", "ssh"}, "sbx ssh"},
		{[]string{"sbx", "attach"}, "sbx ssh"},
		{[]string{"sbx", "stop"}, "sbx stop"},
	} {
		out, err := captureStdout(t, func() error { return printHelpTopic(tc.topics) })
		if err != nil {
			t.Errorf("help %v: err = %v, want its screen", tc.topics, err)
			continue
		}
		if !strings.Contains(out, tc.want) {
			t.Errorf("help %v = %q, want it to mention %q", tc.topics, out, tc.want)
		}
	}
	for _, topics := range [][]string{{"bogus"}, {"sbx", "bogus"}} {
		if err := printHelpTopic(topics); err == nil || !strings.Contains(err.Error(), "unknown help topic") {
			t.Errorf("help %v: err = %v, want an unknown-topic error", topics, err)
		}
	}
}

// maybeHelp claims only the help spellings: bare -h/--help and the help
// command, with its topics handed through. Anything else is the normal
// flag-and-command path.
func TestMaybeHelpRouting(t *testing.T) {
	handled, err := maybeHelp(nil)
	if handled || err != nil {
		t.Errorf("no args: handled=%t err=%v, want an unhandled pass-through", handled, err)
	}
	handled, err = maybeHelp([]string{"-repos"})
	if handled || err != nil {
		t.Errorf("-repos: handled=%t err=%v, want an unhandled pass-through", handled, err)
	}
	for _, args := range [][]string{{"-h"}, {"--help"}, {"help"}, {"help", "workers"}} {
		out, cerr := captureStdout(t, func() error {
			h, herr := maybeHelp(args)
			if !h {
				t.Errorf("%v: not handled, want the help screen", args)
			}
			return herr
		})
		if cerr != nil {
			t.Errorf("%v: err = %v, want nil", args, cerr)
		}
		if !strings.Contains(out, "Usage:") {
			t.Errorf("%v: out = %q, want a help screen", args, out)
		}
	}
	handled, err = maybeHelp([]string{"help", "bogus"})
	if !handled || err == nil || !strings.Contains(err.Error(), "unknown help topic") {
		t.Errorf("help bogus: handled=%t err=%v, want a handled unknown-topic error", handled, err)
	}
}

// runCLI turns help, flag, and command outcomes into exit codes, with
// failures on the error stream instead of a process exit.
func TestRunCLIExitCodes(t *testing.T) {
	var stderr bytes.Buffer
	out, err := captureStdout(t, func() error {
		if code := runCLI([]string{"--help"}, &stderr); code != 0 {
			t.Errorf("--help: code = %d, want 0", code)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "Usage:") {
		t.Errorf("--help out = %q, want the top help screen", out)
	}

	stderr.Reset()
	if code := runCLI([]string{"help", "bogus"}, &stderr); code != 1 ||
		!strings.Contains(stderr.String(), "unknown help topic") {
		t.Errorf("help bogus: code=%d stderr=%q, want 1 with the topic error", code, stderr.String())
	}

	stderr.Reset()
	if code := runCLI([]string{"bogus-command"}, &stderr); code != 1 ||
		!strings.Contains(stderr.String(), "unknown command") {
		t.Errorf("bogus command: code=%d stderr=%q, want 1 with the command error", code, stderr.String())
	}

	stderr.Reset()
	if code := runCLI([]string{"-bogus-flag"}, &stderr); code != 2 {
		t.Errorf("-bogus-flag: code = %d, want 2 for bad flags", code)
	}

	// -h after another flag reaches the flag parser's own help (ErrHelp),
	// which prints the top screen and exits 0.
	stderr.Reset()
	out, err = captureStdout(t, func() error {
		if code := runCLI([]string{"-once", "-h"}, &stderr); code != 0 {
			t.Errorf("-once -h: code = %d, want 0", code)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "Usage:") {
		t.Errorf("-once -h out = %q, want the top help screen", out)
	}
}

// A help screen that cannot be written is a failure on stderr, exit 1:
// through the help command and through the flag parser's ErrHelp alike.
func TestRunCLIReportsAnUnwritableHelpScreen(t *testing.T) {
	restore := unwritableStdout(t)
	defer restore()

	var stderr bytes.Buffer
	if code := runCLI([]string{"--help"}, &stderr); code != 1 || stderr.Len() == 0 {
		t.Errorf("--help to a read-only stdout: code=%d stderr=%q, want 1 with the write error", code, stderr.String())
	}
	stderr.Reset()
	if code := runCLI([]string{"-once", "-h"}, &stderr); code != 1 || stderr.Len() == 0 {
		t.Errorf("-once -h to a read-only stdout: code=%d stderr=%q, want 1 with the write error", code, stderr.String())
	}
}

// An unknown subcommand is a handled error: no fallback to the TUI.
func TestSubcommandRefusesUnknownWords(t *testing.T) {
	ran, err := subcommand(options{args: []string{"bogus"}})
	if !ran || err == nil || !strings.Contains(err.Error(), "unknown command") {
		t.Errorf("subcommand bogus: ran=%t err=%v, want a handled unknown-command error", ran, err)
	}
	ran, err = subcommand(options{})
	if ran || err != nil {
		t.Errorf("subcommand none: ran=%t err=%v, want an unhandled pass-through", ran, err)
	}
}
