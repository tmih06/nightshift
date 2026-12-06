package internal_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/tmih06/nightshift/internal/services/agent"
)

// An agent is named in one place, the catalogue (internal/services/agent). The
// code that runs workers, serves them, and drives them from the command line
// asks the catalogue what an agent can do; it never names one. That is what
// keeps adding an agent to one catalogue entry and its image, not a hunt for
// every literal that said "ompig-slim".
//
// This reads the string literals of those packages' own code, and fails when
// one is an agent's name, CLI, pool, or worker program.
func TestNoCodeNamesAnAgentOutsideTheCatalogue(t *testing.T) {
	named := map[string]string{}
	for _, a := range agent.All() {
		for _, s := range []string{a.Name, a.Command, a.Pool()} {
			named[s] = a.Name
		}
		if a.Worker != nil {
			named[a.Worker.Program] = a.Name
			if a.Worker.Extension != "" {
				named[a.Worker.Extension] = a.Name
			}
		}
	}
	for _, dir := range []string{
		"services/runs", "services/server", "services/checkout", "../cmd/nightshift",
	} {
		files, err := filepath.Glob(filepath.Join(dir, "*.go"))
		if err != nil || len(files) == 0 {
			t.Fatalf("no sources under %s: %v", dir, err)
		}
		for _, file := range files {
			if strings.HasSuffix(file, "_test.go") {
				continue
			}
			parsed, err := parser.ParseFile(token.NewFileSet(), file, nil, 0)
			if err != nil {
				t.Fatal(err)
			}
			ast.Inspect(parsed, func(n ast.Node) bool {
				lit, ok := n.(*ast.BasicLit)
				if !ok || lit.Kind != token.STRING {
					return true
				}
				if s, err := strconv.Unquote(lit.Value); err == nil && named[s] != "" {
					t.Errorf("%s names the %s agent as %q; ask the catalogue (internal/services/agent) instead", file, named[s], s)
				}
				return true
			})
		}
	}
}
