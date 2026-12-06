package acpworker

import (
	"fmt"
	"io"
)

// note writes one diagnostic line. There is nowhere else to report that
// writing a diagnostic failed.
func note(w io.Writer, format string, args ...any) {
	if _, err := fmt.Fprintf(w, format+"\n", args...); err != nil {
		return
	}
}
