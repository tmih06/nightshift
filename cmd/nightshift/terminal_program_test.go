package main

import (
	"os"
	"strings"
	"testing"
)

func TestTerminalSequenceFilterDropsOnlyUnsupportedNegotiations(t *testing.T) {
	input := []byte("before\x1b[=1;1u middle\x1b[=0;1u\x1b[?2026$p\x1b[?2027$p\x1b[?25l after")
	got, pending := filterUnsupportedTerminalSequences(input)
	if len(pending) != 0 {
		t.Fatalf("pending = %q, want none", pending)
	}
	want := "before middle\x1b[?25l after"
	if string(got) != want {
		t.Errorf("filtered = %q, want %q", got, want)
	}
}

func TestTerminalSequenceFilterKeepsSplitSequencesUntilTheyFinish(t *testing.T) {
	first, pending := filterUnsupportedTerminalSequences([]byte("abc\x1b[=0"))
	if string(first) != "abc" || string(pending) != "\x1b[=0" {
		t.Fatalf("first = %q pending = %q, want abc and the partial sequence held", first, pending)
	}
	data := append(append([]byte(nil), pending...), ';', '1', 'u', 'z')
	second, pending := filterUnsupportedTerminalSequences(data)
	if len(pending) != 0 || string(second) != "z" {
		t.Errorf("kitty second = %q pending = %q, want only z with no pending bytes", second, pending)
	}

	first, pending = filterUnsupportedTerminalSequences([]byte("abc\x1b[?2026"))
	if string(first) != "abc" || string(pending) != "\x1b[?2026" {
		t.Fatalf("probe first = %q pending = %q, want abc and the partial sequence held", first, pending)
	}
	data = append(append([]byte(nil), pending...), '$', 'p', 'z')
	second, pending = filterUnsupportedTerminalSequences(data)
	if len(pending) != 0 || string(second) != "z" {
		t.Errorf("probe second = %q pending = %q, want only z with no pending bytes", second, pending)
	}
}

func TestTerminalSequenceFilterWriterExposesTheTerminalFile(t *testing.T) {
	w := &terminalSequenceFilter{File: os.Stdout}
	if w.Fd() != os.Stdout.Fd() {
		t.Errorf("Fd = %d, want stdout's %d", w.Fd(), os.Stdout.Fd())
	}
}

func TestTerminalSequenceFilterWritesFilteredOutputAndHoldsPartialWrites(t *testing.T) {
	file, err := os.CreateTemp(t.TempDir(), "terminal")
	if err != nil {
		t.Fatal(err)
	}
	w := &terminalSequenceFilter{File: file}
	input := []byte("before\x1b[=0;1u after")
	n, err := w.Write(input)
	if err != nil || n != len(input) {
		t.Fatalf("Write = %d/%v, want %d/nil", n, err, len(input))
	}
	partial := []byte("next\x1b[=0")
	n, err = w.Write(partial)
	if err != nil || n != len(partial) {
		t.Fatalf("partial Write = %d/%v, want %d/nil", n, err, len(partial))
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	content, err := os.ReadFile(file.Name())
	if err != nil {
		t.Fatal(err)
	}
	if string(content) != "before afternext" {
		t.Errorf("content = %q, want complete output with the Kitty sequence held back", content)
	}
}

func TestTerminalSequenceFilterWriteErrorsAreWrapped(t *testing.T) {
	file, err := os.CreateTemp(t.TempDir(), "terminal")
	if err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	w := &terminalSequenceFilter{File: file}
	input := []byte("output")
	n, err := w.Write(input)
	if err == nil || n != 0 {
		t.Fatalf("Write = %d/%v, want 0/error", n, err)
	}
	if got := err.Error(); !strings.Contains(got, "write terminal output") {
		t.Errorf("err = %q, want the terminal write context", got)
	}
}

func TestTerminalSequenceFilterKeepsTrailingEscapeAndInvalidCSIBytes(t *testing.T) {
	out, pending := filterUnsupportedTerminalSequences([]byte("plain\x1b"))
	if string(out) != "plain" || string(pending) != "\x1b" {
		t.Errorf("out/pending = %q/%q, want the trailing escape held", out, pending)
	}
	out, pending = filterUnsupportedTerminalSequences([]byte("x\x1b[\x01y"))
	if string(out) != "x\x1b[\x01y" || len(pending) != 0 {
		t.Errorf("out/pending = %q/%q, want invalid CSI bytes preserved literally", out, pending)
	}
}

func TestNewCLIProgramFiltersTerminalOutput(t *testing.T) {
	if program := newCLIProgram(&providerPickerModel{}); program == nil {
		t.Error("newCLIProgram returned nil")
	}
}
