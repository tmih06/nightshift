package main

import (
	"bytes"
	"fmt"
	"os"

	tea "charm.land/bubbletea/v2"
)

// newCLIProgram runs one of the terminal's short-lived, ordinary-key Tea
// programs. Bubble Tea writes Kitty keyboard control sequences even for these
// pickers; Konsole consumes the private introducer but prints the rest of
// `CSI = ... u`, leaving fragments such as "0;1u" behind when the program
// exits. These programs need no enhanced keys, so their output filters only
// that sequence family. The writer still exposes Fd, keeping terminal size
// and color detection intact.
func newCLIProgram(model tea.Model) *tea.Program {
	return tea.NewProgram(model, tea.WithOutput(&kittySequenceFilter{File: os.Stdout}))
}

type kittySequenceFilter struct {
	*os.File
	pending []byte
}

func (w *kittySequenceFilter) Write(p []byte) (int, error) {
	data := make([]byte, 0, len(w.pending)+len(p))
	data = append(data, w.pending...)
	data = append(data, p...)
	out, pending := filterKittyKeyboardSequences(data)
	w.pending = append(w.pending[:0], pending...)
	if len(out) == 0 {
		return len(p), nil
	}
	if _, err := w.File.Write(out); err != nil {
		return 0, fmt.Errorf("write terminal output: %w", err)
	}
	return len(p), nil
}

func filterKittyKeyboardSequences(data []byte) (out, pending []byte) {
	out = make([]byte, 0, len(data))
	for i := 0; i < len(data); {
		if data[i] != '\x1b' || i+1 >= len(data) || data[i+1] != '[' {
			if data[i] == '\x1b' && i+1 == len(data) {
				pending = append(pending, data[i:]...)
				break
			}
			out = append(out, data[i])
			i++
			continue
		}
		end, complete := csiEnd(data, i)
		if !complete {
			pending = append(pending, data[i:]...)
			break
		}
		if end < 0 {
			out = append(out, data[i])
			i++
			continue
		}
		seq := data[i : end+1]
		if !bytes.HasPrefix(seq, []byte("\x1b[=")) || seq[len(seq)-1] != 'u' {
			out = append(out, seq...)
		}
		i = end + 1
	}
	return out, pending
}

// csiEnd finds the final byte of the ANSI control sequence starting at i.
// The boolean is false when the sequence continues into a later write; a
// negative end means the bytes are not a CSI sequence at all.
func csiEnd(data []byte, i int) (end int, complete bool) {
	for j := i + 2; j < len(data); j++ {
		b := data[j]
		if b >= 0x40 && b <= 0x7e {
			return j, true
		}
		if b < 0x20 || b > 0x3f {
			return -1, true
		}
	}
	return -1, false
}
