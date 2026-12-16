package main

import (
	"bytes"
	"fmt"
	"os"

	tea "charm.land/bubbletea/v2"
)

// newCLIProgram runs one of the terminal's short-lived, ordinary-key Tea
// programs. Bubble Tea writes Kitty keyboard control sequences and queries the
// 2026/2027 terminal modes even for these programs. Konsole prints fragments
// of both negotiations: "0;1u" from Kitty sequences, and one visible "p" from
// each mode query that stays on the normal screen until the alternate screen
// exits. These programs need neither negotiation, so their output filters
// those sequence families. The writer still exposes Fd, keeping terminal size
// and color detection intact.
func newCLIProgram(model tea.Model) *tea.Program {
	return tea.NewProgram(model, tea.WithOutput(&terminalSequenceFilter{File: os.Stdout}))
}

type terminalSequenceFilter struct {
	*os.File
	pending []byte
}

func (w *terminalSequenceFilter) Write(p []byte) (int, error) {
	data := make([]byte, 0, len(w.pending)+len(p))
	data = append(data, w.pending...)
	data = append(data, p...)
	out, pending := filterUnsupportedTerminalSequences(data)
	w.pending = append(w.pending[:0], pending...)
	if len(out) == 0 {
		return len(p), nil
	}
	if _, err := w.File.Write(out); err != nil {
		return 0, fmt.Errorf("write terminal output: %w", err)
	}
	return len(p), nil
}

func filterUnsupportedTerminalSequences(data []byte) (out, pending []byte) {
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
		if !unsupportedTerminalSequence(seq) {
			out = append(out, seq...)
		}
		i = end + 1
	}
	return out, pending
}

func unsupportedTerminalSequence(seq []byte) bool {
	kittyKeyboard := bytes.HasPrefix(seq, []byte("\x1b[=")) && seq[len(seq)-1] == 'u'
	modeProbe := bytes.Equal(seq, []byte("\x1b[?2026$p")) || bytes.Equal(seq, []byte("\x1b[?2027$p"))
	return kittyKeyboard || modeProbe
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
