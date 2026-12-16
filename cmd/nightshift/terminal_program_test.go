package main

import (
	"os"
	"testing"
)

func TestKittySequenceFilterDropsOnlyKittyKeyboardSequences(t *testing.T) {
	input := []byte("before\x1b[=1;1u middle\x1b[=0;1u\x1b[?25l after")
	got, pending := filterKittyKeyboardSequences(input)
	if len(pending) != 0 {
		t.Fatalf("pending = %q, want none", pending)
	}
	want := "before middle\x1b[?25l after"
	if string(got) != want {
		t.Errorf("filtered = %q, want %q", got, want)
	}
}

func TestKittySequenceFilterKeepsSplitSequencesUntilTheyFinish(t *testing.T) {
	first, pending := filterKittyKeyboardSequences([]byte("abc\x1b[=0"))
	if string(first) != "abc" || string(pending) != "\x1b[=0" {
		t.Fatalf("first = %q pending = %q, want abc and the partial sequence held", first, pending)
	}
	data := append(append([]byte(nil), pending...), ';', '1', 'u', 'z')
	second, pending := filterKittyKeyboardSequences(data)
	if len(pending) != 0 || string(second) != "z" {
		t.Errorf("second = %q pending = %q, want only z with no pending bytes", second, pending)
	}
}

func TestKittySequenceFilterWriterExposesTheTerminalFile(t *testing.T) {
	w := &kittySequenceFilter{File: os.Stdout}
	if w.Fd() != os.Stdout.Fd() {
		t.Errorf("Fd = %d, want stdout's %d", w.Fd(), os.Stdout.Fd())
	}
}
