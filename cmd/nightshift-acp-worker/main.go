// Command nightshift-acp-worker hosts a coding agent that speaks the Agent
// Client Protocol as a resident Nightshift worker. See internal/services/acpworker.
package main

import (
	"os"

	"github.com/tmih06/nightshift/internal/services/acpworker"
)

func main() {
	os.Exit(acpworker.Main(os.Args[1:], os.Stdout, os.Stderr))
}
