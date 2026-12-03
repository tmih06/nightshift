package internal_test

import (
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// Each service image copies only the directories it names, so a new import can
// build everywhere but in the image. This follows every first-party import from
// each program and fails for one its Dockerfile leaves out.
func TestImagesCopyEveryPackageTheirProgramImports(t *testing.T) {
	root := repoRoot(t)
	for image, program := range map[string]string{
		"egress":      "cmd/egress-proxy",
		"auth":        "cmd/nightshift-auth",
		"nightshiftd": "cmd/nightshiftd",
	} {
		raw, err := fs.ReadFile(os.DirFS(root), "images/"+image+"/Dockerfile")
		if err != nil {
			t.Fatal(err)
		}
		var copied []string
		for line := range strings.Lines(string(raw)) {
			if fields := strings.Fields(line); len(fields) == 3 && fields[0] == "COPY" && strings.HasPrefix(fields[2], "./") {
				copied = append(copied, fields[1])
			}
		}
		seen := map[string]bool{program: true}
		for queue := []string{program}; len(queue) > 0; queue = queue[1:] {
			dir := queue[0]
			if !underOne(dir, copied) {
				t.Errorf("images/%s/Dockerfile does not copy %s, which %s imports", image, dir, program)
			}
			for _, imported := range firstPartyImports(t, filepath.Join(root, dir)) {
				if !seen[imported] {
					seen[imported] = true
					queue = append(queue, imported)
				}
			}
		}
	}
}

func underOne(dir string, trees []string) bool {
	for _, tree := range trees {
		if dir == tree || strings.HasPrefix(dir, tree+"/") {
			return true
		}
	}
	return false
}

func firstPartyImports(t *testing.T, dir string) []string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(dir, "*.go"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no Go files in %s: %v", dir, err)
	}
	var out []string
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		parsed, err := parser.ParseFile(token.NewFileSet(), file, nil, parser.ImportsOnly)
		if err != nil {
			t.Fatal(err)
		}
		for _, spec := range parsed.Imports {
			path, err := strconv.Unquote(spec.Path.Value)
			if err != nil {
				t.Fatal(err)
			}
			if rel, ok := strings.CutPrefix(path, module); ok {
				out = append(out, rel)
			}
		}
	}
	return out
}
